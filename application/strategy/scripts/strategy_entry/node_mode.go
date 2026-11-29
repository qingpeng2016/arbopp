package strategyentry

import (
	"context"
	"fmt"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderisk"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderoute"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	"go.uber.org/zap"
)

func (e *Entry) NodeProfile() *noderoute.Profile {
	if e == nil {
		return nil
	}
	v := e.nodeProf.Load()
	if v == nil {
		return nil
	}
	p, _ := v.(*noderoute.Profile)
	return p
}

func (e *Entry) Relay() *noderelay.Hub {
	if e == nil {
		return nil
	}
	return e.relay
}

func (e *Entry) initNodeMode(ctx context.Context) error {
	if e == nil {
		return fmt.Errorf("strategy_entry: entry nil")
	}
	if conf.IsNodeAllMode() {
		return nil
	}
	node := conf.GetRunNode()
	if e.nodeCfgRepo == nil || e.nodeRouteRepo == nil {
		return fmt.Errorf("node %s: node_config/node_route repo not wired", node)
	}
	prof, err := noderoute.Load(ctx, e.nodeCfgRepo, e.nodeRouteRepo)
	if err != nil {
		return fmt.Errorf("node %s: load route: %w", node, err)
	}
	if prof == nil {
		return fmt.Errorf("node %s: empty profile", node)
	}
	if len(prof.Edges) == 0 {
		return fmt.Errorf("node %s: no enabled outbound routes", node)
	}
	e.nodeProf.Store(prof)
	e.relayRisk = noderisk.NewGuard(ctx, prof, e.thresholdRepo, node)
	if e.relayRisk != nil {
		e.relayRisk.SetStatRepo(e.statRepo)
	}
	e.startRelayBookPushLoop(ctx)
	e.relay = noderelay.NewHub(ctx, prof, e.onRelayBook, e.onRelayHedge, e.onRelayHedgeAck, e.relayRisk)
	if e.relay == nil {
		e.nodeProf.Store(nil)
		return fmt.Errorf("node %s: relay hub not started", node)
	}
	if e.relayRisk != nil {
		e.relayRisk.SetPeerPing(func() { e.relay.PingPeers() })
		e.relayRisk.Start()
	}
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "node-relay-started", []notification.FieldPair{
		{Key: "node", Value: prof.NodeCode},
		{Key: "local", Value: prof.LocalPlatform},
		{Key: "listen", Value: prof.RelayListen},
	})
	return nil
}

func (e *Entry) onRelayBook(p noderelay.BookPayload) {
	if e == nil {
		return
	}
	if e.relayRisk != nil {
		e.relayRisk.RecordMirrorBook(p.Platform)
	}
	mapKey := strings.TrimSpace(p.MapKey)
	if mapKey == "" {
		return
	}
	e.mu.Lock()
	r := e.watches[mapKey]
	e.mu.Unlock()
	if r == nil || r.ws == nil {
		return
	}
	r.ws.ingestMirrorBook(p)
}

func (e *Entry) onRelayHedge(cmd noderelay.HedgeCmd) noderelay.HedgeAck {
	if e == nil {
		return yesno.BuildHedgeAck(cmd, watchgroup.SendResult{}, fmt.Errorf("entry nil"))
	}
	mapKey := strings.TrimSpace(cmd.MapKey)
	e.mu.Lock()
	r := e.watches[mapKey]
	e.mu.Unlock()
	if r == nil || r.ws == nil {
		err := fmt.Errorf("no watch for map_key=%s", mapKey)
		logger.GetLogger().Warn("relay-hedge-rejected", zap.String("map_key", mapKey), zap.String("arb_id", cmd.ArbID), zap.Error(err))
		return yesno.BuildHedgeAck(cmd, watchgroup.SendResult{}, err)
	}
	idx := ResolveHedgeOutcomeIndex(r.ws.Outcomes, cmd)
	if idx < 0 {
		err := fmt.Errorf("hedge leg not in watch: book_id=%s token=%s pmo=%s",
			cmd.BookID, cmd.LegTokenID, cmd.PlatformMarketOutcomeID)
		logger.GetLogger().Warn("relay-hedge-rejected",
			zap.String("map_key", mapKey),
			zap.String("platform", cmd.Platform),
			zap.String("arb_id", cmd.ArbID),
			zap.Error(err))
		return yesno.BuildHedgeAck(cmd, watchgroup.SendResult{}, err)
	}
	logger.GetLogger().Info("relay-hedge-recv",
		zap.String("map_key", mapKey),
		zap.String("platform", cmd.Platform),
		zap.String("arb_id", cmd.ArbID),
		zap.Int("outcome_index", idx),
		zap.Bool("buy_yes", cmd.BuyYes),
		zap.Float64("px", cmd.Px),
		zap.Float64("qty", cmd.Qty),
		zap.Bool("sim", e.Params().SimOrdersEnabled))
	prof := e.NodeProfile()
	if prof != nil && !prof.IsLocalPlatform(cmd.Platform) {
		err := fmt.Errorf("hedge platform %s not local on this node", cmd.Platform)
		return yesno.BuildHedgeAck(cmd, watchgroup.SendResult{}, err)
	}
	res, err := r.ws.sendOnOutcome(idx, cmd.BuyYes, cmd.Px, cmd.Qty, cmd.SideNo)
	persist := yesno.PersistGrab{
		OppRepo:            e.oppRepo,
		OrderRepo:          e.orderRepo,
		OnOrdersWritten:    e.MarkMapKeyOpenOrders,
		ScopeForOutcomeIDs: r.ws.ScopeForOutcomeIDs,
		SimOrders:          e.Params().SimOrdersEnabled,
	}
	yesno.SaveInboundHedgeAsync(persist, mapKey, cmd, res, err)
	ack := yesno.BuildHedgeAck(cmd, res, err)
	logger.GetLogger().Info("relay-hedge-ack",
		zap.String("map_key", mapKey),
		zap.String("arb_id", cmd.ArbID),
		zap.String("status", ack.Status),
		zap.Float64("fill", ack.Fill),
		zap.String("platform_order_id", ack.PlatformOrderID),
		zap.String("err", ack.ErrMsg))
	return ack
}

func (e *Entry) onRelayHedgeAck(ack noderelay.HedgeAck) {
	if e == nil {
		return
	}
	mapKey := strings.TrimSpace(ack.MapKey)
	logger.GetLogger().Info("relay-hedge-ack-recv",
		zap.String("map_key", mapKey),
		zap.String("arb_id", ack.ArbID),
		zap.String("platform", ack.Platform),
		zap.String("status", ack.Status),
		zap.Float64("fill", ack.Fill),
		zap.String("platform_order_id", ack.PlatformOrderID),
		zap.String("err", ack.ErrMsg))
	yesno.ApplyOutboundHedgeAckAsync(yesno.PersistGrab{
		OrderRepo:       e.orderRepo,
		OnOrdersWritten: e.MarkMapKeyOpenOrders,
	}, ack)
}

func (e *Entry) stopRelay() {
	if e == nil {
		return
	}
	if e.relay != nil {
		e.relay.Stop()
		e.relay = nil
	}
	if e.relayRisk != nil {
		e.relayRisk.Stop()
		e.relayRisk = nil
	}
	e.nodeProf.Store(nil)
}