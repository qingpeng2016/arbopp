package strategyentry

import (
	"context"
	"fmt"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"go.uber.org/zap"
)

const fbSaleGateTimeout = 8 * time.Second

// fbSaleProbeTimeout 单场报价超时。卡住的一场不能把下一轮拖到整段 8s。
const fbSaleProbeTimeout = 2 * time.Second

// fbSaleGateInterval 各场并行复检封盘。一轮回来后至少再隔这么久。整轮 reconcile 仍是 20s。
const fbSaleGateInterval = 200 * time.Millisecond

// fbPreFireSaleTimeout 下单前再确认一次开盘。超时按未确认，两边都不发。
const fbPreFireSaleTimeout = 500 * time.Millisecond

type fbSaleGate struct {
	mu        sync.Mutex
	closed    map[string]bool    // map_key → 上次判定为封盘
	sminAlert map[string]float64 // map|market|type → 已报警的 smin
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
	var wg sync.WaitGroup
	for _, it := range items {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(it item) {
			defer wg.Done()
			if ctx.Err() != nil {
				return
			}
			closed, quotes := e.probeFBSale(ctx, it.g)
			if it.rw.ws != nil && len(quotes) > 0 {
				it.rw.ws.applyFBLiveQuotes(quotes)
			}
			e.alertFBMinStake(ctx, it.key, quotes)
			if !closed {
				return
			}
			e.mu.Lock()
			cur, ok := e.watches[it.key]
			if ok && cur == it.rw {
				e.noteFBSaleGate(ctx, it.key, true)
				cur.cancel()
				delete(e.watches, it.key)
			}
			e.mu.Unlock()
		}(it)
	}
	wg.Wait()
}

// fbSaleOpenForFire 下单前打一次报价。只有 ss==1 才允许随后并发发两腿。
func (w *watch) fbSaleOpenForFire(outcomeIndex int) (bool, error) {
	if w == nil || w.entry == nil || outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) {
		return false, fmt.Errorf("fb sale check unavailable")
	}
	sel, ok := fbSelection(&w.Outcomes[outcomeIndex])
	if !ok {
		return false, fmt.Errorf("fb selection missing")
	}
	sess := w.entry.FBUserSession()
	if !sess.Ready() {
		return false, fmt.Errorf("fb user token is not ready")
	}
	parent := w.Context()
	if parent == nil {
		parent = context.Background()
	}
	cctx, cancel := context.WithTimeout(parent, fbPreFireSaleTimeout)
	defer cancel()
	start := time.Now()
	open, err := broker.FBUserSelectionsSaleOpen(cctx, sess.APIBase, sess.Token, []httpentity.FBSelection{sel})
	logger.InfoZ(parent, "strategy_entry-fb-prefire-sale",
		zap.String("map_key", w.MapKey),
		zap.Int("outcome_index", outcomeIndex),
		zap.Int64("market_id", sel.MarketID),
		zap.Int("selection", sel.Type),
		zap.Bool("open", open && err == nil),
		zap.Duration("elapsed", time.Since(start)),
		zap.Error(err))
	return open, err
}

// probeFBSale 用和封盘检查同一条实时报价判断是否开售，并带回 smin/smax。
func (e *Entry) probeFBSale(ctx context.Context, g group) (closed bool, quotes []broker.FBLiveQuote) {
	sels := fbSelectionsForGroup(g)
	if len(sels) == 0 {
		return false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, fbSaleProbeTimeout)
	defer cancel()
	sess := e.FBUserSession()
	if !sess.Ready() {
		return e.fbGroupMarketClosed(ctx, g), nil
	}
	rows, err := broker.FBUserSelectionQuotes(cctx, sess.APIBase, sess.Token, sels)
	if err != nil {
		return false, nil
	}
	for _, row := range rows {
		if row.SaleStatus != 1 || !(row.Odds > 1) {
			closed = true
		}
	}
	return closed, rows
}

func (e *Entry) alertFBMinStake(ctx context.Context, mapKey string, quotes []broker.FBLiveQuote) {
	if e == nil || len(quotes) == 0 {
		return
	}
	cfg := e.Params().FBMinStake
	if !(cfg > 0) {
		cfg = 10
	}
	if e.fbSaleGate == nil {
		e.fbSaleGate = &fbSaleGate{}
	}
	cfgCNY := broker.FBStakeCNY(cfg)
	for _, row := range quotes {
		if !(row.MinStake > 0) || row.MinStake <= cfgCNY+1e-9 {
			e.fbSaleGate.clearSMinAlert(mapKey, row.MarketID, row.Type)
			continue
		}
		if !e.fbSaleGate.noteSMin(mapKey, row.MarketID, row.Type, row.MinStake) {
			continue
		}
		logger.InfoZ(ctx, "strategy_entry-fb-smin-above-config",
			zap.String("map_key", mapKey),
			zap.Int64("market_id", row.MarketID),
			zap.Int("selection", row.Type),
			zap.Float64("smin_cny", row.MinStake),
			zap.Float64("fb_min_stake", cfg),
			zap.Float64("fb_min_stake_cny", cfgCNY))
		_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "FB smin 高于配置", []notification.FieldPair{
			{Key: "map_key", Value: mapKey},
			{Key: "market", Value: fmt.Sprintf("%d", row.MarketID)},
			{Key: "selection", Value: fmt.Sprintf("%d", row.Type)},
			{Key: "smin_cny", Value: fmt.Sprintf("%g", row.MinStake)},
			{Key: "fb_min_stake", Value: fmt.Sprintf("%g", cfg)},
			{Key: "fb_min_stake_cny", Value: fmt.Sprintf("%g", cfgCNY)},
		})
	}
}

func (g *fbSaleGate) noteSMin(mapKey string, market int64, typ int, smin float64) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sminAlert == nil {
		g.sminAlert = map[string]float64{}
	}
	key := fmt.Sprintf("%s|%d|%d", mapKey, market, typ)
	if prev, ok := g.sminAlert[key]; ok && prev == smin {
		return false
	}
	g.sminAlert[key] = smin
	return true
}

func (g *fbSaleGate) clearSMinAlert(mapKey string, market int64, typ int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.sminAlert, fmt.Sprintf("%s|%d|%d", mapKey, market, typ))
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
