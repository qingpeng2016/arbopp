package onextwo

import (
	"strings"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
)

// GrabHit 1X2 命中。
type GrabHit struct {
	Pick            TriplePick
	Legs            [3]watchgroup.LegPersistSnap
	Limits          Limits
	DryRun          bool
	ExtData         string
	SkipOrderReason string
	Fills           [3]float64
	FillErrs        [3]error
	Sends           [3]watchgroup.SendResult
	ReservedOppID   uint
	ArbOppNo        string
	TimeListJSON    string
}

func (r *Runner) grabOne(outcomeID uint, platform string, start time.Time) {
	r.pending.Store(&pendingDetect{outcomeID: outcomeID, platform: platform, start: start})
	r.kickDetect()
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
	r.w.Ops.RecordDetectLatency("onextwo", r.w.MapKey, platform, wsElapsed, computeElapsed)
}

func (r *Runner) noteFireLatency(platforms []string, fireStart time.Time) {
	if r == nil || r.w == nil || r.w.Ops.RecordFireLatency == nil || fireStart.IsZero() {
		return
	}
	r.w.Ops.RecordFireLatency("onextwo", r.w.MapKey, platforms, time.Since(fireStart))
}

func (r *Runner) kickDetect() {
	r.pendingMu.Lock()
	p := r.pending.Swap(nil)
	r.pendingMu.Unlock()
	if p == nil {
		return
	}
	go func() {
		r.grabOneLocked(p.outcomeID, p.platform, p.start)
		if r.pending.Load() != nil {
			r.kickDetect()
		}
	}()
}

func (r *Runner) grabOneLocked(_ uint, platform string, start time.Time) {
	computeStart := time.Now()
	lim := r.limits()
	all := r.allTriplePicks(lim)
	if len(all) == 0 {
		r.noteDetectLatency(platform, start, computeStart)
		return
	}

	ctx := r.w.Context()
	mapKey := r.w.MapKey
	deps := r.persistDeps()
	simOn := yesno.SimOrdersEnabled(&r.w.Ops)

	var tradePick TriplePick
	var tradeOK, tradeMock bool
	r.recentPrune(all[0].At)
	for _, p := range all {
		mock := p.mockOnly()
		if !p.SizeCheckOK {
			continue
		}
		if mock && (r.w.Ops.SendMockOnOutcome == nil || r.recentSeen(fbMockTripleKey(p))) {
			continue
		}
		if !predictTripleBookOK(p) {
			continue
		}
		if !tradeOK || (tradeMock && !mock) || (tradeMock == mock && p.Per < tradePick.Per) {
			tradePick, tradeOK, tradeMock = p, true, mock
		}
	}
	strategyType := StrategyTypeYesTriple
	if tradeOK && !tradePick.BuyYes {
		strategyType = StrategyTypeNoTriple
	}
	bestBlocked := -1
	if !tradeOK {
		bestBlocked = bestBlockedPickIndex(all)
	}
	lockKey := watchgroup.StrategyLockKey(mapKey, strategyType)
	orderBlockSource := yesno.OrderBlockSource(&r.w.Ops, lockKey)

	r.noteDetectLatency(platform, start, computeStart)

	var fills [3]float64
	var fillErrs [3]error
	var sends [3]watchgroup.SendResult
	ordered := false
	orderCapHit := false
	lockBlocked := false
	prefireBlockReason := ""
	prefireBlockDetail := map[string]any{}
	arbID := ""
	var fireStart, fireEnd time.Time
	var fireTimeListJSON string
	if tradeOK && orderBlockSource == "" && ctx.Err() == nil && !simOn {
		hasFB := false
		for i := 0; i < tradePick.count(); i++ {
			if strings.EqualFold(tradePick.Legs[i].Platform, appcommon.PlatformFB) {
				hasFB = true
				break
			}
		}
		if hasFB {
			prefireBlockReason = yesno.FBSaleCheck(&r.w.Ops, prefireBlockDetail, tradePick.Legs[:]...)
			if prefireBlockReason == "" {
				prefireBlockReason = yesno.PolyMarketCheck(&r.w.Ops, prefireBlockDetail, tradePick.Legs[:]...)
			}
		}
	}
	if tradeOK && orderBlockSource == "" && ctx.Err() == nil && prefireBlockReason == "" {
		if (tradeMock && r.w.TryAcquireMockFire()) || (!tradeMock && yesno.TryAcquireMapKeyFire(&r.w.Ops, lockKey)) {
			if !tradeMock && !yesno.TryConsumeOrderSlot(&r.w.Ops) {
				yesno.ReleaseMapKeyFire(&r.w.Ops, lockKey)
				orderCapHit = true
			} else {
				arbID = yesno.NewArbID()
				fireStart = time.Now()
				sender := r.w.Ops.SendOnOutcome
				if tradeMock {
					sender = r.w.Ops.SendMockOnOutcome
				}
				fireFn := func() {
					fills, fillErrs, sends = fireTriple(sender, tradePick)
					if r.w.Ops.FireTimeListJSON != nil {
						fireTimeListJSON = r.w.Ops.FireTimeListJSON()
					}
				}
				triggerMs := start.UnixMilli()
				if triggerMs <= 0 {
					triggerMs = time.Now().UnixMilli()
				}
				if r.w.Ops.WithFireArbID != nil {
					r.w.Ops.WithFireArbID(arbID, strategyType, triggerMs, fireFn)
				} else {
					fireFn()
				}
				fireEnd = time.Now()
				plats := make([]string, 0, tradePick.count())
				for i := 0; i < tradePick.count(); i++ {
					plats = append(plats, tradePick.Legs[i].Platform)
				}
				r.noteFireLatency(plats, fireStart)
				if tradeMock {
					r.recentMark(fbMockTripleKey(tradePick), tradePick.At)
					r.w.ReleaseMockFire()
				} else if r.w.Ops.NoteOpenOrdersWritten != nil {
					r.w.Ops.NoteOpenOrdersWritten(lockKey)
				}
				ordered = true
			}
		} else {
			if !tradeMock {
				orderBlockSource = yesno.OrderBlockSource(&r.w.Ops, lockKey)
			}
			lockBlocked = orderBlockSource == ""
		}
	}
	placedN, maxN := yesno.OrderCountSnapshot(&r.w.Ops)

	for i, p := range all {
		selected := tradeOK && sameTriple(p, tradePick)
		isTrade := ordered && selected
		predOK, predSnap := predictTripleBookDetail(p)
		if isTrade {
			hit := GrabHit{Pick: p, Legs: r.snapTripleLegs(p), Limits: lim}
			hit.ArbOppNo = arbID
			hit.TimeListJSON = fireTimeListJSON
			hit.Fills, hit.FillErrs, hit.Sends = fills, fillErrs, sends
			plats := make([]string, 0, p.count())
			for i := 0; i < p.count(); i++ {
				plats = append(plats, p.Legs[i].Platform)
			}
			trace := yesno.FireTraceBase(arbID, platform, start, computeStart, fireStart, fireEnd, plats, r.w.Ops.BookAgeMs)
			execution := map[string]any{
				"ordered": true, "order_qty": p.Qty, "fills": fills,
				"order_count": placedN, "max_order_count": maxN,
			}
			orderDeps := deps
			if simOn {
				orderDeps.simOrders = true
				if tradeMock {
					execution["execution_mode"] = "fb_mock"
					orderDeps.onOrdersWritten = nil
				} else {
					execution["execution_mode"] = "sim"
				}
			}
			hit.ExtData = yesno.ExtDataJSON(p.SizeCheck.Snapshot, predSnap, trace, execution)
			SaveGrabHitAsync(orderDeps, mapKey, hit)
			go NotifyGrab(ctx, mapKey, hit)
			continue
		}

		var reason string
		switch {
		case !p.SizeCheckOK:
			reason = "size_check_failed"
		case p.mockOnly() && !simOn:
			reason = "strategy_sim_disabled"
		case p.mockOnly() && r.w.Ops.SendMockOnOutcome == nil:
			reason = "mock_execution_unavailable"
		case p.mockOnly() && r.recentSeen(fbMockTripleKey(p)):
			reason = "mock_repeat"
		case !predOK:
			reason = "predict_fee_shares_gt_book"
		case orderBlockSource != "":
			reason = "non_terminal_orders"
		case lockBlocked:
			reason = "map_key_lock_unavailable"
		case selected && prefireBlockReason != "":
			reason = prefireBlockReason
		case orderCapHit:
			reason = "max_order_count_reached"
		default:
			reason = "not_selected_for_order"
		}
		detail := yesno.OrderBlockDetail(reason, p.SizeCheck.FailReason, orderBlockSource)
		key := watchgroup.HitKey{
			Kind: p.Kind, Indices: [3]int{p.Legs[0].Index, p.Legs[1].Index, func() int {
				if p.count() > 2 {
					return p.Legs[2].Index
				}
				return -1
			}()},
			Prices: p.Prices, Depths: p.LegSizes, Cost: p.Per, Quantity: p.Qty, SkipReason: reason,
		}
		if detail != "" {
			key.SkipReason += "/" + detail
		}
		// A single snapshot can contain many platform combinations. Keep all
		// audit rows, but use one stable alert signature for the blocked state.
		// Quote and depth changes do not represent a new blocked condition.
		if yesno.ShouldAlertBlockedReason(reason) && reason != "fb_order_failed_poly_not_sent" && reason != "fb_poly_serial_price_limit" {
			key.Prices = [3]float64{}
			key.Depths = [3]float64{}
			key.Cost = 0
			key.Quantity = 0
		}
		if r.recentSeen(key) {
			continue
		}
		r.recentMark(key, p.At)
		hit := GrabHit{Pick: p, Legs: r.snapTripleLegs(p), Limits: lim, DryRun: true, SkipOrderReason: reason}
		audit := map[string]any{
			"node": conf.GetRunNode(), "map_key": mapKey, "ordered": false,
			"order_count": placedN, "max_order_count": maxN,
			"selected_for_order": selected, "order_qty": p.Qty,
			"blocked_at_ms": time.Now().UnixMilli(), "trigger_platform": platform,
			"trigger_at_ms": start.UnixMilli(),
		}
		yesno.SetOrderBlockAudit(audit, reason, detail)
		if selected && prefireBlockReason != "" {
			audit["prefire_check"] = prefireBlockDetail
		}
		if reason == "non_terminal_orders" {
			audit["order_block_source"] = orderBlockSource
		}
		hit.ExtData = yesno.ExtDataJSON(p.SizeCheck.Snapshot, predSnap, audit)
		SaveGrabHitAsync(deps, mapKey, hit)
		shouldNotify := selected || (!tradeOK && i == bestBlocked)
		if !r.w.Ops.BacktestMode && shouldNotify && yesno.ShouldAlertBlockedReason(reason) {
			go NotifyGrab(ctx, mapKey, hit)
		}
	}
}

func bestBlockedPickIndex(picks []TriplePick) int {
	best := -1
	for i, pick := range picks {
		if pick.SizeCheckOK && predictTripleBookOK(pick) {
			continue
		}
		if best < 0 || pick.Per < picks[best].Per {
			best = i
		}
	}
	return best
}

func fbMockTripleKey(p TriplePick) watchgroup.HitKey {
	return watchgroup.HitKey{Kind: "fb_mock_" + p.Kind, Indices: [3]int{p.Legs[0].Index, p.Legs[1].Index, func() int {
		if p.count() > 2 {
			return p.Legs[2].Index
		}
		return -1
	}()}}
}

func sameTriple(a, b TriplePick) bool {
	if a.Kind != b.Kind || a.BuyYes != b.BuyYes {
		return false
	}
	for i := 0; i < 3; i++ {
		if a.Legs[i].Index != b.Legs[i].Index {
			return false
		}
	}
	return true
}

func predictTripleBookOK(p TriplePick) bool {
	ok, _ := predictTripleBookDetail(p)
	return ok
}

func predictTripleBookDetail(p TriplePick) (ok bool, snap map[string]any) {
	legs := make([]map[string]any, 0, 3)
	ok = true
	for i := 0; i < p.count(); i++ {
		fit, need, have := p.Legs[i].PredictFeeSharesFitBook(p.buyYesAt(i), p.Qty)
		legs = append(legs, map[string]any{
			"platform": p.Legs[i].Platform, "need": need, "book": have, "ok": fit,
		})
		if !fit {
			ok = false
		}
	}
	snap = map[string]any{"predict_fee_shares": legs}
	return ok, snap
}

func fireTriple(send watchgroup.LegSender, pick TriplePick) (fills [3]float64, errs [3]error, sends [3]watchgroup.SendResult) {
	if send == nil {
		return
	}
	sendOne := func(i int) {
		res, err := send(pick.Legs[i].Index, pick.buyYesAt(i), pick.Prices[i], pick.Qty, uint8(i+1))
		sends[i], fills[i], errs[i] = res, res.Fill, err
	}

	// FB is the first leg. Poly is submitted only after FB has succeeded.
	fb := -1
	for i := 0; i < pick.count(); i++ {
		if strings.EqualFold(pick.Legs[i].Platform, appcommon.PlatformFB) {
			fb = i
			break
		}
	}
	if fb >= 0 {
		sendOne(fb)
		if !fbLegSucceeded(sends[fb], errs[fb]) {
			return
		}
	}

	// Poly legs are always sent serially after the FB gate.
	for i := 0; i < pick.count(); i++ {
		if i == fb || !strings.EqualFold(pick.Legs[i].Platform, appcommon.PlatformPolymarket) {
			continue
		}
		sendOne(i)
	}

	// Preserve parallelism for any non-Poly legs, but only after FB succeeds.
	var wg sync.WaitGroup
	for i := 0; i < pick.count(); i++ {
		if i == fb || strings.EqualFold(pick.Legs[i].Platform, appcommon.PlatformPolymarket) {
			continue
		}
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			sendOne(i)
		}()
	}
	wg.Wait()
	// 单腿成交不全时 flatten（暂时关闭）
	// for i := 0; i < 3; i++ {
	// 	othersOK := true
	// 	for j := 0; j < 3; j++ {
	// 		if i == j {
	// 			continue
	// 		}
	// 		if fills[j] <= 0 {
	// 			othersOK = false
	// 			break
	// 		}
	// 	}
	// 	if fills[i] > 0 && !othersOK && r.w.Ops.FlattenOnOutcome != nil {
	// 		r.w.Ops.FlattenOnOutcome(pick.Legs[i].Index, pick.BuyYes, fills[i], 0)
	// 	}
	// }
	return fills, errs, sends
}

func fbLegSucceeded(res watchgroup.SendResult, err error) bool {
	if err != nil || res.Pending {
		return false
	}
	// RoutedPeer is the distributed execution acknowledgement. The local
	// process has no fill count yet, but the remote FB leg was accepted and
	// Poly must continue with the same FB-first sequence.
	return res.RoutedPeer || res.Fill > 0 || res.OrderedQty > 0
}

// OnBookUpdateAfterReplay 回测：本 snapshot 全部盘口写入后试一次 1X2（避免同一毫秒重复落库）。
func (r *Runner) OnBookUpdateAfterReplay() {
	if r.w == nil || !r.w.Ops.BacktestMode {
		return
	}
	r.grabOneBacktest()
	r.grabCrossBacktest()
}

// TryTriplePick 只读试算（历史扫描等）。
func (r *Runner) TryTriplePick() (TriplePick, bool) {
	return r.bestTriplePick()
}

func (r *Runner) grabCrossBacktest() {
	if r == nil || r.w == nil || !r.w.Ops.BacktestMode {
		return
	}
	lim := r.limits()
	for _, p := range r.TryCrossPicks() {
		SaveGrabHit(r.w.Context(), r.persistDeps(), r.w.MapKey, GrabHit{Pick: p, Legs: r.snapTripleLegs(p), Limits: lim})
	}
}

func (r *Runner) grabOneBacktest() {
	lim := r.limits()
	all := r.allTriplePicks(lim)
	_, ok := bestTripleFrom(all)
	if !ok {
		return
	}
	ctx := r.w.Context()
	deps := r.persistDeps()
	mapKey := r.w.MapKey
	for _, p := range all {
		SaveGrabHit(ctx, deps, mapKey, GrabHit{Pick: p, Legs: r.snapTripleLegs(p), Limits: lim})
	}
}
