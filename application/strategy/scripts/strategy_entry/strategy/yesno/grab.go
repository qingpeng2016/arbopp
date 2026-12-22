package yesno

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
)

// Sender 双边发单与单腿平仓。
type Sender interface {
	Send(side Side, buyYes bool, px, qty float64) (watchgroup.SendResult, error)
	Flatten(side Side, boughtYes bool, mine, other float64)
}

type PolyAskProvider interface {
	LatestPolyAsk(tokenID string) (price, size float64, err error)
}

const fbMarketClosedWaitingQuote = "fb_market_closed_waiting_quote"

// Fire 对 FB/Poly 先发 FB，确认成功后再发 Poly，其余组合并发发单。
func Fire(snd Sender, a, b ExecSide, aBuyYes, bBuyYes bool, qty float64, maxCombinedCost float64) (ra, rb watchgroup.SendResult, errA, errB error) {
	return fire(snd, a, b, aBuyYes, bBuyYes, qty, 0, maxCombinedCost)
}

func fire(snd Sender, a, b ExecSide, aBuyYes, bBuyYes bool, qty, plannedPolyQty, maxCombinedCost float64) (ra, rb watchgroup.SendResult, errA, errB error) {
	if isFBPolyPair(a.Platform, b.Platform) {
		fbSide, fbBuyYes, polySide, polyBuyYes := a, aBuyYes, b, bBuyYes
		fbFirst := true
		if strings.EqualFold(b.Platform, appcommon.PlatformFB) {
			fbSide, fbBuyYes, polySide, polyBuyYes = b, bBuyYes, a, aBuyYes
			fbFirst = false
		}
		fb, fbErr := snd.Send(fbSide.Side, fbBuyYes, SidePx(fbSide.Side, fbBuyYes), qty)
		if fbFirst {
			ra, errA = fb, fbErr
		} else {
			rb, errB = fb, fbErr
		}
		if !legSucceeded(fb, fbErr, qty) {
			if fbFirst {
				errB = errFBNotFilled
			} else {
				errA = errFBNotFilled
			}
			return
		}
		polyPx := SidePx(polySide.Side, polyBuyYes)
		polyQty := qty
		askDepth := 0.0
		if provider, ok := snd.(PolyAskProvider); ok && maxCombinedCost > 0 {
			token := polySide.NoToken
			if polyBuyYes {
				token = polySide.YesToken
			}
			ask, size, askErr := provider.LatestPolyAsk(token)
			fbPrice := fb.TradePrice
			if !(fbPrice > 0) {
				fbPrice = SidePx(fbSide.Side, fbBuyYes)
			}
			if askErr != nil || ask <= 0 || fbPrice+ask >= maxCombinedCost {
				polyErr := &polyAskCheckError{fbPrice: fbPrice, ask: ask, limit: maxCombinedCost, cause: askErr}
				if fbFirst {
					errB = polyErr
				} else {
					errA = polyErr
				}
				return
			}
			polyPx = ask
			askDepth = size
		}
		if plannedPolyQty > 0 {
			if fb.Fill > 0 {
				polyQty = fb.Fill
			}
			// FAK can take partial liquidity when depth falls below the valid planned size.
			polyQty = math.Min(polyQty, math.Max(plannedPolyQty, askDepth))
		}
		poly, polyErr := snd.Send(polySide.Side, polyBuyYes, polyPx, polyQty)
		if plannedPolyQty > 0 && poly.OrderedQty == 0 {
			poly.OrderedQty = polyQty
		}
		if fbFirst {
			rb, errB = poly, polyErr
		} else {
			ra, errA = poly, polyErr
		}
		return
	}
	pxA, pxB := SidePx(a.Side, aBuyYes), SidePx(b.Side, bBuyYes)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		ra, errA = snd.Send(a.Side, aBuyYes, pxA, qty)
	}()
	go func() {
		defer wg.Done()
		rb, errB = snd.Send(b.Side, bBuyYes, pxB, qty)
	}()
	wg.Wait()
	// snd.Flatten(a, aBuyYes, ra.Fill, rb.Fill)
	// snd.Flatten(b, bBuyYes, rb.Fill, ra.Fill)
	return ra, rb, errA, errB
}

var (
	errFBNotFilled  = errors.New("fb order did not fully succeed; polymarket order was not sent")
	errPolyAskLimit = errors.New("polymarket ask plus fb price exceeds serial threshold; polymarket order was not sent")
)

type polyAskCheckError struct {
	fbPrice float64
	ask     float64
	limit   float64
	cause   error
}

func (e *polyAskCheckError) Error() string {
	if e.cause != nil {
		return "polymarket latest ask unavailable: " + e.cause.Error()
	}
	if e.ask <= 0 {
		return "polymarket latest ask invalid"
	}
	return errPolyAskLimit.Error()
}

func (e *polyAskCheckError) Is(target error) bool { return target == errPolyAskLimit }
func (e *polyAskCheckError) Unwrap() error        { return e.cause }

// IsPolyAskLimitError reports whether the serial FB→POLY flow rejected POLY
// because its latest ask could not satisfy the combined-cost threshold.
func IsPolyAskLimitError(err error) bool { return errors.Is(err, errPolyAskLimit) }

func isFBPolyPair(a, b string) bool {
	return (strings.EqualFold(a, appcommon.PlatformFB) && strings.EqualFold(b, appcommon.PlatformPolymarket)) ||
		(strings.EqualFold(a, appcommon.PlatformPolymarket) && strings.EqualFold(b, appcommon.PlatformFB))
}

func legSucceeded(res watchgroup.SendResult, err error, qty float64) bool {
	if err != nil || res.Pending {
		return false
	}
	if res.RoutedPeer {
		return true
	}
	target := qty
	if res.OrderedQty > 0 {
		target = res.OrderedQty
	}
	return res.Fill > 0 && res.Fill+1e-8 >= target
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// GrabHit 一次抢单结果。
type GrabHit struct {
	Pick                 FilledPick
	Leg1, Leg2           watchgroup.LegPersistSnap
	MaxCost              float64
	FillShareMismatchPct float64
	YesFill, NoFill      float64
	YesErr, NoErr        error
	YesSend, NoSend      watchgroup.SendResult
	DryRun               bool   // true：只记机会表，不发单、不写 orders
	ExtData              string // arb_binary_opportunity.ext_data
	SkipOrderReason      string
	// ReservedOppID Fire 前同步预留的 arb_binary_opportunity.id（跨节点 RELAY 共用）。
	ReservedOppID uint
	// ArbOppNo Fire 前内存单号（与 arb_id 同值）；跨节点 orders 主关联键。
	ArbOppNo string
	// TimeListJSON orders.time_list（发起方 Fire 全腿时间线）。
	TimeListJSON string
}

// TryPickForOutcome 盘口更新后试算最优组合（回测扫描等只读路径，不落库）。
func (r *Runner) TryPickForOutcome(outcomeID uint) (pick FilledPick, ok bool) {
	return r.tryPickForGrab(outcomeID)
}

func (r *Runner) tryPickForGrab(outcomeID uint) (pick FilledPick, ok bool) {
	_, pick, ok = r.tryAllPicksForGrab(outcomeID, r.limits())
	return pick, ok
}

func (r *Runner) tryAllPicksForGrab(outcomeID uint, lim Limits) (all []FilledPick, best FilledPick, ok bool) {
	outcomeIndex, okIdx := r.outcomeIndex(outcomeID)
	if !okIdx {
		return nil, FilledPick{}, false
	}
	groupKey := r.outcomeGroupKeyAt(outcomeIndex)
	if groupKey == "" {
		return nil, FilledPick{}, false
	}
	group, okGrp := r.outcomeGroups[groupKey]
	if !okGrp {
		return nil, FilledPick{}, false
	}
	return r.AllFilledPicks(group, lim)
}

func (r *Runner) grabOne(outcomeID uint, platform string, start time.Time) {
	r.pending.Store(&pendingDetect{outcomeID: outcomeID, platform: platform, start: start})
	r.kickDetect()
}

// OnFBQuotes scans every updated outcome in an HTTP batch. A single pending WS
// event would coalesce updates to different selection IDs in the same batch.
func (r *Runner) OnFBQuotes(outcomeIDs []uint, observed time.Time) {
	if !r.orderMu.TryLock() {
		return
	}
	defer func() {
		r.orderMu.Unlock()
		if r.pending.Load() != nil {
			go r.kickDetect()
		}
	}()
	for _, id := range outcomeIDs {
		if r.w.Context().Err() != nil {
			return
		}
		r.grabOneLocked(id, appcommon.PlatformFB, observed)
	}
}

func (r *Runner) noteDetectLatency(platform string, start, computeStart time.Time) {
	if r == nil || r.w == nil || r.w.Ops.RecordDetectLatency == nil {
		return
	}
	var wsElapsed, computeElapsed time.Duration = -1, -1
	if !start.IsZero() {
		wsElapsed = time.Since(start)
	}
	if !computeStart.IsZero() {
		computeElapsed = time.Since(computeStart)
	}
	r.w.Ops.RecordDetectLatency("yesno", r.w.MapKey, platform, wsElapsed, computeElapsed)
}

func (r *Runner) noteFireLatency(platforms []string, fireStart time.Time) {
	if r == nil || r.w == nil || r.w.Ops.RecordFireLatency == nil || fireStart.IsZero() {
		return
	}
	r.w.Ops.RecordFireLatency("yesno", r.w.MapKey, platforms, time.Since(fireStart))
}

// kickDetect 合并 pending：锁忙只更新最新票；持锁循环消化到空。
func (r *Runner) kickDetect() {
	if !r.orderMu.TryLock() {
		return
	}
	defer func() {
		r.orderMu.Unlock()
		if r.pending.Load() != nil {
			go r.kickDetect()
		}
	}()
	for {
		p := r.pending.Swap(nil)
		if p == nil {
			return
		}
		r.grabOneLocked(p.outcomeID, p.platform, p.start)
	}
}

func (r *Runner) grabOneLocked(outcomeID uint, platform string, start time.Time) {
	computeStart := time.Now()
	lim := r.limits()
	all, _, ok := r.tryAllPicksForGrab(outcomeID, lim)
	if !ok {
		r.noteDetectLatency(platform, start, computeStart)
		return
	}

	ctx := r.grabContext()
	mapKey := r.w.MapKey
	lockKey := watchgroup.StrategyLockKey(mapKey, strategyTypeYesNo)
	persist := r.grabPersist()
	orderBlockSource := OrderBlockSource(&r.w.Ops, lockKey)
	simOn := SimOrdersEnabled(&r.w.Ops)

	// 选一份可下单的最优（成本最低、份额+各平台金额预检通过、Predict 费后份额盖得住内存簿）
	var tradePick FilledPick
	var tradeOK, tradeMock bool
	r.recent.Prune(all[0].At)
	for _, fp := range all {
		mock := fp.mockOnly()
		fbMarketID, fbQuoteAt := fp.fbMarketQuote()
		if !fp.SizeCheckOK || !r.fbQuoteBlockedAt(fbMarketID, fbQuoteAt).IsZero() {
			continue
		}
		if mock && (r.w.Ops.SendMockOnOutcome == nil || !r.recent[fbMockPairKey(fp)].IsZero()) {
			continue
		}
		if yesOK, _, _ := fp.Yes.PredictFeeSharesFitBook(fp.YesBuyYes, fp.Qty); !yesOK {
			continue
		}
		if noOK, _, _ := fp.No.PredictFeeSharesFitBook(fp.NoBuyYes, fp.Qty); !noOK {
			continue
		}
		if !tradeOK || (tradeMock && !mock) || (tradeMock == mock && fp.Per < tradePick.Per) {
			tradePick, tradeOK, tradeMock = fp, true, mock
		}
	}

	// WS收包→下单前 + 纯试算；下一段才是 Fire。
	r.noteDetectLatency(platform, start, computeStart)

	var yesRes, noRes watchgroup.SendResult
	var yesErr, noErr error
	ordered := false
	orderCapHit := false
	lockBlocked := false
	serialBlockReason := ""
	serialBlockCode := ""
	serialBlockDetail := map[string]any{}
	prefireBlockReason := ""
	prefireBlockDetail := map[string]any{}
	releaseRejectedFB := false
	var blockedAt time.Time
	arbID := ""
	var fireStart, fireEnd time.Time
	var fireTimeListJSON string
	if tradeOK && orderBlockSource == "" && ctx.Err() == nil && !tradeMock && !simOn {
		hasFB := strings.EqualFold(tradePick.Yes.Platform, appcommon.PlatformFB) || strings.EqualFold(tradePick.No.Platform, appcommon.PlatformFB)
		if hasFB {
			prefireBlockReason = FBSaleCheck(&r.w.Ops, prefireBlockDetail, tradePick.Yes, tradePick.No)
			if prefireBlockReason == "" {
				prefireBlockReason = PolyMarketCheck(&r.w.Ops, prefireBlockDetail, tradePick.Yes, tradePick.No)
			}
		}
	}
	if tradeOK && orderBlockSource == "" && ctx.Err() == nil && prefireBlockReason == "" {
		if (tradeMock && r.w.TryAcquireMockFire()) || (!tradeMock && TryAcquireMapKeyFire(&r.w.Ops, lockKey)) {
			if !tradeMock && !TryConsumeOrderSlot(&r.w.Ops) {
				ReleaseMapKeyFire(&r.w.Ops, lockKey)
				orderCapHit = true
			} else {
				arbID = newArbID()
				fireStart = time.Now()
				sender := r.w.Ops.SendOnOutcome
				if tradeMock {
					sender = r.w.Ops.SendMockOnOutcome
				}
				fireFn := func() {
					snd := outcomeSender{r: r, send: sender, notifyLegs: !isFBPolyPair(tradePick.Yes.Platform, tradePick.No.Platform)}
					yesRes, noRes, yesErr, noErr = fire(snd, tradePick.Yes, tradePick.No, tradePick.YesBuyYes, tradePick.NoBuyYes, tradePick.Qty, tradePick.SizeCheck.PolyQty, serialMaxCost(&r.w.Ops))
					if r.w.Ops.FireTimeListJSON != nil {
						fireTimeListJSON = r.w.Ops.FireTimeListJSON()
					}
				}
				triggerMs := start.UnixMilli()
				if triggerMs <= 0 {
					triggerMs = time.Now().UnixMilli()
				}
				if r.w.Ops.WithFireArbID != nil {
					r.w.Ops.WithFireArbID(arbID, strategyTypeYesNo, triggerMs, fireFn)
				} else {
					fireFn()
				}
				fireEnd = time.Now()
				r.noteFireLatency([]string{tradePick.Yes.Platform, tradePick.No.Platform}, fireStart)
				ordered = true
				if isFBPolyPair(tradePick.Yes.Platform, tradePick.No.Platform) {
					fbRes, fbErr := yesRes, yesErr
					if strings.EqualFold(tradePick.No.Platform, appcommon.PlatformFB) {
						fbRes, fbErr = noRes, noErr
					}
					polyErr := polySerialErr(yesErr, noErr, tradePick.Yes.Platform, tradePick.No.Platform)
					polyAskBlocked := errors.Is(polyErr, errPolyAskLimit)
					if !legSucceeded(fbRes, fbErr, tradePick.Qty) || polyAskBlocked {
						ordered = false
						blockedAt = time.Now()
						releaseRejectedFB = !tradeMock && errors.Is(fbErr, broker.ErrFBRejected) &&
							!errors.Is(fbErr, broker.ErrFBTooFrequent) &&
							!fbRes.Pending && !fbRes.RoutedPeer && fbRes.Fill == 0 && errors.Is(polyErr, errFBNotFilled)
						serialBlockDetail = map[string]any{
							"stage": "fb_first", "fb_fill": fbRes.Fill, "fb_pending": fbRes.Pending, "fb_order_id": fbRes.PlatformOrderID,
							"fb_error": errorText(fbErr), "poly_error": errorText(polyErr), "poly_sent": false,
							"match_released_after_fb_rejection": releaseRejectedFB,
						}
						serialBlockReason, serialBlockCode = serialBlockAudit(fbRes, fbErr, polyErr, releaseRejectedFB, serialBlockDetail)
						if marketID, quoteAt := tradePick.fbMarketQuote(); releaseRejectedFB && marketID != 0 && errors.Is(fbErr, broker.ErrFBMarketClosed) {
							if r.fbClosedAt == nil {
								r.fbClosedAt = make(map[int64]time.Time)
							}
							r.fbClosedAt[marketID] = blockedAt
							serialBlockCode = "fb_market_closed_quote_invalidated"
							serialBlockDetail["fb_market_id"] = marketID
							serialBlockDetail["fb_quote_at_ms"] = quoteAt.UnixMilli()
							serialBlockDetail["fb_closed_at_ms"] = blockedAt.UnixMilli()
						}
					}
				}
				if tradeMock {
					r.recent[fbMockPairKey(tradePick)] = tradePick.At
					r.w.ReleaseMockFire()
				} else if releaseRejectedFB {
					ReleaseMapKeyFire(&r.w.Ops, lockKey)
				} else if r.w.Ops.NoteOpenOrdersWritten != nil && (simOn || yesRes.RoutedPeer || noRes.RoutedPeer ||
					(!yesRes.Pending && !noRes.Pending && (yesRes.Fill > 0) == (noRes.Fill > 0))) {
					// 本地单边/待确认仅由落库成功回调启动解锁检查，写库失败保持暂停。
					r.w.Ops.NoteOpenOrdersWritten(lockKey)
				}
			}
		} else {
			if !tradeMock {
				orderBlockSource = OrderBlockSource(&r.w.Ops, lockKey)
			}
			lockBlocked = orderBlockSource == ""
		}
	}
	yesFill, noFill := yesRes.Fill, noRes.Fill
	placedN, maxN := OrderCountSnapshot(&r.w.Ops)

	for _, fp := range all {
		selected := tradeOK && fp.Yes.Index == tradePick.Yes.Index && fp.No.Index == tradePick.No.Index &&
			fp.YesBuyYes == tradePick.YesBuyYes && fp.NoBuyYes == tradePick.NoBuyYes
		isTradeLeg := ordered && selected

		yesFit, yesNeed, yesHave := fp.Yes.PredictFeeSharesFitBook(fp.YesBuyYes, fp.Qty)
		noFit, noNeed, noHave := fp.No.PredictFeeSharesFitBook(fp.NoBuyYes, fp.Qty)
		predBookSnap := map[string]any{
			"predict_fee_shares": map[string]any{
				"yes": map[string]any{"platform": fp.Yes.Platform, "need": yesNeed, "book": yesHave, "ok": yesFit},
				"no":  map[string]any{"platform": fp.No.Platform, "need": noNeed, "book": noHave, "ok": noFit},
			},
		}
		if isTradeLeg {
			hit := r.buildGrabHit(fp, lim)
			hit.DryRun = false
			hit.ArbOppNo = arbID
			hit.TimeListJSON = fireTimeListJSON
			hit.YesFill, hit.NoFill, hit.YesErr, hit.NoErr = yesFill, noFill, yesErr, noErr
			hit.YesSend, hit.NoSend = yesRes, noRes
			trace := fireTraceMap(arbID, platform, start, computeStart, fireStart, fireEnd,
				[]string{tradePick.Yes.Platform, tradePick.No.Platform}, r.w.Ops.BookAgeMs,
				yesRes, noRes, yesErr, noErr)
			execution := map[string]any{
				"ordered": true, "order_qty": fp.Qty, "fill_yes": yesFill, "fill_no": noFill,
				"order_count": placedN, "max_order_count": maxN,
			}
			orderPersist := persist
			if simOn {
				orderPersist.SimOrders = true
				if tradeMock {
					execution["execution_mode"] = "fb_mock"
					orderPersist.OnOrdersWritten = nil
				} else {
					execution["execution_mode"] = "sim"
				}
			}
			hit.ExtData = ExtDataJSON(fp.SizeCheck.Snapshot, predBookSnap, trace, execution)
			SaveGrabHitAsync(orderPersist, mapKey, hit)
			go NotifyGrab(ctx, mapKey, hit)
			continue
		}

		fbMarketID, fbQuoteAt := fp.fbMarketQuote()
		fbClosedAt := r.fbQuoteBlockedAt(fbMarketID, fbQuoteAt)
		var reason string
		switch {
		case !fbClosedAt.IsZero() && !selected:
			reason = fbMarketClosedWaitingQuote
		case selected && prefireBlockReason != "":
			reason = prefireBlockReason
		case !fp.SizeCheckOK:
			reason = "size_check_failed"
		case fp.mockOnly() && !simOn:
			reason = "strategy_sim_disabled"
		case fp.mockOnly() && r.w.Ops.SendMockOnOutcome == nil:
			reason = "mock_execution_unavailable"
		case fp.mockOnly() && !r.recent[fbMockPairKey(fp)].IsZero():
			reason = "mock_repeat"
		case !yesFit || !noFit:
			reason = "predict_fee_shares_gt_book"
		case orderBlockSource != "":
			reason = "non_terminal_orders"
		case lockBlocked:
			reason = "map_key_lock_unavailable"
		case orderCapHit:
			reason = "max_order_count_reached"
		case serialBlockReason != "" && selected:
			reason = serialBlockReason
		default:
			reason = "not_selected_for_order"
		}
		detail := OrderBlockDetail(reason, fp.SizeCheck.FailReason, orderBlockSource)
		actualSerialBlock := selected && serialBlockReason != "" && reason == serialBlockReason
		if actualSerialBlock {
			detail = serialBlockCode
		} else if reason == fbMarketClosedWaitingQuote {
			detail = "fb_quote_not_newer_than_closed_rejection"
		}
		key := watchgroup.HitKey{
			Kind: strategyTypeYesNo, Indices: [3]int{fp.Yes.Index, fp.No.Index},
			Prices: [3]float64{SidePx(fp.Yes.Side, fp.YesBuyYes), SidePx(fp.No.Side, fp.NoBuyYes)},
			Depths: [3]float64{fp.TopSizes[0], fp.TopSizes[1]},
			Cost:   fp.Per, Quantity: fp.Qty, SkipReason: reason,
		}
		if detail != "" {
			key.SkipReason += "/" + detail
		}
		// Blocked alerts describe a state for this pair and reason. Do not emit
		// another alert for every small price/depth change inside the repeat
		// window. A reason transition still produces a new alert.
		if ShouldAlertBlockedReason(reason) && reason != "fb_order_failed_poly_not_sent" && reason != "fb_poly_serial_price_limit" {
			key.Prices = [3]float64{}
			key.Depths = [3]float64{}
			key.Cost = 0
			key.Quantity = 0
		}
		if reason == fbMarketClosedWaitingQuote {
			key.SkipReason += "/" + strconv.FormatInt(fbClosedAt.UnixNano(), 10)
		}
		if !r.recent[key].IsZero() && !actualSerialBlock {
			continue
		}
		r.recent[key] = fp.At
		hit := r.buildGrabHit(fp, lim)
		hit.SkipOrderReason = reason
		audit := map[string]any{
			"node": conf.GetRunNode(), "map_key": mapKey, "ordered": false,
			"order_count": placedN, "max_order_count": maxN,
			"selected_for_order": selected, "order_qty": fp.Qty,
			"blocked_at_ms": time.Now().UnixMilli(), "trigger_platform": platform,
			"trigger_at_ms": start.UnixMilli(),
		}
		SetOrderBlockAudit(audit, reason, detail)
		if selected && prefireBlockReason != "" {
			audit["prefire_check"] = prefireBlockDetail
		}
		if reason == "non_terminal_orders" {
			audit["order_block_source"] = orderBlockSource
		}
		if reason == fbMarketClosedWaitingQuote {
			audit["fb_market_id"] = fbMarketID
			audit["fb_quote_at_ms"] = fbQuoteAt.UnixMilli()
			audit["fb_closed_at_ms"] = fbClosedAt.UnixMilli()
		}
		if actualSerialBlock {
			audit["serial_execution"] = serialBlockDetail
			audit["blocked_at_ms"] = blockedAt.UnixMilli()
		}
		hit.ExtData = ExtDataJSON(fp.SizeCheck.Snapshot, predBookSnap, audit)
		if actualSerialBlock {
			hit.YesFill, hit.NoFill, hit.YesErr, hit.NoErr = yesFill, noFill, yesErr, noErr
			hit.YesSend, hit.NoSend = yesRes, noRes
			hit.ArbOppNo = arbID
			hit.DryRun = false
			hit.TimeListJSON = fireTimeListJSON
			serialPersist := persist
			serialPersist.SkipUnsentOrders = false
			if releaseRejectedFB {
				// The rejected audit rows can land after a new attempt has acquired the match.
				serialPersist.OnOrdersWritten = nil
			}
			SaveGrabHitAsync(serialPersist, mapKey, hit)
			go NotifyGrab(ctx, mapKey, hit)
		} else {
			SaveGrabHitAsync(persist, mapKey, hit)
			if !r.w.Ops.BacktestMode && ShouldAlertBlockedReason(reason) && reason != fbMarketClosedWaitingQuote {
				go NotifyGrab(ctx, mapKey, hit)
			}
		}
	}
}

func (r *Runner) fbQuoteBlockedAt(marketID int64, quoteAt time.Time) time.Time {
	closedAt := r.fbClosedAt[marketID]
	if quoteAt.After(closedAt) {
		return time.Time{}
	}
	return closedAt
}

type snapPair struct{ l1, l2 watchgroup.LegPersistSnap }

func fbMockPairKey(p FilledPick) watchgroup.HitKey {
	return watchgroup.HitKey{Kind: "fb_mock_" + strategyTypeYesNo, Indices: [3]int{p.Yes.Index, p.No.Index}}
}

func (r *Runner) mustSnap(fp FilledPick) snapPair {
	a, b := r.snapPickLegs(fp)
	return snapPair{a, b}
}

func (r *Runner) buildGrabHit(fp FilledPick, lim Limits) GrabHit {
	leg1, leg2 := r.snapPickLegs(fp)
	return GrabHit{Pick: fp, Leg1: leg1, Leg2: leg2, MaxCost: lim.MaxCost, DryRun: true}
}

func (r *Runner) grabOneBacktest(outcomeID uint) {
	if !r.orderMu.TryLock() {
		return
	}
	defer r.orderMu.Unlock()
	lim := r.limits()
	all, _, ok := r.tryAllPicksForGrab(outcomeID, lim)
	if !ok {
		return
	}
	ctx := r.grabContext()
	mapKey := r.w.MapKey
	persist := r.grabPersist()
	for _, fp := range all {
		leg1, leg2 := r.snapPickLegs(fp)
		SaveGrabHit(ctx, persist, mapKey, GrabHit{
			Pick: fp, Leg1: leg1, Leg2: leg2, MaxCost: lim.MaxCost,
			YesFill: fp.SizeCheck.qtyForPlatform(fp.Yes.Platform, fp.Qty),
			NoFill:  fp.SizeCheck.qtyForPlatform(fp.No.Platform, fp.Qty),
		})
	}
}

func serialMaxCost(ops *watchgroup.Ops) float64 {
	if ops != nil && ops.FBPolySerialMaxCost != nil {
		return ops.FBPolySerialMaxCost()
	}
	return 1.01
}

func polySerialErr(yesErr, noErr error, yesPlatform, noPlatform string) error {
	if strings.EqualFold(yesPlatform, appcommon.PlatformPolymarket) {
		return yesErr
	}
	if strings.EqualFold(noPlatform, appcommon.PlatformPolymarket) {
		return noErr
	}
	return nil
}

func serialBlockAudit(fb watchgroup.SendResult, fbErr, polyErr error, released bool, evidence map[string]any) (reason, detail string) {
	if check, ok := errors.AsType[*polyAskCheckError](polyErr); ok {
		evidence["fb_price"] = check.fbPrice
		evidence["poly_best_ask"] = check.ask
		evidence["max_combined_cost"] = check.limit
		if check.cause != nil || check.ask <= 0 {
			return "fb_poly_serial_price_limit", "poly_latest_ask_unavailable"
		}
		evidence["combined_cost"] = check.fbPrice + check.ask
		return "fb_poly_serial_price_limit", "poly_combined_cost_at_or_above_limit"
	}

	reason = "fb_order_failed_poly_not_sent"
	switch {
	case released:
		return reason, "fb_rejected_zero_fill_released"
	case fb.Pending || fb.RoutedPeer:
		return reason, "fb_order_pending_confirmation"
	case fb.Fill > 0:
		return reason, "fb_order_filled_below_target"
	case errors.Is(fbErr, broker.ErrFBRejected):
		if errors.Is(fbErr, broker.ErrFBTooFrequent) {
			return reason, "fb_order_too_frequent_cooldown"
		}
		return reason, "fb_order_rejected_zero_fill"
	case fbErr != nil:
		return reason, "fb_order_error"
	default:
		return reason, "fb_order_zero_fill"
	}
}
