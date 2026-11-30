// Package standalone runs the execution path where every leg is owned by this process.
package standalone

import (
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

type WatchExecution struct {
	Outcomes      []persistententity.MarketOutcome
	CanTradeLocal func(string) bool
	SendLocal     watchgroup.LocalLegSender
	BeginTimeline func(int64)
	EndTimeline   func()
}

func (w *WatchExecution) Bind(ops *watchgroup.Ops) {
	ops.CanTrade = w.CanTradeLocal
	ops.SendOnOutcome = w.send
	ops.WithFireArbID = w.withFire
	ops.ResolveFireOpportunity = nil
}

func (w *WatchExecution) send(outcomeIndex int, buyYes bool, px, qty float64, _ uint8) (watchgroup.SendResult, error) {
	if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) || w.SendLocal == nil {
		return watchgroup.SendResult{}, nil
	}
	platform := strings.ToUpper(strings.TrimSpace(w.Outcomes[outcomeIndex].Platform))
	return w.SendLocal(outcomeIndex, platform, buyYes, px, qty)
}

func (w *WatchExecution) withFire(_ string, _ string, triggerUnixMs int64, fn func()) {
	if fn == nil {
		return
	}
	w.BeginTimeline(triggerUnixMs)
	defer w.EndTimeline()
	fn()
}
