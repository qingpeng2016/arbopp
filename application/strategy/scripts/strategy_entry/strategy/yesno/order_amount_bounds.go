package yesno

import (
	"math"
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
)

// AmountLimits 平台金额规则（Poly 最小名义为代码常量；FB 最小本金和单笔最大投入可配置）。
type AmountLimits struct {
	PolySlippage   float64 // POLY 买入绝对滑点，与实际发单共用。
	FBMinStake     float64
	MaxOrderAmount float64 // 单笔最大投入，美元。0=不限制。FB 下单前乘 6.6 换成人民币本金。
}

func (a AmountLimits) fbMinStakeCNY() float64 {
	return broker.FBStakeCNY(a.fbMinStake())
}

func (a AmountLimits) fbMaxStakeCNY() float64 {
	return broker.FBStakeCNY(a.MaxOrderAmount)
}

func (a AmountLimits) fbMinStake() float64 {
	if a.FBMinStake > 0 {
		return a.FBMinStake
	}
	return defaultFBMinStake
}

func (a AmountLimits) polyMinBuyUSDC() float64 {
	return polyMinBuyNotionalUSDC
}

// defaultFBMinStake 配置缺失时的 FB 最小本金兜底（与库内 fb_min_stake 应保持一致）。
const defaultFBMinStake = 10

// LegNetQtyBounds 单腿在限价 limitPx 下，为满足金额规则所需的净兑付份额区间 [min, max]。
// buyYes 与 OrderShares / 发单口径一致；max 可能为 +Inf。
func LegNetQtyBounds(platform string, buyYes bool, limitPx float64, amt AmountLimits) (minNet, maxNet float64) {
	maxNet = math.Inf(1)
	if !book.ValidPrice(limitPx) {
		return 0, maxNet
	}
	plat := strings.ToUpper(strings.TrimSpace(platform))
	switch plat {
	case appcommon.PlatformFB:
		if !buyYes {
			return 0, maxNet
		}
		odds := 1 / limitPx
		if !(odds > 1) {
			return 0, maxNet
		}
		minNet = FBMinNetQtyForStake(amt.fbMinStakeCNY(), odds)
		if amt.MaxOrderAmount > 0 {
			maxNet = FBMaxNetQtyForStake(amt.fbMaxStakeCNY(), odds)
		}
	case appcommon.PlatformPolymarket:
		if amt.MaxOrderAmount > 0 {
			maxNet = PolyMaxNetQtyForBuyUSDC(amt.MaxOrderAmount, limitPx)
		}
		// Both YES and NO tokens are bought via BUY.
		minNet = PolyMinNetQtyForBuyUSDC(amt.polyMinBuyUSDC(), limitPx)
	default:
	}
	return minNet, maxNet
}

// FBMinNetQtyForStake 最小净兑付份额，使 FBStakeForShares(qty, odds) >= minStake。
func FBMinNetQtyForStake(minStake, odds float64) float64 {
	if !(minStake > 0) || !(odds > 1) {
		return 0
	}
	start := minStake * odds / broker.FBCNYPerUSD
	for step := 0; step < 5000; step++ {
		qty := start + float64(step)*0.01
		if broker.FBStakeForShares(qty, odds)+1e-12 >= minStake {
			return qty
		}
	}
	return start
}

// FBMaxNetQtyForStake 最大净兑付份额，使 FBStakeForShares(qty, odds) <= maxStake。
func FBMaxNetQtyForStake(maxStake, odds float64) float64 {
	if !(maxStake > 0) || !(odds > 1) {
		return math.Inf(1)
	}
	lo, hi := 0.0, maxStake*odds*4+odds*10
	for i := 0; i < 80; i++ {
		mid := (lo + hi) / 2
		if broker.FBStakeForShares(mid, odds) <= maxStake+1e-12 {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// PolyMinNetQtyForBuyUSDC 最小净兑付份额，使 polyBuyNotionalUSDC(limitPx, qty) >= minUSDC。
func PolyMinNetQtyForBuyUSDC(minUSDC, limitPx float64) float64 {
	if !(minUSDC > 0) || !book.ValidPrice(limitPx) {
		return 0
	}
	start := minUSDC / limitPx
	for step := 0; step < 5000; step++ {
		qty := start + float64(step)*0.01
		if polyBuyNotionalUSDC(limitPx, qty)+1e-12 >= minUSDC {
			return qty
		}
	}
	return start
}

// PolyMaxNetQtyForBuyUSDC 最大净兑付份额，使 polyBuyNotionalUSDC(limitPx, qty) <= maxUSDC。
func PolyMaxNetQtyForBuyUSDC(maxUSDC, limitPx float64) float64 {
	if !(maxUSDC > 0) || !book.ValidPrice(limitPx) {
		return math.Inf(1)
	}
	lo, hi := 0.0, maxUSDC/limitPx*2+100
	for i := 0; i < 80; i++ {
		mid := (lo + hi) / 2
		if polyBuyNotionalUSDC(limitPx, mid) <= maxUSDC+1e-12 {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// ResolveNetQtyBand 在盘口深度和各腿金额规则下求可下单 qty 区间。
// max_order_qty>0 时再加一道份额上限；0 表示不限制份额，只按金额和深度。
func ResolveNetQtyBand(in OrderSizeCheckInput) (qtyLow, qtyHigh float64, ok bool, failReason string) {
	n := len(in.BestAsks)
	if n == 0 || len(in.AskSizes) != n {
		return 0, 0, false, "invalid_legs"
	}
	amt := in.AmountLimits
	qtyLow = 0
	qtyHigh = math.Inf(1)
	if in.MaxOrderQty > 0 {
		qtyHigh = in.MaxOrderQty
	}

	minQtyAtAsk := math.Inf(1)
	for i := 0; i < n; i++ {
		ask := in.BestAsks[i]
		if !(ask > 0) || math.IsNaN(ask) {
			return 0, 0, false, "best_ask_invalid"
		}
		if i < len(in.PriceOnly) && in.PriceOnly[i] {
			// depth not used
		} else {
			sz := in.AskSizes[i]
			if !(sz > 0) || math.IsNaN(sz) {
				return 0, 0, false, "ask_size_invalid"
			}
			if sz < minQtyAtAsk {
				minQtyAtAsk = sz
			}
		}
		buyYes := true
		if i < len(in.LegBuyYes) {
			buyYes = in.LegBuyYes[i]
		}
		plat := ""
		if i < len(in.Platforms) {
			plat = in.Platforms[i]
		}
		lo, hi := LegNetQtyBounds(plat, buyYes, ask, amt)
		if lo > qtyLow {
			qtyLow = lo
		}
		if hi < qtyHigh {
			qtyHigh = hi
		}
		if i < len(in.LegMinQty) && in.LegMinQty[i] > qtyLow {
			qtyLow = in.LegMinQty[i]
		}
	}
	if qtyLow > qtyHigh+1e-9 {
		return qtyLow, qtyHigh, false, "no_qty_satisfies_share_and_amount_limits"
	}
	if math.IsInf(minQtyAtAsk, 1) {
		return qtyLow, qtyHigh, true, ""
	}
	if minQtyAtAsk+1e-12 < qtyLow {
		return qtyLow, qtyHigh, false, "platform_depth_below_min_qty"
	}
	return qtyLow, qtyHigh, true, ""
}
