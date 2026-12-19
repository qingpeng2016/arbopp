package yesno

import (
	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

// FBPolyPrefireSkipReason 只对 FB/Poly 二元组合增加两项独立可控校验。
// 任一校验失败都在占用下单次数前退出，防止另一腿单独发出。
func FBPolyPrefireSkipReason(ops *watchgroup.Ops, pick FilledPick, maxCost float64) string {
	return FBPolyPrefireCheck(ops, pick, maxCost, map[string]any{})
}

// FBPolyPrefireCheck 记录实际执行的检查步骤和参数，首个失败立即退出。
func FBPolyPrefireCheck(ops *watchgroup.Ops, pick FilledPick, maxCost float64, detail map[string]any) string {
	fb, poly := pick.Yes, pick.No
	fbYes, polyYes := pick.YesBuyYes, pick.NoBuyYes
	if fb.Platform == appcommon.PlatformPolymarket {
		fb, poly = poly, fb
		fbYes, polyYes = polyYes, fbYes
	}
	if ops == nil || fb.Platform != appcommon.PlatformFB || poly.Platform != appcommon.PlatformPolymarket || !fbYes {
		return FBSaleCheck(ops, detail, pick.Yes, pick.No)
	}
	jumpEnabled := ops.FBPolyJumpEnabled != nil && ops.FBPolyJumpEnabled()
	restEnabled := ops.FBPolyRESTEnabled != nil && ops.FBPolyRESTEnabled()
	detail["jump_enabled"] = jumpEnabled
	detail["rest_enabled"] = restEnabled
	order := watchgroup.FBPolyOrderCheck{
		FBIndex: fb.Index, PolyIndex: poly.Index, PolyBuyYes: polyYes,
		FBPrice: SidePx(fb.Side, fbYes), PolyPrice: SidePx(poly.Side, polyYes), Qty: pick.Qty,
		FBFee: fb.Fee, PolyFee: poly.Fee, MaxCost: maxCost,
	}
	if jumpEnabled {
		detail["stage"] = "initial_jump"
		if ops.FBPolyJumpCheck == nil {
			return "fb_poly_jump_unavailable"
		}
		jump := map[string]any{}
		detail["initial_jump"] = jump
		if reason := ops.FBPolyJumpCheck(poly.Index, polyYes, jump); reason != "" {
			if restEnabled && ops.FBPolyCooldownProbe != nil &&
				(reason == "fb_poly_jump_short_window" || reason == "fb_poly_jump_long_window") {
				probe := map[string]any{}
				detail["cooldown_probe"] = probe
				ops.FBPolyCooldownProbe(order, probe)
			}
			return reason
		}
	}
	if restEnabled {
		if ops.FBPolyPlanSlippage != nil {
			if slip, enabled := ops.FBPolyPlanSlippage(); enabled {
				detail["stage"] = "plan"
				plan := map[string]any{}
				detail["plan"] = plan
				if reason := FBPolyPlanCostCheck(order, slip, plan); reason != "" {
					return reason
				}
			}
		}
		detail["stage"] = "rest"
		if ops.FBPolyRESTCheck == nil {
			return "fb_poly_rest_unavailable"
		}
		rest := map[string]any{}
		detail["rest"] = rest
		if reason := ops.FBPolyRESTCheck(order, rest); reason != "" {
			return reason
		}
	} else if reason := FBSaleCheck(ops, detail, pick.Yes, pick.No); reason != "" {
		return reason
	}
	// REST 可能耗时数百毫秒；发单前再检查此期间是否发生 WS 突变。
	if jumpEnabled {
		detail["stage"] = "final_jump"
		jump := map[string]any{}
		detail["final_jump"] = jump
		return ops.FBPolyJumpCheck(poly.Index, polyYes, jump)
	}
	return ""
}
