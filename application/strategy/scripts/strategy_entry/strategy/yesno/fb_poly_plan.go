package yesno

import (
	"math"
	"strconv"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/shopspring/decimal"
)

// FBPolySignedBuy 按实际 Poly 发单滑点、四位输入及两位签名精度计算金额。
// 机会试算和 REST 复核共用，避免卖一价格与实际签名金额使用不同口径。
func FBPolySignedBuy(price, qty, slip float64) (limit, shares, notional float64) {
	if !book.ValidPrice(price) || !(qty > 0) || math.IsInf(qty, 0) || math.IsNaN(slip) || math.IsInf(slip, 0) {
		return 0, 0, 0
	}
	px := decimal.RequireFromString(strconv.FormatFloat(broker.LimitPriceWithAbsSlip(price, slip), 'f', 4, 64))
	size := decimal.RequireFromString(strconv.FormatFloat(qty, 'f', 4, 64)).Truncate(2)
	return px.InexactFloat64(), size.InexactFloat64(), size.Mul(px).Truncate(2).InexactFloat64()
}

// FBPolyWorstCost 按允许的最差 FB 赔率和 Poly 签名金额计算每份净兑付成本。
func FBPolyWorstCost(o watchgroup.FBPolyOrderCheck, stake, minOdds, shares, notional float64) (cost, payout, fee float64, ok bool) {
	if !(shares > 0) || !(minOdds > 1) || !(o.PolyFee >= 0 && o.PolyFee < 1 && o.FBFee >= 0 && o.FBFee < 1) {
		return 0, 0, 0, false
	}
	payout = min(shares, broker.FBUSDSharesFromCNYPayout(stake*minOdds))
	if !(payout > 0) {
		return 0, 0, 0, false
	}
	fee = shares*Fee(min(notional/shares, 0.5), o.PolyFee) + o.Qty*Fee(1/minOdds, o.FBFee)
	cost = (broker.FBUSDSharesFromCNYPayout(stake) + notional + fee) / payout
	return cost, payout, fee, true
}

// FBPolyMinOdds 与 FB 实际下单允许赔率保持一致。
func FBPolyMinOdds(fbPrice float64) float64 {
	return math.Floor((1/fbPrice)*0.98*100) / 100
}

// capFBPolyPlanQty 在候选阶段按 Poly 含滑点的签名价格限制两腿共同份额。
// 只缩减已有可执行份额，绝不突破原来的深度、金额和最小份额限制。
func capFBPolyPlanQty(chk OrderSizeCheckResult, polyPrice, slip, maxAmount float64) OrderSizeCheckResult {
	if !chk.OK || !(maxAmount > 0) {
		return chk
	}
	limit, _, notional := FBPolySignedBuy(polyPrice, chk.Qty, slip)
	if !(limit > 0) || notional <= maxAmount {
		return chk
	}
	qty := math.Floor(PolyMaxNetQtyForBuyUSDC(maxAmount, limit)*100) / 100
	_, shares, amount := FBPolySignedBuy(polyPrice, qty, slip)
	if amount > maxAmount {
		qty = math.Round((qty-.01)*100) / 100
		_, shares, amount = FBPolySignedBuy(polyPrice, qty, slip)
	}
	chk.Snapshot["fb_poly_plan_amount"] = map[string]any{
		"original_qty": chk.Qty, "signed_limit": limit, "original_notional": notional,
		"capped_qty": qty, "signed_qty": shares, "signed_notional": amount, "max_amount": maxAmount,
	}
	if qty+1e-9 < chk.MinQty || !(qty > 0) || amount > maxAmount {
		chk.OK = false
		chk.FailReason = "fb_poly_plan_amount_below_min_qty"
		chk.Snapshot["ok"] = false
		chk.Snapshot["fail_reason"] = chk.FailReason
		return chk
	}
	chk.Qty = qty
	chk.Snapshot["order_qty"] = qty
	chk.Snapshot["qty_rule"] = "cap_at_poly_signed_amount"
	return chk
}

// FBPolyPlanCostCheck 在实时请求前，使用已发现机会的价格计算签名成本。
// 复核开关关闭时调用方跳过该逻辑；通过后仍须实际 REST 复核。
func FBPolyPlanCostCheck(o watchgroup.FBPolyOrderCheck, slip float64, detail map[string]any) string {
	if !book.ValidPrice(o.FBPrice) || !book.ValidPrice(o.PolyPrice) || !(o.Qty > 0) || math.IsInf(o.Qty, 0) {
		return "fb_poly_rest_invalid_quote"
	}
	limit, shares, notional := FBPolySignedBuy(o.PolyPrice, o.Qty, slip)
	minOdds := FBPolyMinOdds(o.FBPrice)
	stake := broker.FBStakeForShares(o.Qty, 1/o.FBPrice)
	detail["poly_limit_price"] = limit
	detail["poly_signed_qty"] = shares
	detail["poly_notional_usd"] = notional
	detail["fb_min_odds"] = minOdds
	detail["fb_stake_cny"] = stake
	cost, payout, fee, ok := FBPolyWorstCost(o, stake, minOdds, shares, notional)
	if !ok || !book.ValidPrice(notional/shares) || notional < 1 {
		return "fb_poly_rest_invalid_quote"
	}
	detail["rechecked_cost"] = cost
	detail["rechecked_payout"] = payout
	detail["rechecked_fee"] = fee
	detail["cost_limit"] = min(o.MaxCost, 1)
	if !(cost < min(o.MaxCost, 1)) {
		return "fb_poly_rest_cost_limit"
	}
	return ""
}
