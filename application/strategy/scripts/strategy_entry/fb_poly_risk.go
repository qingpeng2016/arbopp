package strategyentry

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"go.uber.org/zap"
)

type prefireRESTParams struct {
	enabled                bool
	timeout, maxAge        time.Duration
	cooldownProbeInterval  time.Duration
	cooldownRecheckEnabled bool
}

func (e *Entry) loadFBPolyRiskParams(ctx context.Context) (book.PolyJumpLimits, prefireRESTParams) {
	ms := func(key string) time.Duration {
		v := e.threshold(ctx, key)
		if v <= 0 || v > 120000 {
			return 0
		}
		return time.Duration(v * float64(time.Millisecond))
	}
	jump := book.PolyJumpLimits{Enabled: e.threshold(ctx, "fb_poly_jump_enabled") == 1}
	if jump.Enabled {
		jump.ShortWindow = ms("fb_poly_jump_short_window_ms")
		jump.LongWindow = ms("fb_poly_jump_long_window_ms")
		jump.Cooldown = ms("fb_poly_jump_cooldown_ms")
		jump.ShortDelta = e.threshold(ctx, "fb_poly_jump_short_delta")
		jump.LongDelta = e.threshold(ctx, "fb_poly_jump_long_delta")
	}
	rest := prefireRESTParams{enabled: e.threshold(ctx, "fb_poly_prefire_rest_enabled") == 1}
	if rest.enabled {
		rest.timeout = ms("fb_poly_prefire_rest_timeout_ms")
		rest.maxAge = ms("fb_poly_prefire_rest_max_age_ms")
		rest.cooldownRecheckEnabled = jump.Enabled && e.threshold(ctx, "fb_poly_jump_recheck_enabled") == 1
		if jump.Enabled && e.threshold(ctx, "fb_poly_jump_probe_enabled") == 1 {
			rest.cooldownProbeInterval = ms("fb_poly_jump_probe_interval_ms")
		}
	}
	return jump, rest
}

func (w *watch) polyRiskToken(index int, buyYes bool) string {
	oc := w.OutcomeAt(index)
	if oc == nil || oc.Platform != appcommon.PlatformPolymarket {
		return ""
	}
	if buyYes {
		return strings.TrimSpace(oc.YesTokenID)
	}
	return strings.TrimSpace(oc.NoTokenID)
}

// fbPolyJumpCheck 检查实际买入方向的 Poly token。
func (w *watch) fbPolyJumpCheck(index int, buyYes bool, detail map[string]any) string {
	token := w.polyRiskToken(index, buyYes)
	if token == "" {
		return "fb_poly_jump_token_missing"
	}
	return w.Books.PolyJumpAssessment(token, time.Now(), w.entry.Params().jump, detail)
}

type fbCooldownProbe struct {
	started, finished time.Time
	result            map[string]any
}

const cooldownRecheckInterval = 500 * time.Millisecond

func (w *watch) fbPolyCooldownRecheckAllowed(order watchgroup.FBPolyOrderCheck, detail map[string]any) bool {
	p := w.entry.Params()
	if !p.jump.Enabled || !p.prefireREST.enabled || !p.prefireREST.cooldownRecheckEnabled {
		detail["status"] = "disabled"
		return false
	}
	now := time.Now()
	w.cooldownProbeMu.Lock()
	defer w.cooldownProbeMu.Unlock()
	if now.Sub(w.cooldownRechecks[order.FBIndex]) < cooldownRecheckInterval {
		detail["status"] = "rate_limited"
		return false
	}
	if w.cooldownRechecks == nil {
		w.cooldownRechecks = make(map[int]time.Time)
	}
	w.cooldownRechecks[order.FBIndex] = now
	detail["status"] = "checking"
	return true
}

// fbPolyCooldownProbe 异步采集本次突变期间 FB 是否仍开盘及实时赔率。
// 每场、每个 FB 选项限频且只允许一个请求在途。结果仅写日志和后续机会快照，
// 不作为放行依据，不占用下单锁，冷却结束仍需执行完整 REST 复核。
func (w *watch) fbPolyCooldownProbe(order watchgroup.FBPolyOrderCheck, detail map[string]any) {
	cfg := w.entry.Params().prefireREST
	interval := cfg.cooldownProbeInterval
	if !cfg.enabled || interval < 500*time.Millisecond || cfg.timeout <= 0 || cfg.timeout > 5*time.Second {
		detail["status"] = "disabled"
		return
	}
	sel, ok := fbSelection(w.OutcomeAt(order.FBIndex))
	sess := w.entry.FBUserSession()
	if !ok || !sess.Ready() || w.Context().Err() != nil {
		detail["status"] = "unavailable"
		return
	}
	now := time.Now()
	w.cooldownProbeMu.Lock()
	if now.Sub(w.cooldownRechecks[order.FBIndex]) < interval {
		w.cooldownProbeMu.Unlock()
		detail["status"] = "rate_limited"
		return
	}
	if w.cooldownProbes == nil {
		w.cooldownProbes = make(map[int]fbCooldownProbe)
	}
	previous := w.cooldownProbes[order.FBIndex]
	if previous.result != nil && now.Sub(previous.finished) <= interval+cfg.timeout {
		detail["previous"] = previous.result
	}
	if !previous.started.IsZero() && (previous.finished.IsZero() || now.Sub(previous.started) < interval) {
		w.cooldownProbeMu.Unlock()
		detail["status"] = "rate_limited"
		return
	}
	w.cooldownProbes[order.FBIndex] = fbCooldownProbe{started: now}
	w.cooldownProbeMu.Unlock()
	detail["status"] = "scheduled"
	go func() {
		ctx, cancel := context.WithTimeout(w.Context(), cfg.timeout)
		defer cancel()
		rows, err := broker.FBUserSelectionQuotes(ctx, sess.APIBase, sess.Token, []httpentity.FBSelection{sel})
		finished := time.Now()
		result := map[string]any{
			"requested": order, "started_at_ms": now.UnixMilli(), "checked_at_ms": finished.UnixMilli(),
			"elapsed_ms": finished.Sub(now).Milliseconds(), "quote_failed": err != nil || len(rows) != 1,
		}
		if err == nil && len(rows) == 1 {
			result["fb_quote"] = rows[0]
		}
		w.cooldownProbeMu.Lock()
		w.cooldownProbes[order.FBIndex] = fbCooldownProbe{started: now, finished: finished, result: result}
		w.cooldownProbeMu.Unlock()
		logger.InfoZ(w.Context(), "strategy_entry-fb-poly-cooldown-probe", zap.String("map_key", w.MapKey), zap.Any("probe", result))
	}()
}

// fbPolyRESTCheck 并行重新读取 FB 实时报价和 Poly REST 盘口。
// 保持已选定方向、份额和限价不变，按新盘口验证它们仍可执行且有足够收益。
// 失败整组退出，避免临时改量造成落库、签名或两腿份额不一致。
func (w *watch) fbPolyRESTCheck(order watchgroup.FBPolyOrderCheck, detail map[string]any) (reason string) {
	p := w.entry.Params()
	cfg := p.prefireREST
	detail["timeout_ms"] = cfg.timeout.Milliseconds()
	detail["max_age_ms"] = cfg.maxAge.Milliseconds()
	detail["requested"] = order
	if cfg.timeout <= 0 || cfg.timeout > 5*time.Second || cfg.maxAge <= 0 || cfg.maxAge > 5*time.Second {
		return "fb_poly_rest_invalid_config"
	}
	token := w.polyRiskToken(order.PolyIndex, order.PolyBuyYes)
	fb := w.OutcomeAt(order.FBIndex)
	if token == "" || fb == nil || w.entry.poly == nil {
		return "fb_poly_rest_unavailable"
	}
	sel, ok := fbSelection(fb)
	sess := w.entry.FBUserSession()
	if !ok || !sess.Ready() {
		return "fb_poly_rest_unavailable"
	}
	ctx, cancel := context.WithTimeout(w.Context(), cfg.timeout)
	defer cancel()
	start := time.Now()
	var rows []broker.FBLiveQuote
	var b *httpentity.OrderBookResponse
	var fbErr, polyErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		rows, fbErr = broker.FBUserSelectionQuotes(ctx, sess.APIBase, sess.Token, []httpentity.FBSelection{sel})
	})
	wg.Go(func() { b, polyErr = w.entry.poly.GetOrderBook(ctx, httpentity.GetOrderBookRequest{TokenID: token}) })
	wg.Wait()
	detail["elapsed_ms"] = time.Since(start).Milliseconds()
	detail["fb_error"] = fbErr != nil
	detail["poly_error"] = polyErr != nil
	detail["timeout"] = ctx.Err() == context.DeadlineExceeded
	detail["cancelled"] = ctx.Err() == context.Canceled
	if len(rows) == 1 {
		detail["fb_quote"] = rows[0]
	}
	if b != nil {
		detail["poly_book_at_ms"] = b.Timestamp
		detail["poly_tick_size"] = b.TickSize
		detail["poly_min_order_size"] = b.MinOrderSize
	}
	// 即使 Poly 请求失败，已经获得的 FB 封盘报价仍是明确的拦截原因。
	if fbErr == nil && len(rows) == 1 && rows[0].SaleStatus != 1 {
		w.notifyPrefireClosed(w.Context(), order.FBIndex, sel, rows[0])
		return "fb_sale_closed"
	}
	if ctx.Err() != nil || time.Since(start) > cfg.maxAge || fbErr != nil || polyErr != nil || len(rows) != 1 || b == nil || b.AssetID != token {
		return "fb_poly_rest_quote_failed"
	}
	w.clearPrefireClosed(sel)
	best := 1.0
	for _, ask := range b.Asks {
		if price := number(ask.Price); book.ValidPrice(price) && number(ask.Size) > 0 {
			best = min(best, price)
		}
	}
	detail["poly_best_ask"] = best
	defer func() {
		logger.InfoZ(w.Context(), "strategy_entry-fb-poly-prefire-rest",
			zap.String("map_key", w.MapKey), zap.String("token", token),
			zap.Float64("fb_odds", rows[0].Odds), zap.Float64("poly_best_ask", best),
			zap.Float64("qty", order.Qty), zap.String("skip_reason", reason),
			zap.Duration("elapsed", time.Since(start)))
	}()
	// REST 读到的突变也要拦截，不能依赖 WS 已经赶上这次变价。
	if p.jump.Enabled && book.ValidPrice(best) && math.Abs(best-order.PolyPrice)+1e-9 >= min(p.jump.ShortDelta, p.jump.LongDelta) {
		return "fb_poly_jump_rest_difference"
	}
	return checkFBPolyRESTOrderDetail(order, rows[0], b, p, time.Now(), detail)
}

// checkFBPolyRESTOrder 纯计算：按新赔率、有效深度、实际签名金额和最差允许赔率重算成本。
// FB 本金按原订单赔率计算；Poly 限价包含发单滑点及签名层的分/份向下取整。
func checkFBPolyRESTOrder(o watchgroup.FBPolyOrderCheck, fb broker.FBLiveQuote, b *httpentity.OrderBookResponse, p Params, now time.Time) string {
	return checkFBPolyRESTOrderDetail(o, fb, b, p, now, map[string]any{})
}

func checkFBPolyRESTOrderDetail(o watchgroup.FBPolyOrderCheck, fb broker.FBLiveQuote, b *httpentity.OrderBookResponse, p Params, now time.Time, detail map[string]any) string {
	if b == nil || !book.ValidPrice(o.FBPrice) || !book.ValidPrice(o.PolyPrice) || !(o.Qty > 0) ||
		!(o.MaxCost > 0) || !(fb.Odds > 1) || math.IsInf(fb.Odds, 0) || fb.SaleStatus != 1 {
		return "fb_poly_rest_invalid_quote"
	}
	ts, err := strconv.ParseInt(b.Timestamp, 10, 64)
	age := now.Sub(time.UnixMilli(ts))
	detail["book_age_ms"] = age.Milliseconds()
	if err != nil || age < -time.Second || age > p.prefireREST.maxAge {
		return "fb_poly_rest_stale_book"
	}
	odds := 1 / o.FBPrice
	minOdds := yesno.FBPolyMinOdds(o.FBPrice)
	detail["fb_min_odds"] = minOdds
	if minOdds <= 1 || fb.Odds+1e-6 < minOdds {
		return "fb_poly_rest_fb_odds_changed"
	}
	stake := broker.FBStakeForShares(o.Qty, odds)
	detail["fb_stake_cny"] = stake
	configMin := p.FBMinStake
	if configMin <= 0 {
		configMin = 10
	}
	if !(fb.MinStake > 0 && fb.MaxStake >= fb.MinStake) || stake < max(fb.MinStake, broker.FBStakeCNY(configMin)) || stake > fb.MaxStake {
		return "fb_poly_rest_fb_stake_limit"
	}
	// 与 SendPoly 的签名输入保持一致（4 位小数输入，份额向下取整至 0.01）。
	slip := p.PredictSlippage
	if slip <= 0 {
		slip = defaultPredictSlippage
	}
	limit, shares, notional := yesno.FBPolySignedBuy(o.PolyPrice, o.Qty, slip)
	tick := number(b.TickSize)
	if !(tick > 0 && tick < 1) || math.Abs(limit/tick-math.Round(limit/tick)) > 1e-7 {
		return "fb_poly_rest_poly_tick_changed"
	}
	if !(shares > 0 && notional >= 1) || number(b.MinOrderSize) <= 0 || shares < number(b.MinOrderSize) {
		return "fb_poly_rest_poly_min_order"
	}
	signedPrice := notional / shares
	detail["poly_signed_price"] = signedPrice
	detail["poly_signed_qty"] = shares
	detail["poly_notional_usd"] = notional
	if !book.ValidPrice(signedPrice) {
		return "fb_poly_rest_poly_price_invalid"
	}
	var depth float64
	for _, ask := range b.Asks {
		price, size := number(ask.Price), number(ask.Size)
		if book.ValidPrice(price) && size > 0 && price <= signedPrice+1e-9 {
			depth += size
		}
	}
	detail["poly_depth_at_limit"] = depth
	if depth+1e-9 < shares {
		return "fb_poly_rest_poly_depth"
	}
	stakeUSD := broker.FBUSDSharesFromCNYPayout(stake)
	if p.MaxOrderAmount > 0 && (notional > p.MaxOrderAmount || stakeUSD > p.MaxOrderAmount) {
		return "fb_poly_rest_amount_limit"
	}
	if p.MaxOrderQty > 0 && o.Qty > p.MaxOrderQty {
		return "fb_poly_rest_qty_limit"
	}
	// 以最差可能兑付为分母；手续费使用限价范围内最大值（p*(1-p)）。
	cost, payout, fee, ok := yesno.FBPolyWorstCost(o, stake, minOdds, shares, notional)
	if !ok {
		return "fb_poly_rest_invalid_fee"
	}
	detail["rechecked_cost"] = cost
	detail["rechecked_payout"] = payout
	detail["rechecked_fee"] = fee
	detail["cost_limit"] = min(o.MaxCost, p.MaxCost, 1)
	if !(cost < min(o.MaxCost, p.MaxCost, 1)) {
		return "fb_poly_rest_cost_limit"
	}
	return ""
}
