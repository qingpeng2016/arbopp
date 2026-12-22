package onextwo

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

type pendingDetect struct {
	outcomeID uint
	platform  string
	start     time.Time
}

// Runner 足球 1X2 三路全覆盖（YES 包 / NO 包）。
type Runner struct {
	w             *watchgroup.Watch
	outcomeGroups map[string]yesno.OutcomeGroup
	recent        watchgroup.RecentHits
	// pendingMu only protects pending-event coalescing. It is not held while
	// calculating or sending an order, so different strategy types can run in
	// parallel. The strategy-scoped map key lock is the execution gate.
	pendingMu sync.Mutex
	recentMu  sync.Mutex
	pending   atomic.Pointer[pendingDetect]
}

func (r *Runner) recentSeen(key watchgroup.HitKey) bool {
	r.recentMu.Lock()
	defer r.recentMu.Unlock()
	return !r.recent[key].IsZero()
}

func (r *Runner) recentMark(key watchgroup.HitKey, at time.Time) {
	r.recentMu.Lock()
	r.recent[key] = at
	r.recentMu.Unlock()
}

func (r *Runner) recentPrune(at time.Time) {
	r.recentMu.Lock()
	r.recent.Prune(at)
	r.recentMu.Unlock()
}

// Entry 绑定 watch，预建 OutcomeGroup。
func Entry(w *watchgroup.Watch) *Runner {
	return &Runner{
		w:             w,
		recent:        make(watchgroup.RecentHits),
		outcomeGroups: buildOutcomeGroups(w),
	}
}

func buildOutcomeGroups(w *watchgroup.Watch) map[string]yesno.OutcomeGroup {
	groups := map[string]yesno.OutcomeGroup{}
	n := w.OutcomeCount()
	for i := 0; i < n; i++ {
		oc := w.OutcomeAt(i)
		if oc == nil {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(oc.OutcomeType), "moneyline") {
			continue
		}
		key := w.OutcomeGroupKeyAt(i)
		if key == "" {
			continue
		}
		group := groups[key]
		group.AddMarketOutcome(oc, i, w.OutcomeAt)
		groups[key] = group
	}
	return groups
}

func (r *Runner) OnBookUpdate(outcomeID uint, platform string, start time.Time) {
	idx, ok := r.w.OutcomeIndex(outcomeID)
	if !ok {
		return
	}
	oc := r.w.OutcomeAt(idx)
	if oc == nil || !strings.EqualFold(strings.TrimSpace(oc.OutcomeType), "moneyline") {
		return
	}
	if r.w.Ops.BacktestMode {
		return
	}
	lim := r.limits()
	if lim.YesTripleMax <= 0 && lim.NoTripleMax <= 0 {
		return
	}
	if r.w.Ops.StrategyEnabled != nil && !r.w.Ops.StrategyEnabled(StrategyTypeYesTriple) && !r.w.Ops.StrategyEnabled(StrategyTypeNoTriple) {
		return
	}
	r.grabOne(outcomeID, platform, start)
}

func (r *Runner) limits() Limits {
	var lim Limits
	if r.w.Ops.OneX2Limits != nil {
		lim.YesTripleMax, lim.NoTripleMax = r.w.Ops.OneX2Limits()
	}
	if r.w.Ops.StrategyParams != nil {
		_, lim.MaxOrderQty = r.w.Ops.StrategyParams()
	}
	if r.w.Ops.FillShareMismatchPct != nil {
		lim.FillShareMismatchPct = r.w.Ops.FillShareMismatchPct()
	}
	lim.AmountLimits = yesno.AmountLimitsFromOps(&r.w.Ops)
	return lim
}

func (r *Runner) snapTripleLegs(pick TriplePick) [3]watchgroup.LegPersistSnap {
	var snaps [3]watchgroup.LegPersistSnap
	for i, leg := range pick.Legs {
		if i >= pick.count() {
			break
		}
		snaps[i] = leg.PersistQuote(pick.buyYesAt(i), pick.Costs[i], pick.LegSizes[i])
	}
	return snaps
}
