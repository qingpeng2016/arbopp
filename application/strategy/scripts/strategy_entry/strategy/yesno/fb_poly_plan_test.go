package yesno

import (
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

func TestFBPolyPlanProductionAmountAndCost(t *testing.T) {
	// 德丙机会：卖一 0.57、实际含滑点 0.60，原签名金额 10.53 USD。
	qty := 17.561403508754385
	chk := OrderSizeCheckResult{OK: true, Qty: qty, MinQty: 5.74, Snapshot: map[string]any{}}
	if _, _, amount := FBPolySignedBuy(.57, qty, .03); amount != 10.53 {
		t.Fatalf("unexpected original amount: %v", amount)
	}
	chk = capFBPolyPlanQty(chk, .57, .03, 10)
	if !chk.OK || chk.Qty >= qty || chk.Qty < chk.MinQty {
		t.Fatalf("unexpected capped plan: %+v", chk)
	}
	if _, _, amount := FBPolySignedBuy(.57, chk.Qty, .03); amount > 10 {
		t.Fatalf("amount over cap: %v", amount)
	}
	o := watchgroup.FBPolyOrderCheck{FBPrice: 1 / 2.87, PolyPrice: .57, Qty: chk.Qty, FBFee: .05, PolyFee: .05, MaxCost: .95}
	detail := map[string]any{}
	if got := FBPolyPlanCostCheck(o, .03, detail); got != "fb_poly_rest_cost_limit" {
		t.Fatalf("expected cost limit, got %q: %+v", got, detail)
	}
	o.PolyPrice = .35
	if got := FBPolyPlanCostCheck(o, .03, map[string]any{}); got != "" {
		t.Fatalf("valid plan rejected: %s", got)
	}
}

func TestFBPolyPlanCapCannotBreakMinimum(t *testing.T) {
	chk := OrderSizeCheckResult{OK: true, Qty: 17.56, MinQty: 17, Snapshot: map[string]any{}}
	chk = capFBPolyPlanQty(chk, .57, .03, 10)
	if chk.OK || chk.FailReason != "fb_poly_plan_amount_below_min_qty" {
		t.Fatalf("invalid capped quantity accepted: %+v", chk)
	}
}
