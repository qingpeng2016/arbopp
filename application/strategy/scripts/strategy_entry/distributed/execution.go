package distributed

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

// WatchExecution owns the per-watch relay request and reservation state.
type WatchExecution struct {
	Runtime             *Runtime
	MapKey              string
	Outcomes            []persistententity.MarketOutcome
	Opportunities       OpportunityStore
	CanTradeLocal       func(string) bool
	SendLocal           watchgroup.LocalLegSender
	BeginTimeline       func(int64)
	EndTimeline         func()
	RecordPreAPI        func(string)
	RecordRelayTerminal func(string)

	arbID        atomic.Value
	strategyType atomic.Value
}

func (w *WatchExecution) Bind(ops *watchgroup.Ops) {
	ops.CanTrade = w.canTrade
	ops.SendOnOutcome = w.Send
	ops.WithFireArbID = w.WithFire
	ops.ResolveFireOpportunity = w.Opportunities.Resolve
}

func (w *WatchExecution) canTrade(platform string) bool {
	platform = strings.ToUpper(strings.TrimSpace(platform))
	return w.Runtime.CanTrade(platform, w.CanTradeLocal)
}

func (w *WatchExecution) Send(outcomeIndex int, buyYes bool, px, qty float64, relaySideNo uint8) (watchgroup.SendResult, error) {
	if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) {
		return watchgroup.SendResult{}, nil
	}
	oc := &w.Outcomes[outcomeIndex]
	platform := strings.ToUpper(strings.TrimSpace(oc.Platform))
	if prof := w.Runtime.Profile(); prof != nil && !prof.IsLocalPlatform(platform) {
		if prof.EdgeForPlatform(platform) == nil {
			return watchgroup.SendResult{}, errors.New("no relay edge for platform " + platform)
		}
		hub := w.Runtime.Hub()
		if hub == nil {
			return watchgroup.SendResult{}, errors.New("relay hub unavailable for platform " + platform)
		}
		cmd := noderelay.HedgeCmd{
			MapKey:                  w.MapKey,
			Platform:                platform,
			BookID:                  PlatformBookWireID(platform, oc, buyYes),
			LegTokenID:              relayLegTokenForWire(platform, oc, buyYes),
			PlatformMarketOutcomeID: strings.TrimSpace(oc.PlatformMarketOutcomeID),
			BuyYes:                  buyYes,
			Px:                      px,
			Qty:                     qty,
		}
		arbID := ""
		if v := w.arbID.Load(); v != nil {
			if id, _ := v.(string); strings.TrimSpace(id) != "" {
				arbID = strings.TrimSpace(id)
			}
		}
		if arbID == "" {
			arbID = yesno.NewArbID()
		}
		cmd.ArbID = arbID
		if v := w.strategyType.Load(); v != nil {
			if st, _ := v.(string); strings.TrimSpace(st) != "" {
				cmd.StrategyType = strings.TrimSpace(st)
			}
		}
		if relaySideNo > 0 {
			cmd.SideNo = relaySideNo
		}
		cmd.ClientOrderID = noderelay.LegClientOrderID(arbID, cmd)
		cmd.ArbOppNo = arbID
		w.RecordPreAPI(platform)
		err := hub.SendHedge(platform, cmd)
		w.RecordRelayTerminal(platform)
		if err != nil {
			return watchgroup.SendResult{}, err
		}
		// 对端写 RELAY_IN 到共享库；发起侧不落 RELAY_OUT 行。
		return watchgroup.SendResult{RoutedPeer: true, ClientOrderID: cmd.ClientOrderID}, nil
	}
	return w.SendLocal(outcomeIndex, platform, buyYes, px, qty)
}

func (w *WatchExecution) WithFire(arbID, strategyType string, triggerUnixMs int64, fn func()) {
	if fn == nil {
		return
	}
	arbID = strings.TrimSpace(arbID)
	strategyType = strings.TrimSpace(strategyType)
	if arbID != "" {
		w.arbID.Store(arbID)
		defer w.arbID.Store("")
	}
	if strategyType != "" {
		w.strategyType.Store(strategyType)
		defer w.strategyType.Store("")
	}
	w.BeginTimeline(triggerUnixMs)
	defer w.EndTimeline()
	// Reserve the row asynchronously while the legs are being sent.
	if arbID != "" {
		mapKey := strings.TrimSpace(w.MapKey)
		go w.reserveOpportunity(mapKey, arbID, strategyType)
	}
	fn()
}

func (w *WatchExecution) reserveOpportunity(mapKey, arbID, strategyType string) {
	if w.Opportunities.Repo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := w.Opportunities.Reserve(ctx, mapKey, arbID, arbID, strategyType)
	if err != nil {
		notification.SendErrorLog(ctx, "strategy_entry-ReserveFireOpportunityFailed",
			zap.String("map_key", mapKey), zap.String("arb_id", arbID), zap.Error(err))
	}
}
