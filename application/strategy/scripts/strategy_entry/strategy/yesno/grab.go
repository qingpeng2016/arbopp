package yesno

import (
	"strings"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
)

// Sender 双边发单与单腿平仓。
type Sender interface {
	Send(side Side, buyYes bool, px, qty float64) (watchgroup.SendResult, error)
	Flatten(side Side, boughtYes bool, mine, other float64)
}

// Fire 并发双腿 LIMIT+FAK（flatten 暂时关闭）。
func Fire(snd Sender, a, b Side, aBuyYes, bBuyYes bool, qty float64) (ra, rb watchgroup.SendResult, errA, errB error) {
	pxA, pxB := SidePx(a, aBuyYes), SidePx(b, bBuyYes)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		ra, errA = snd.Send(a, aBuyYes, pxA, qty)
	}()
	go func() {
		defer wg.Done()
		rb, errB = snd.Send(b, bBuyYes, pxB, qty)
	}()
	wg.Wait()
	// snd.Flatten(a, aBuyYes, ra.Fill, rb.Fill)
	// snd.Flatten(b, bBuyYes, rb.Fill, ra.Fill)
	return ra, rb, errA, errB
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
	persist := r.grabPersist()
	openBlocked := r.blockingOpenOrders(mapKey)
	simOn := SimOrdersEnabled(&r.w.Ops)

	// 选一份可下单的最优（成本最低、份额+各平台金额预检通过、账号可用、Predict 费后份额盖得住内存簿）
	var tradePick FilledPick
	var tradeOK, tradeMock bool
	r.recent.Prune(all[0].At)
	for _, fp := range all {
		mock := fp.mockOnly()
		if !fp.SizeCheckOK {
			continue
		}
		if mock && (r.w.Ops.SendMockOnOutcome == nil || !r.recent[fbMockPairKey(fp)].IsZero()) {
			continue
		}
		if !mock && (!r.canTrade(fp.Yes.Platform) || !r.canTrade(fp.No.Platform)) {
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
	globalFireBlocked := false
	fireIntervalBlocked := false
	prefireSkip := ""
	prefireDetail := map[string]any{}
	var blockedAt time.Time
	arbID := ""
	var fireStart, fireEnd time.Time
	var fireTimeListJSON string
	if tradeOK && !openBlocked && ctx.Err() == nil {
		if GlobalFireLockEnabled(&r.w.Ops) {
			if !TryAcquireGlobalFire(&r.w.Ops) {
				globalFireBlocked = true
			} else {
				defer ReleaseGlobalFire(&r.w.Ops)
			}
		}
		if !globalFireBlocked {
			if (tradeMock && r.w.TryAcquireMockFire()) || (!tradeMock && TryAcquireMapKeyFire(&r.w.Ops, mapKey)) {
				if skip := FBPolyPrefireCheck(&r.w.Ops, tradePick, lim.MaxCost, prefireDetail); skip != "" {
					prefireSkip = skip
					blockedAt = time.Now()
					if tradeMock {
						r.w.ReleaseMockFire()
					} else {
						ReleaseMapKeyFire(&r.w.Ops, mapKey)
					}
				} else if !tradeMock && !TryConsumeOrderSlot(&r.w.Ops) {
					ReleaseMapKeyFire(&r.w.Ops, mapKey)
					orderCapHit = true
				} else if !TryReserveFireInterval(&r.w.Ops) {
					fireIntervalBlocked = true
					if tradeMock {
						r.w.ReleaseMockFire()
					} else {
						ReleaseMapKeyFire(&r.w.Ops, mapKey)
					}
				} else {
					arbID = newArbID()
					fireStart = time.Now()
					sender := r.w.Ops.SendOnOutcome
					if tradeMock {
						sender = r.w.Ops.SendMockOnOutcome
					}
					fireFn := func() {
						snd := outcomeSender{r: r, send: sender}
						yesRes, noRes, yesErr, noErr = Fire(snd, tradePick.Yes.Side, tradePick.No.Side, tradePick.YesBuyYes, tradePick.NoBuyYes, tradePick.Qty)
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
					if tradeMock {
						r.recent[fbMockPairKey(tradePick)] = tradePick.At
						r.w.ReleaseMockFire()
					} else if r.w.Ops.NoteOpenOrdersWritten != nil && (simOn || yesRes.RoutedPeer || noRes.RoutedPeer ||
						(!yesRes.Pending && !noRes.Pending && (yesRes.Fill > 0) == (noRes.Fill > 0))) {
						// 本地单边/待确认仅由落库成功回调启动解锁检查，写库失败保持暂停。
						r.w.Ops.NoteOpenOrdersWritten(mapKey)
					}
					ordered = true
				}
			} else {
				lockBlocked = true
			}
		}
	}
	// 仅通知已选中准备下单的机会，拦截后异步发送，不占用发单锁及下单次数。
	if prefireSkip != "" {
		r.notifyPrefireBlocked(tradePick, lim.MaxCost, prefireSkip, time.Now())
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
			if len(prefireDetail) > 0 {
				execution["risk_detail"] = prefireDetail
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

		var reason string
		switch {
		case !fp.SizeCheckOK:
			reason = "size_check_failed"
		case fp.mockOnly() && !simOn:
			reason = "strategy_sim_disabled"
		case fp.mockOnly() && r.w.Ops.SendMockOnOutcome == nil:
			reason = "mock_execution_unavailable"
		case fp.mockOnly() && !r.recent[fbMockPairKey(fp)].IsZero():
			reason = "mock_repeat"
		case !fp.mockOnly() && (!r.canTrade(fp.Yes.Platform) || !r.canTrade(fp.No.Platform)):
			reason = "account_unavailable"
		case !yesFit || !noFit:
			reason = "predict_fee_shares_gt_book"
		case openBlocked:
			reason = "non_terminal_orders"
		case globalFireBlocked:
			reason = "global_fire_lock_held"
		case fireIntervalBlocked:
			reason = "fire_min_interval"
		case lockBlocked:
			reason = "map_key_lock_unavailable"
		case orderCapHit:
			reason = "max_order_count_reached"
		case prefireSkip != "" && selected:
			reason = prefireSkip
		default:
			reason = "not_selected_for_order"
		}
		key := watchgroup.HitKey{
			Kind: strategyTypeYesNo, Indices: [3]int{fp.Yes.Index, fp.No.Index},
			Prices: [3]float64{SidePx(fp.Yes.Side, fp.YesBuyYes), SidePx(fp.No.Side, fp.NoBuyYes)},
			Depths: [3]float64{fp.TopSizes[0], fp.TopSizes[1]},
			Cost:   fp.Per, Quantity: fp.Qty, SkipReason: reason,
		}
		actualPrefireBlock := selected && prefireSkip != "" && reason == prefireSkip
		if !r.recent[key].IsZero() && !actualPrefireBlock {
			continue
		}
		r.recent[key] = fp.At
		hit := r.buildGrabHit(fp, lim)
		hit.SkipOrderReason = reason
		audit := map[string]any{
			"node": conf.GetRunNode(), "map_key": mapKey, "ordered": false,
			"skip_order_reason": reason, "order_count": placedN, "max_order_count": maxN,
			"selected_for_order": selected, "order_qty": fp.Qty,
			"blocked_at_ms": time.Now().UnixMilli(), "trigger_platform": platform,
			"trigger_at_ms": start.UnixMilli(),
		}
		if actualPrefireBlock {
			audit["risk_detail"] = prefireDetail
			audit["blocked_at_ms"] = blockedAt.UnixMilli()
		}
		hit.ExtData = ExtDataJSON(fp.SizeCheck.Snapshot, predBookSnap, audit)
		SaveGrabHitAsync(persist, mapKey, hit)
	}
}

type snapPair struct{ l1, l2 watchgroup.LegPersistSnap }

// FBSaleSkipReason 有 FB 腿且注入了下单前检测时，未确认开盘就返回跳过原因。
func FBSaleSkipReason(ops *watchgroup.Ops, legs ...ExecSide) string {
	return FBSaleCheck(ops, map[string]any{}, legs...)
}

// FBSaleCheck 记录逐腿实时报价的检查结果与耗时。
func FBSaleCheck(ops *watchgroup.Ops, detail map[string]any, legs ...ExecSide) string {
	if ops == nil || ops.FBSaleOpen == nil {
		return ""
	}
	var checks []map[string]any
	for _, leg := range legs {
		if !strings.EqualFold(leg.Platform, appcommon.PlatformFB) {
			continue
		}
		detail["stage"] = "fb_sale"
		check := map[string]any{"outcome_index": leg.Index}
		start := time.Now()
		open, err := ops.FBSaleOpen(leg.Index, check)
		check["open"] = open
		check["error"] = err != nil
		check["elapsed_ms"] = time.Since(start).Milliseconds()
		checks = append(checks, check)
		detail["fb_sale"] = checks
		if err != nil {
			return "fb_sale_check_failed"
		}
		if !open {
			return "fb_sale_closed"
		}
	}
	return ""
}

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
			YesFill: fp.Qty, NoFill: fp.Qty,
		})
	}
}
