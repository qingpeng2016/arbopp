package strategyentry

import (
	"context"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderoute"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/distributed"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

func (e *Entry) NodeProfile() *noderoute.Profile {
	if e == nil || e.distributed == nil {
		return nil
	}
	return e.distributed.Profile()
}

func (e *Entry) Relay() *noderelay.Hub {
	if e == nil || e.distributed == nil {
		return nil
	}
	return e.distributed.Hub()
}

func (e *Entry) initNodeMode(ctx context.Context) error {
	if e.distributed == nil {
		return nil
	}
	return e.distributed.Start(ctx, e.startRelayBookPushLoop, e.onRelayBook, e.onRelayHedge)
}

func (e *Entry) stopNodeMode() {
	if e.distributed != nil {
		e.distributed.Stop()
	}
}

func (e *Entry) onRelayBook(p noderelay.BookPayload) {
	if e == nil {
		return
	}
	isHTTP := p.Kind == noderelay.BookHTTPRound
	if e.httpFeed.Load() != isHTTP {
		return
	}
	if guard := e.distributed.Guard(); guard != nil && (!isHTTP || len(p.HTTPBooks) != 0) {
		guard.RecordMirrorBook(p.Platform)
	}
	mapKey := strings.TrimSpace(p.MapKey)
	if mapKey == "" {
		return
	}
	e.mu.Lock()
	var w *watch
	if r := e.watches[mapKey]; r != nil {
		w = r.ws
	}
	e.mu.Unlock()
	if w == nil || !w.feedActive() || w.httpFeed != isHTTP {
		return
	}
	if isHTTP {
		w.ingestHTTPMirror(p)
	} else {
		w.ingestMirrorBook(p)
	}
}

func (e *Entry) onRelayHedge(cmd noderelay.HedgeCmd) {
	if e == nil {
		return
	}
	mapKey := strings.TrimSpace(cmd.MapKey)
	e.mu.Lock()
	r := e.watches[mapKey]
	e.mu.Unlock()
	strategyType := strings.TrimSpace(cmd.StrategyType)
	if strategyType == "" {
		strategyType = "BINARY_YES_NO"
	}
	orders := distributed.InboundOrders{
		OppRepo:          e.oppRepo,
		OrderRepo:        e.orderRepo,
		MonitorOrderRepo: e.monitorOrderRepo,
		OnOrdersWritten: func(key string) {
			e.MarkMapKeyOpenOrders(watchgroup.StrategyLockKey(key, strategyType))
		},
	}
	simOrders := func() bool { return e.simulationForMapKey(mapKey) }
	if r == nil || r.ws == nil {
		e.distributed.HandleHedge(cmd, mapKey, nil, nil, simOrders, orders)
		return
	}
	sender := r.ws.Ops.SendOnOutcome
	if simOrders() {
		sender = r.ws.Ops.SendMockOnOutcome
	}
	e.distributed.HandleHedge(cmd, mapKey, r.ws.Outcomes, sender, simOrders, orders)
}
