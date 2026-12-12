package strategyentry

import (
	"context"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"go.uber.org/zap"
)

const fbSaleGateTimeout = 8 * time.Second

// fbSaleGateInterval 正在盯的场复检 FB 是否封盘。整轮 reconcile 仍是 20s。
const fbSaleGateInterval = 2 * time.Second

type fbSaleGate struct {
	mu     sync.Mutex
	closed map[string]bool // map_key → 上次 reconcile 判定为封盘
}

func (g *fbSaleGate) setClosed(mapKey string, closed bool) (logOpen, logClosed bool) {
	if g == nil || mapKey == "" {
		return false, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed == nil {
		g.closed = map[string]bool{}
	}
	was := g.closed[mapKey]
	if closed {
		g.closed[mapKey] = true
		return false, !was
	}
	delete(g.closed, mapKey)
	return was, false
}

func fbSelectionsForGroup(g group) []httpentity.FBSelection {
	var out []httpentity.FBSelection
	for i := range g.Outcomes {
		if g.Outcomes[i].Platform != appcommon.PlatformFB {
			continue
		}
		if sel, ok := fbSelection(&g.Outcomes[i]); ok {
			out = append(out, sel)
		}
	}
	return out
}

// fbGroupMarketClosed 为真表示该组不应启动或继续 Poly/FB 行情监控（FB 封盘或报价不可用）。
func (e *Entry) fbGroupMarketClosed(ctx context.Context, g group) bool {
	sels := fbSelectionsForGroup(g)
	if len(sels) == 0 {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, fbSaleGateTimeout)
	defer cancel()

	sess := e.FBUserSession()
	if sess.Ready() {
		open, err := broker.FBUserSelectionsSaleOpen(cctx, sess.APIBase, sess.Token, sels)
		if err != nil {
			return false
		}
		return !open
	}
	if e == nil || e.fb == nil {
		return false
	}
	session, err := e.fb.GetSession(cctx)
	if err != nil {
		return false
	}
	if !e.fb.HasQuoteCurrency() {
		matchID := sels[0].MatchID
		detail, err := e.fb.GetMatchDetail(cctx, session, matchID)
		if err != nil {
			return false
		}
		if detail.SaleStatus != nil && *detail.SaleStatus != 1 {
			return true
		}
		ws := make([]fbWatchSelection, 0, len(sels))
		for _, s := range sels {
			ws = append(ws, fbWatchSelection{selection: s})
		}
		return fbQuoteUpdatesClosed(fbDetailUpdates(ws, detail))
	}
	rows, err := e.fb.GetSelectionQuotes(cctx, session, sels)
	if err != nil {
		return false
	}
	ws := make([]fbWatchSelection, 0, len(sels))
	for _, s := range sels {
		ws = append(ws, fbWatchSelection{selection: s})
	}
	return fbQuoteUpdatesClosed(fbUpdates(ws, rows))
}

func fbQuoteUpdatesClosed(updates []fbQuoteUpdate) bool {
	for _, u := range updates {
		if len(u.asks) == 0 {
			return true
		}
	}
	return false
}

// sweepFBSaleGate 只停已经在盯、且 FB 已封盘的场。不开新场。
func (e *Entry) sweepFBSaleGate(ctx context.Context) {
	if e == nil || ctx.Err() != nil {
		return
	}
	type item struct {
		key string
		rw  *running
		g   group
	}
	e.mu.Lock()
	items := make([]item, 0, len(e.watches))
	for k, rw := range e.watches {
		items = append(items, item{key: k, rw: rw, g: rw.group})
	}
	e.mu.Unlock()
	for _, it := range items {
		if ctx.Err() != nil {
			return
		}
		if !e.fbGroupMarketClosed(ctx, it.g) {
			continue
		}
		e.mu.Lock()
		cur, ok := e.watches[it.key]
		if ok && cur == it.rw {
			e.noteFBSaleGate(ctx, it.key, true)
			cur.cancel()
			delete(e.watches, it.key)
		}
		e.mu.Unlock()
	}
}

func (e *Entry) noteFBSaleGate(ctx context.Context, mapKey string, closed bool) {
	if e == nil {
		return
	}
	if e.fbSaleGate == nil {
		e.fbSaleGate = &fbSaleGate{}
	}
	logOpen, logClosed := e.fbSaleGate.setClosed(mapKey, closed)
	switch {
	case logClosed:
		logger.InfoZ(ctx, "strategy_entry-fb-market-closed",
			zap.String("map_key", mapKey))
	case logOpen:
		logger.InfoZ(ctx, "strategy_entry-fb-market-open",
			zap.String("map_key", mapKey))
	}
}
