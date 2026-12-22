package strategyentry

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ordertimelist"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestWatchBindsExecutionFromStartupNode(t *testing.T) {
	for _, node := range []string{"ALL", "PRED"} {
		t.Run(node, func(t *testing.T) {
			t.Setenv("RUN_NODE", node)
			e := NewEntry(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			params := defaultParams()
			params.SimOrdersEnabled = true
			e.paramBox.Store(params)

			// Existing watchers and new watchers on the same Entry use the startup mode.
			t.Setenv("RUN_NODE", "SXBET")
			w := newWatch(t.Context(), e, group{MapKey: "match", Outcomes: []entity.MarketOutcome{
				{Platform: "POLYMARKET"}, {Platform: "PREDICT"}, {Platform: "FB"},
			}})
			routed := node != "ALL"
			if (w.Ops.ResolveFireOpportunity != nil) != routed || (w.publishBook != nil) != routed || (w.mayInitiate != nil) != routed {
				t.Fatalf("wrong execution callbacks for %s", node)
			}
			if routed {
				return
			}

			trigger := time.Now().UnixMilli()
			var timeline ordertimelist.TimeList
			w.Ops.WithFireArbID("ALL-one", "BINARY_YES_NO", trigger, func() {
				for i := range w.Outcomes {
					fill, err := w.Ops.SendOnOutcome(i, i == 0, 0.4, 5, uint8(i+1))
					if err != nil || fill.Fill != 5 || fill.RoutedPeer {
						t.Fatalf("leg %d: result=%+v err=%v", i, fill, err)
					}
				}
				if err := json.Unmarshal([]byte(w.Ops.FireTimeListJSON()), &timeline); err != nil {
					t.Fatal(err)
				}
			})
			if timeline.TriggerKind != ordertimelist.TriggerWS || timeline.TriggerMS != trigger {
				t.Fatalf("wrong timeline trigger: %+v", timeline)
			}
			for _, platform := range []string{"POLYMARKET", "PREDICT", "FB"} {
				if timeline.PreAPIMS[platform] < trigger || timeline.TerminalMS[platform].KnownMS < timeline.PreAPIMS[platform] {
					t.Fatalf("wrong timing for %s: %+v", platform, timeline)
				}
			}
			if w.Ops.FireTimeListJSON() != "" {
				t.Fatal("timeline leaked beyond fire window")
			}
		})
	}
}
