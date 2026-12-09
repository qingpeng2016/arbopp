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
	openBlocked := yesno.HasBlockingOpenOrders(&r.w.Ops, mapKey)
	simOn := yesno.SimOrdersEnabled(&r.w.Ops)

	var tradePick TriplePick
	var tradeOK, tradeMock bool
	r.recent.Prune(all[0].At)
	for _, p := range all {
		mock := p.mockOnly()
		if mock && !simOn {
			continue
		}
		if !p.SizeCheckOK || (watchgroup.HasFB(platform) && !mock) {
			continue
		}
		if mock && (r.w.Ops.SendMockOnOutcome == nil || !r.recent[fbMockTripleKey(p)].IsZero()) {
			continue
		}
		if !mock && (!r.canTrade(p.Legs[0].Platform) || !r.canTrade(p.Legs[1].Platform) || !r.canTrade(p.Legs[2].Platform)) {
			continue
		}
		if !predictTripleBookOK(p) {
			continue
		}
		if !tradeOK || (tradeMock && !mock) || (tradeMock == mock && p.Per < tradePick.Per) {
			tradePick, tradeOK, tradeMock = p, true, mock
		}
	}

	r.noteDetectLatency(platform, start, computeStart)

	var fills [3]float64
	var fillErrs [3]error
	var sends [3]watchgroup.SendResult
	ordered := false
	orderCapHit := false
	lockBlocked := false
	globalFireBlocked := false
	fireIntervalBlocked := false
	fbMarketBlocked := false
	fbMarketBlockReason := ""
	if tradeOK && !tradeMock && !openBlocked {
		if blocked, why := yesno.BlockFireIfFBPrecheck(&r.w.Ops, tradePick.Legs[0], tradePick.Legs[1], tradePick.Legs[2]); blocked {
			fbMarketBlocked = true
			fbMarketBlockReason = why
			if r.w.Ops.NotifyFBFirePrecheckSkipped != nil {
				for _, leg := range tradePick.Legs {
					if strings.EqualFold(strings.TrimSpace(leg.Platform), appcommon.PlatformFB) {
						r.w.Ops.NotifyFBFirePrecheckSkipped(mapKey, why, leg.Index)
						break
					}
				}
			}
		}
	}
	arbID := ""
	var fireStart, fireEnd time.Time
	var fireTimeListJSON string
	if tradeOK && !openBlocked && !fbMarketBlocked && ctx.Err() == nil {
		if yesno.GlobalFireLockEnabled(&r.w.Ops) {
			if !yesno.TryAcquireGlobalFire(&r.w.Ops) {
				globalFireBlocked = true
			} else {
				defer yesno.ReleaseGlobalFire(&r.w.Ops)
			}
		}
		if !globalFireBlocked {
			if (tradeMock && r.w.TryAcquireMockFire()) || (!tradeMock && yesno.TryAcquireMapKeyFire(&r.w.Ops, mapKey)) {
				if !tradeMock && !yesno.TryConsumeOrderSlot(&r.w.Ops) {
					yesno.ReleaseMapKeyFire(&r.w.Ops, mapKey)
					orderCapHit = true
				} else if !yesno.TryReserveFireInterval(&r.w.Ops) {
					fireIntervalBlocked = true
					if tradeMock {
						r.w.ReleaseMockFire()
					} else {
						yesno.ReleaseMapKeyFire(&r.w.Ops, mapKey)
					}
				} else {
					arbID = yesno.NewArbID()
					fireStart = time.Now()
					strategyType := StrategyTypeYesTriple
					if !tradePick.BuyYes {
						strategyType = StrategyTypeNoTriple
					}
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
					r.noteFireLatency([]string{
						tradePick.Legs[0].Platform, tradePick.Legs[1].Platform, tradePick.Legs[2].Platform,
					}, fireStart)
					if tradeMock {
						r.recent[fbMockTripleKey(tradePick)] = tradePick.At
						r.w.ReleaseMockFire()
					} else if r.w.Ops.NoteOpenOrdersWritten != nil {
						r.w.Ops.NoteOpenOrdersWritten(mapKey)
					}
					ordered = true
				}
			} else {
				lockBlocked = true
			}
		}
	}
	placedN, maxN := yesno.OrderCountSnapshot(&r.w.Ops)

	for _, p := range all {
		if watchgroup.HasFB(platform) && !p.mockOnly() {
			continue
		}
		isTrade := ordered && sameTriple(p, tradePick)
		predOK, predSnap := predictTripleBookDetail(p)
		if isTrade {
			hit := GrabHit{Pick: p, Legs: r.snapTripleLegs(p), Limits: lim}
			hit.ArbOppNo = arbID
			hit.TimeListJSON = fireTimeListJSON
			hit.Fills, hit.FillErrs, hit.Sends = fills, fillErrs, sends
			plats := []string{p.Legs[0].Platform, p.Legs[1].Platform, p.Legs[2].Platform}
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
		case p.mockOnly() && !r.recent[fbMockTripleKey(p)].IsZero():
			reason = "mock_repeat"
		case !p.mockOnly() && (!r.canTrade(p.Legs[0].Platform) || !r.canTrade(p.Legs[1].Platform) || !r.canTrade(p.Legs[2].Platform)):
			reason = "account_unavailable"
		case !predOK:
			reason = "predict_fee_shares_gt_book"
		case openBlocked:
			reason = "non_terminal_orders"
		case globalFireBlocked:
			reason = "global_fire_lock_held"
		case fireIntervalBlocked:
			reason = "fire_min_interval"
		case fbMarketBlocked:
			reason = "fb_fire_precheck_blocked"
			if fbMarketBlockReason != "" {
				reason = fbMarketBlockReason
			}
		case lockBlocked:
			reason = "map_key_lock_unavailable"
		case orderCapHit:
			reason = "max_order_count_reached"
		default:
			reason = "not_selected_for_order"
		}
		key := watchgroup.HitKey{
			Kind: p.Kind, Indices: [3]int{p.Legs[0].Index, p.Legs[1].Index, p.Legs[2].Index},
			Prices: p.Prices, Depths: p.LegSizes, Cost: p.Per, Quantity: p.Qty, SkipReason: reason,
		}
		if !r.recent[key].IsZero() {
			continue
		}
		r.recent[key] = p.At
		hit := GrabHit{Pick: p, Legs: r.snapTripleLegs(p), Limits: lim, DryRun: true, SkipOrderReason: reason}
		hit.ExtData = yesno.ExtDataJSON(p.SizeCheck.Snapshot, predSnap, map[string]any{
			"node": conf.GetRunNode(), "map_key": mapKey, "ordered": false,
			"skip_order_reason": reason, "order_count": placedN, "max_order_count": maxN,
		})
		SaveGrabHitAsync(deps, mapKey, hit)
	}
}

func fbMockTripleKey(p TriplePick) watchgroup.HitKey {
	return watchgroup.HitKey{Kind: "fb_mock_" + p.Kind, Indices: [3]int{p.Legs[0].Index, p.Legs[1].Index, p.Legs[2].Index}}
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
	for i := range p.Legs {
		fit, need, have := p.Legs[i].PredictFeeSharesFitBook(p.BuyYes, p.Qty)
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
	var wg sync.WaitGroup
	wg.Add(3)
	for i := 0; i < 3; i++ {
		i := i
		go func() {
			defer wg.Done()
			if send == nil {
				return
			}
			res, err := send(pick.Legs[i].Index, pick.BuyYes, pick.Prices[i], pick.Qty, uint8(i+1))
			sends[i], fills[i], errs[i] = res, res.Fill, err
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

// OnBookUpdateAfterReplay 回测：本 snapshot 全部盘口写入后试一次 1X2（避免同一毫秒重复落库）。
func (r *Runner) OnBookUpdateAfterReplay() {
	if r.w == nil || !r.w.Ops.BacktestMode {
		return
	}
	r.grabOneBacktest()
}

// TryTriplePick 只读试算（历史扫描等）。
func (r *Runner) TryTriplePick() (TriplePick, bool) {
	return r.bestTriplePick()
}

func (r *Runner) grabOneBacktest() {
	if !r.orderMu.TryLock() {
		return
	}
	defer r.orderMu.Unlock()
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

func (r *Runner) canTrade(platform string) bool {
	if r.w.Ops.CanTrade == nil {
		return false
	}
	return r.w.Ops.CanTrade(platform)
}
