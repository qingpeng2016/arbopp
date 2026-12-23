package yesno

import (
	"encoding/json"
	"math"
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
)

// OrderSizeCheckInput 多平台限价 FAK 下单前份额检查入参。
//
// 口径：
//   - BestAsks[i]：平台 i 卖一，POLY 发单限价另计滑点。
//   - AskSizes[i]：该限价档挂单份额（平台原始份额）
//   - MaxOrderQty：config max_order_qty（净兑付份额上限）。0=不限制，只按金额和深度。
//   - 下限由各腿平台金额规则在 ResolveNetQtyBand 中推导
type OrderSizeCheckInput struct {
	Platforms                      []string
	BestAsks                       []float64
	AskSizes                       []float64
	LegMinQty                      []float64
	PriceOnly                      []bool // FB simulated legs with no upstream capacity data
	MaxOrderQty                    float64
	AmountLimits                   AmountLimits
	LegBuyYes                      []bool // 缺省为 true
	FBPolyEntryMaxShareMismatchPct float64
	LegCosts                       []float64 // net cost per guaranteed payout share
	PayoutMultiplier               float64   // 1 for YES coverage, 2 for NO triple
	AllowUnequalQty                bool
}

// OrderSizeCheckResult 下单前份额检查结果；FailReason/Snapshot 写入 arb_binary_opportunity.ext_data。
type OrderSizeCheckResult struct {
	OK               bool
	Qty              float64
	PolyQty          float64 // 非零时使用独立的 POLY 计划份额，Qty 为 FB 计划份额。
	PlatformMinPrice float64
	MinQty           float64
	MaxQty           float64
	PlatformMinQty   float64
	LegQty           []float64 // actual platform quantities, indexed by leg
	TargetQty        float64   // guaranteed payout quantity
	FailReason       string
	// Snapshot 完整检查现场，便于排查。
	Snapshot map[string]any
}

// CheckOrderSize 多平台下单份额检查（完整函数，便于排查）。
func CheckOrderSize(in OrderSizeCheckInput) OrderSizeCheckResult {
	n := len(in.BestAsks)
	legs := make([]map[string]any, 0, n)
	polyHigh := math.Inf(1)
	hasPoly := false
	for i := 0; i < n; i++ {
		plat := ""
		if i < len(in.Platforms) {
			plat = in.Platforms[i]
		}
		ask, sz := 0.0, 0.0
		if i < len(in.BestAsks) {
			ask = in.BestAsks[i]
		}
		if i < len(in.AskSizes) {
			sz = in.AskSizes[i]
		}
		leg := map[string]any{"platform": plat, "best_ask": ask, "ask_size": sz, "limit_px": ask}
		if strings.EqualFold(plat, appcommon.PlatformPolymarket) && in.AmountLimits.PolySlippage > 0 && ask > 0 && ask < 1 {
			hasPoly = true
			limit := broker.LimitPriceWithAbsSlip(ask, in.AmountLimits.PolySlippage)
			leg["limit_px"] = limit
			if capUSD := in.AmountLimits.MaxOrderAmount; capUSD > 0 {
				// Leave room for the full limit. The signer floors shares to hundredths.
				polyHigh = math.Min(polyHigh, math.Floor(math.Floor(capUSD*100+1e-9)/limit+1e-9)/100)
			}
		}
		if i < len(in.PriceOnly) && in.PriceOnly[i] {
			delete(leg, "ask_size")
			leg["price_only"] = true
		}
		if i < len(in.LegMinQty) && in.LegMinQty[i] > 0 {
			leg["min_payout_qty"] = in.LegMinQty[i]
		}
		legs = append(legs, leg)
	}
	base := map[string]any{
		"check":         "order_size",
		"max_order_qty": in.MaxOrderQty,
		"legs":          legs,
	}

	fail := func(reason string, extra map[string]any) OrderSizeCheckResult {
		snap := cloneMap(base)
		for k, v := range extra {
			snap[k] = v
		}
		snap["fail_reason"] = reason
		snap["ok"] = false
		return OrderSizeCheckResult{FailReason: reason, Snapshot: snap}
	}

	if n == 0 || len(in.AskSizes) != n {
		return fail("invalid_legs", map[string]any{
			"best_asks_len": len(in.BestAsks),
			"ask_sizes_len": len(in.AskSizes),
		})
	}
	minPrice := math.Inf(1)
	minQtyAtAsk := math.Inf(1)
	for i := 0; i < n; i++ {
		ask := in.BestAsks[i]
		if !(ask > 0) || math.IsNaN(ask) || math.IsInf(ask, 0) {
			return fail("best_ask_invalid", map[string]any{"leg_index": i, "best_ask": ask})
		}
		if ask < minPrice {
			minPrice = ask
		}
		if i < len(in.PriceOnly) && in.PriceOnly[i] {
			continue
		}
		sz := in.AskSizes[i]
		if !(sz > 0) || math.IsNaN(sz) || math.IsInf(sz, 0) {
			return fail("ask_size_invalid", map[string]any{"leg_index": i, "ask_size": sz})
		}
		if sz < minQtyAtAsk {
			minQtyAtAsk = sz
		}
	}

	if math.IsInf(minQtyAtAsk, 1) {
		return fail("missing_counterparty_depth", nil)
	}

	qtyLow, qtyHigh, bandOK, bandReason := ResolveNetQtyBand(in)
	extra := map[string]any{
		"platform_min_price": minPrice,
		"max_qty":            in.MaxOrderQty,
		"platform_min_qty":   minQtyAtAsk,
		"qty_low":            qtyLow,
		"qty_high":           qtyHigh,
		"amount_limits":      in.AmountLimits,
	}
	qty := minQtyAtAsk
	polyQty := 0.0
	rule := "use_platform_min_qty"
	if !bandOK && bandReason == "platform_depth_below_min_qty" {
		if len(in.Platforms) == 2 && isFBPolyPair(in.Platforms[0], in.Platforms[1]) {
			extra["depth_shortfall_qty"] = qtyLow - minQtyAtAsk
			extra["depth_shortfall_pct"] = (qtyLow - minQtyAtAsk) / qtyLow
			extra["max_share_mismatch_pct"] = in.FBPolyEntryMaxShareMismatchPct
		}
		polyQty = fbPolyShortDepthQty(in, qtyLow, minQtyAtAsk)
		if polyQty > 0 {
			bandOK = true
			qty = qtyLow
			rule = "fb_poly_entry_share_mismatch"
			extra["fb_order_qty"] = qty
			extra["poly_order_qty"] = polyQty
			extra["share_mismatch_pct"] = (qty - polyQty) / qty
		}
	}
	if !bandOK && in.AllowUnequalQty {
		if target, actual, cost, ok := flexibleUnequalPlan(in, qtyLow, qtyHigh); ok {
			bandOK = true
			qty = target
			extra["qty_rule"] = "flexible_min_profit"
			extra["target_qty"] = target
			extra["leg_qty"] = actual
			extra["flexible_total_cost"] = cost
			extra["flexible_profit"] = in.PayoutMultiplier*target - cost
			extra["flexible_share_mismatch"] = true
			// Return immediately because the ordinary common-qty rounding below
			// would erase the per-leg quantities selected by the optimizer.
			snap := cloneMap(base)
			for k, v := range extra {
				snap[k] = v
			}
			return OrderSizeCheckResult{OK: true, Qty: target, TargetQty: target, LegQty: actual, MinQty: qtyLow, MaxQty: qtyHigh, PlatformMinPrice: minPrice, PlatformMinQty: minQtyAtAsk, Snapshot: snap}
		}
	}
	if !bandOK {
		extra["fail_reason"] = bandReason
		return fail(bandReason, extra)
	}

	if qty+1e-12 < qtyLow {
		qty = qtyLow
		rule = "raise_to_qty_low"
	}
	if qty > qtyHigh+1e-12 {
		qty = qtyHigh
		rule = "cap_at_qty_high"
	}
	if hasPoly {
		// The unslipped band is a hard constraint. If the full slippage
		// allowance conflicts with FB's minimum, cap the POLY budget
		// instead of rejecting an otherwise executable hedge.
		minShares := math.Ceil(qtyLow*100-1e-9) / 100
		if !math.IsInf(polyHigh, 1) {
			extra["poly_full_slip_max_qty"] = polyHigh
			if qty > polyHigh && polyQty == 0 {
				qty = math.Min(qty, math.Max(minShares, polyHigh))
				rule = "cap_at_poly_limit"
				if polyHigh < minShares {
					rule = "cap_poly_budget_at_min_qty"
				}
			}
		}
		rounded := math.Floor(qty*100+1e-9) / 100
		if rounded >= minShares && polyQty == 0 {
			qty = rounded
		}
	}
	extra["order_qty"] = qty
	extra["qty_rule"] = rule
	extra["ok"] = true

	snap := cloneMap(base)
	for k, v := range extra {
		snap[k] = v
	}
	legQty := make([]float64, n)
	for i := range legQty {
		legQty[i] = qty
	}
	if polyQty > 0 {
		for i, plat := range in.Platforms {
			if strings.EqualFold(plat, appcommon.PlatformPolymarket) {
				legQty[i] = polyQty
			}
		}
	}
	return OrderSizeCheckResult{
		OK:               true,
		Qty:              qty,
		TargetQty:        qty,
		LegQty:           legQty,
		PolyQty:          polyQty,
		PlatformMinPrice: minPrice,
		MinQty:           qtyLow,
		MaxQty:           in.MaxOrderQty,
		PlatformMinQty:   minQtyAtAsk,
		Snapshot:         snap,
	}
}

// flexibleUnequalPlan permits each platform to receive a different quantity while
// guaranteeing target shares. Excess on a leg only exists to satisfy that leg's
// minimum stake. A positive worst-case profit is mandatory.
func flexibleUnequalPlan(in OrderSizeCheckInput, qtyLow, qtyHigh float64) (float64, []float64, float64, bool) {
	n := len(in.BestAsks)
	if n < 2 || len(in.LegCosts) != n || !(in.PayoutMultiplier > 0) {
		return 0, nil, 0, false
	}
	upper := qtyHigh
	for i := 0; i < n; i++ {
		if i < len(in.PriceOnly) && in.PriceOnly[i] {
			continue
		}
		upper = math.Min(upper, in.AskSizes[i])
	}
	if !(upper > 0) || math.IsInf(upper, 0) {
		return 0, nil, 0, false
	}
	candidates := []float64{upper, qtyLow, 0}
	for i := 0; i < n; i++ {
		lo, _ := LegNetQtyBounds(in.Platforms[i], i < len(in.LegBuyYes) && in.LegBuyYes[i], in.BestAsks[i], in.AmountLimits)
		candidates = append(candidates, lo)
	}
	bestProfit := -math.Inf(1)
	var bestQ float64
	var best []float64
	var bestCost float64
	for _, q := range candidates {
		q = math.Floor(math.Min(q, upper)*100+1e-9) / 100
		if q <= 0 {
			continue
		}
		actual := make([]float64, n)
		cost := 0.0
		valid := true
		for i := 0; i < n; i++ {
			lo, hi := LegNetQtyBounds(in.Platforms[i], i < len(in.LegBuyYes) && in.LegBuyYes[i], in.BestAsks[i], in.AmountLimits)
			actual[i] = math.Max(q, lo)
			if actual[i] > hi+1e-8 || (!(i < len(in.PriceOnly) && in.PriceOnly[i]) && actual[i] > in.AskSizes[i]+1e-8) {
				valid = false
				break
			}
			cost += actual[i] * in.LegCosts[i]
		}
		if !valid {
			continue
		}
		profit := in.PayoutMultiplier*q - cost
		if profit > bestProfit+1e-9 {
			bestProfit, bestQ, best, bestCost = profit, q, actual, cost
		}
	}
	return bestQ, best, bestCost, bestQ > 0 && bestProfit > 1e-8
}

// fbPolyShortDepthQty allows only a bounded POLY depth shortage. FB still
// needs executable depth (or a price-only quote) for its own minimum size.
func fbPolyShortDepthQty(in OrderSizeCheckInput, fbQty, availableQty float64) float64 {
	maxMismatch := in.FBPolyEntryMaxShareMismatchPct
	if !(maxMismatch > 0 && maxMismatch < 1) || len(in.BestAsks) != 2 || len(in.Platforms) != 2 ||
		!isFBPolyPair(in.Platforms[0], in.Platforms[1]) || (fbQty-availableQty)/fbQty > maxMismatch+1e-12 {
		return 0
	}
	fbIndex, polyIndex := 0, 1
	if strings.EqualFold(in.Platforms[0], appcommon.PlatformPolymarket) {
		fbIndex, polyIndex = 1, 0
	}
	fbPriceOnly := fbIndex < len(in.PriceOnly) && in.PriceOnly[fbIndex]
	if (!fbPriceOnly && in.AskSizes[fbIndex]+1e-12 < fbQty) ||
		(polyIndex < len(in.PriceOnly) && in.PriceOnly[polyIndex]) || in.AskSizes[polyIndex] != availableQty {
		return 0
	}
	polyBuyYes := true
	if polyIndex < len(in.LegBuyYes) {
		polyBuyYes = in.LegBuyYes[polyIndex]
	}
	polyMin, _ := LegNetQtyBounds(appcommon.PlatformPolymarket, polyBuyYes, in.BestAsks[polyIndex], in.AmountLimits)
	if availableQty+1e-12 < polyMin {
		return 0
	}
	return availableQty
}

func (r OrderSizeCheckResult) qtyForLeg(index int, platform string, commonQty float64) float64 {
	if index >= 0 && index < len(r.LegQty) && r.LegQty[index] > 0 {
		return r.LegQty[index]
	}
	return r.qtyForPlatform(platform, commonQty)
}

func (r OrderSizeCheckResult) qtyForPlatform(platform string, commonQty float64) float64 {
	if r.PolyQty > 0 && strings.EqualFold(platform, appcommon.PlatformPolymarket) {
		return r.PolyQty
	}
	return commonQty
}

// ExtDataJSON 将检查快照序列化为 ext_data 文本。
func ExtDataJSON(parts ...map[string]any) string {
	out := map[string]any{}
	for _, p := range parts {
		for k, v := range p {
			out[k] = v
		}
	}
	b, err := json.Marshal(out)
	if _, invalidNumber := err.(*json.UnsupportedValueError); invalidNumber {
		// An unlimited upper bound or an invalid quote must not erase the audit.
		normalizeAuditNumbers(out)
		b, err = json.Marshal(out)
	}
	if err != nil {
		return `{"error":"ext_data_marshal_failed"}`
	}
	return string(b)
}

func normalizeAuditNumbers(fields map[string]any) {
	for key, value := range fields {
		switch v := value.(type) {
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				fields[key] = nil
			}
		case map[string]any:
			nested := cloneMap(v)
			normalizeAuditNumbers(nested)
			fields[key] = nested
		case []map[string]any:
			rows := make([]map[string]any, len(v))
			for i, row := range v {
				rows[i] = cloneMap(row)
				normalizeAuditNumbers(rows[i])
			}
			fields[key] = rows
		}
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+8)
	for k, v := range in {
		out[k] = v
	}
	return out
}
