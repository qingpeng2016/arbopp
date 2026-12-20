package yesno

import (
	"math"
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
)

// polyMinBuyNotionalUSDC 与 maker_arb 签名层一致：Poly 限价买单 makerAmount 须 ≥ $1。
const polyMinBuyNotionalUSDC = 1.0

// LegOrderGateResult 单腿在限价下的份额/金额预检（发单前）。
type LegOrderGateResult struct {
	OK         bool
	FailReason string
	Snapshot   map[string]any
}

func failLegGate(reason string, snap map[string]any) LegOrderGateResult {
	if snap == nil {
		snap = map[string]any{}
	}
	snap["ok"] = false
	snap["fail_reason"] = reason
	return LegOrderGateResult{FailReason: reason, Snapshot: snap}
}

func passLegGate(snap map[string]any) LegOrderGateResult {
	snap["ok"] = true
	return LegOrderGateResult{OK: true, Snapshot: snap}
}

// CheckLegOrderGate 按当前 best_ask（限价）预估该平台 order_qty / 支出金额是否满足规则。
func (s ExecSide) CheckLegOrderGate(buyYes bool, netQty float64, amt AmountLimits) LegOrderGateResult {
	plat := strings.ToUpper(strings.TrimSpace(s.Platform))
	px := SidePx(s.Side, buyYes)
	base := map[string]any{
		"platform": plat, "buy_yes": buyYes, "net_qty": netQty,
		"limit_px": px, "outcome_id": s.OutcomeID,
	}
	if !(netQty > 0) {
		return failLegGate("net_qty_invalid", base)
	}
	if !book.ValidPrice(px) {
		return failLegGate("limit_px_invalid", base)
	}

	orderQty := s.OrderShares(buyYes, netQty)
	base["order_qty"] = orderQty
	spend := polyBuyNotionalUSDC(px, orderQty)
	if spend > 0 {
		base["order_amount_usdc"] = spend
	}

	switch plat {
	case appcommon.PlatformFB:
		return s.checkFBOrderGate(buyYes, netQty, px, amt, base)
	case appcommon.PlatformPolymarket:
		return s.checkPolyOrderGate(buyYes, netQty, orderQty, px, amt, base)
	case appcommon.PlatformSxbet:
		return s.checkSXOrderGate(orderQty, base)
	default:
		return s.checkShareMinOrderGate(buyYes, netQty, orderQty, base)
	}
}

func (s ExecSide) checkFBOrderGate(buyYes bool, netQty, px float64, amt AmountLimits, base map[string]any) LegOrderGateResult {
	if !buyYes {
		return failLegGate("fb_buy_no_unsupported", base)
	}
	odds := 1 / px
	if !(odds > 1) {
		return failLegGate("fb_odds_invalid", base)
	}
	base["decimal_odds"] = odds

	minPayout := s.FBMinPayoutQty(buyYes)
	base["min_payout_qty"] = minPayout
	if minPayout > 0 && netQty+1e-12 < minPayout {
		return failLegGate("below_platform_min_payout_qty", base)
	}

	cfgMinStake := amt.fbMinStakeCNY()
	base["cfg_min_stake"] = amt.fbMinStake()
	base["cfg_min_stake_cny"] = cfgMinStake

	stake := broker.FBStakeForShares(netQty, odds)
	base["stake"] = stake
	if stake <= 0 {
		return failLegGate("fb_stake_zero", base)
	}
	if cfgMinStake > 0 && stake+1e-12 < cfgMinStake {
		return failLegGate("fb_stake_below_min", base)
	}
	if maxCNY := amt.fbMaxStakeCNY(); maxCNY > 0 && stake > maxCNY+1e-12 {
		base["max_order_amount"] = amt.MaxOrderAmount
		base["max_order_amount_cny"] = maxCNY
		return failLegGate("fb_stake_above_max", base)
	}
	minNet := FBMinNetQtyForStake(cfgMinStake, odds)
	if minNet > 0 && netQty+1e-12 < minNet {
		base["min_net_qty_for_stake"] = minNet
		return failLegGate("fb_net_qty_below_min_stake", base)
	}
	return passLegGate(base)
}

func (s ExecSide) checkPolyOrderGate(buyYes bool, netQty, orderQty, px float64, amt AmountLimits, base map[string]any) LegOrderGateResult {
	if r := s.checkShareMinOrderGate(buyYes, netQty, orderQty, base); !r.OK {
		return r
	}
	notional := polyBuyNotionalUSDC(px, orderQty)
	base["order_amount_usdc"] = notional
	if amt.MaxOrderAmount > 0 && notional > amt.MaxOrderAmount+1e-9 {
		base["max_order_amount"] = amt.MaxOrderAmount
		return failLegGate("poly_notional_above_max", base)
	}
	if buyYes {
		minN := amt.polyMinBuyUSDC()
		if notional+1e-12 < minN {
			base["min_notional_usdc"] = minN
			return failLegGate("poly_notional_below_min", base)
		}
	}
	return passLegGate(base)
}

func (s ExecSide) checkSXOrderGate(stakeUSDC float64, base map[string]any) LegOrderGateResult {
	if !(stakeUSDC > 0) {
		return failLegGate("sx_stake_zero", base)
	}
	return passLegGate(base)
}

func (s ExecSide) checkShareMinOrderGate(buyYes bool, netQty, orderQty float64, base map[string]any) LegOrderGateResult {
	minSz := s.quote(buyYes).MinSize()
	base["min_order_size"] = minSz
	if minSz > 0 && orderQty+1e-12 < minSz {
		return failLegGate("below_platform_min_order_size", base)
	}
	if minSz > 0 && netQty+1e-12 < minSz {
		return failLegGate("below_platform_min_payout_qty", base)
	}
	return passLegGate(base)
}

func polyBuyNotionalUSDC(price, shares float64) float64 {
	if !book.ValidPrice(price) || !(shares > 0) {
		return 0
	}
	raw := price * shares
	return math.Floor(raw*100+1e-9) / 100
}

type legGateSpec struct {
	name   string
	side   ExecSide
	buyYes bool
}

// ApplyLegOrderGates 在两腿限价与 net_qty 上预检；失败时覆写 OrderSizeCheckResult。
func ApplyLegOrderGates(chk OrderSizeCheckResult, yes, no ExecSide, yesBuyYes, noBuyYes bool, amt AmountLimits) OrderSizeCheckResult {
	return applyLegOrderGates(chk, []legGateSpec{
		{"yes", yes, yesBuyYes},
		{"no", no, noBuyYes},
	}, amt)
}

// ApplyTripleLegOrderGates 1X2 三路同质 buyYes 预检。
func ApplyTripleLegOrderGates(chk OrderSizeCheckResult, legs [3]ExecSide, buyYes bool, amt AmountLimits) OrderSizeCheckResult {
	specs := []legGateSpec{
		{"leg1", legs[0], buyYes},
		{"leg2", legs[1], buyYes},
		{"leg3", legs[2], buyYes},
	}
	return applyLegOrderGates(chk, specs, amt)
}

func applyLegOrderGates(chk OrderSizeCheckResult, specs []legGateSpec, amt AmountLimits) OrderSizeCheckResult {
	if !chk.OK || !(chk.Qty > 0) {
		return chk
	}
	gateLegs := make([]map[string]any, 0, len(specs))
	for _, leg := range specs {
		qty := chk.qtyForPlatform(leg.side.Platform, chk.Qty)
		r := leg.side.CheckLegOrderGate(leg.buyYes, qty, amt)
		snap := r.Snapshot
		if snap == nil {
			snap = map[string]any{}
		}
		snap["leg"] = leg.name
		gateLegs = append(gateLegs, snap)
		if !r.OK {
			chk.OK = false
			chk.FailReason = r.FailReason
			out := cloneMap(chk.Snapshot)
			out["leg_order_gates"] = gateLegs
			out["fail_reason"] = r.FailReason
			out["ok"] = false
			chk.Snapshot = out
			return chk
		}
	}
	out := cloneMap(chk.Snapshot)
	out["leg_order_gates"] = gateLegs
	chk.Snapshot = out
	return chk
}
