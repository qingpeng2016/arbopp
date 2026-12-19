package yesno

import (
	"math"
	"strconv"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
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
	if restEnabled && ops.FBPolyPlanSlippage != nil {
		if slip, enabled := ops.FBPolyPlanSlippage(); enabled {
			detail["stage"] = "plan"
			plan := map[string]any{}
			detail["plan"] = plan
			if reason := FBPolyPlanCostCheck(order, slip, plan); reason != "" {
				return reason
			}
		}
	}
	var cooldown, initial, rest map[string]any
	var initialReason string
	if jumpEnabled {
		detail["stage"] = "initial_jump"
		if ops.FBPolyJumpCheck == nil {
			return "fb_poly_jump_unavailable"
		}
		initial = map[string]any{}
		detail["initial_jump"] = initial
		initialReason = ops.FBPolyJumpCheck(poly.Index, polyYes, initial)
		if initialReason != "" {
			if !restEnabled || !cooldownJumpReason(initialReason) {
				return initialReason
			}
			recheck := map[string]any{"status": "ineligible", "initial_reason": initialReason}
			detail["cooldown_recheck"] = recheck
			if cooldownInitialEligible(order, initial) && ops.FBPolyRESTCheck != nil &&
				ops.FBPolyCooldownRecheckAllowed != nil && ops.FBPolyCooldownRecheckAllowed(order, recheck) {
				cooldown = recheck
			} else {
				if ops.FBPolyCooldownProbe != nil && recheck["status"] != "rate_limited" {
					probe := map[string]any{}
					detail["cooldown_probe"] = probe
					ops.FBPolyCooldownProbe(order, probe)
				}
				return initialReason
			}
		}
	}
	if restEnabled {
		detail["stage"] = "rest"
		if ops.FBPolyRESTCheck == nil {
			return "fb_poly_rest_unavailable"
		}
		rest = map[string]any{}
		detail["rest"] = rest
		if reason := ops.FBPolyRESTCheck(order, rest); reason != "" {
			if cooldown != nil {
				cooldown["status"] = "rest_rejected"
			}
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
		reason := ops.FBPolyJumpCheck(poly.Index, polyYes, jump)
		if cooldown != nil {
			return cooldownFinalCheck(order, initialReason, reason, initial, rest, jump, cooldown)
		}
		return reason
	}
	return ""
}

func cooldownJumpReason(reason string) bool {
	return reason == "fb_poly_jump_short_window" || reason == "fb_poly_jump_long_window"
}

func sameCooldownPrice(price float64, value any) bool {
	ask, ok := value.(float64)
	return ok && book.ValidPrice(ask) && book.ValidPrice(price) && math.Abs(ask-price) <= 1e-9
}

func cooldownInitialEligible(order watchgroup.FBPolyOrderCheck, initial map[string]any) bool {
	exchangeAt, _ := initial["book_exchange_at_ms"].(int64)
	sampleAt, _ := initial["last_sample_at_ns"].(int64)
	token, _ := initial["token_id"].(string)
	return initial["cooldown_recheck_eligible"] == true && token != "" && exchangeAt > 0 && sampleAt > 0 &&
		sameCooldownPrice(order.PolyPrice, initial["last_ask"])
}

// 冷却期仅在 REST 确认最新 WS 卖一、且请求期间卖一没有再次变化时放行。
// 双腿实时赔率、封盘、深度和最差签名成本已经由完整 REST 检查。
func cooldownFinalCheck(order watchgroup.FBPolyOrderCheck, initialReason, finalReason string,
	initial, rest, final, detail map[string]any) string {
	detail["status"] = "final_rejected"
	if finalReason != "" && (!cooldownJumpReason(finalReason) || final["cooldown_recheck_eligible"] != true) {
		return finalReason
	}
	if initial["token_id"] != final["token_id"] || initial["last_sample_at_ns"] != final["last_sample_at_ns"] ||
		!sameCooldownPrice(order.PolyPrice, final["last_ask"]) {
		detail["status"] = "ws_changed"
		return initialReason
	}
	initialAt, _ := initial["book_exchange_at_ms"].(int64)
	finalAt, _ := final["book_exchange_at_ms"].(int64)
	restAtStr, _ := rest["poly_book_at_ms"].(string)
	restAt, err := strconv.ParseInt(restAtStr, 10, 64)
	if err != nil || restAt < initialAt || finalAt < initialAt {
		detail["status"] = "book_not_confirmed"
		return "fb_poly_rest_stale_book"
	}
	if !sameCooldownPrice(order.PolyPrice, rest["poly_best_ask"]) {
		detail["status"] = "rest_price_changed"
		return "fb_poly_jump_rest_difference"
	}
	detail["status"] = "passed"
	return ""
}
