package yesno

import (
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
)

func TestFBMinPayoutQtyFromBookOnly(t *testing.T) {
	fb := ExecSide{
		Platform: appcommon.PlatformFB,
		Side:     Side{YesPx: 0.27548209, YesSz: 100},
	}
	if got := fb.FBMinPayoutQty(true); got != 0 {
		t.Fatalf("no book smin → FBMinPayoutQty=%v want 0", got)
	}
}

func TestCheckOrderSizeRejectsUserStake2Scenario(t *testing.T) {
	minPayout := 10 / 0.27548209
	r := CheckOrderSize(OrderSizeCheckInput{
		Platforms: []string{"FB", "POLYMARKET"},
		BestAsks:  []float64{0.27548209, 0.78},
		AskSizes:  []float64{100, 7.26},
		PriceOnly: []bool{true, false},
		MinOrderQty: 1, MaxOrderQty: 20,
		LegMinQty: []float64{minPayout, 0},
		AmountLimits: AmountLimits{FBMinStake: 10},
	})
	if r.OK {
		t.Fatalf("expected below_platform_min_payout_qty, got qty=%v ok", r.Qty)
	}
	if r.FailReason != "below_platform_min_payout_qty" && r.FailReason != "no_qty_satisfies_share_and_amount_limits" {
		t.Fatalf("reason=%q", r.FailReason)
	}
}

func TestCheckOrderSizePassesWhenMaxOrderQtyAllowsFBMin(t *testing.T) {
	minPayout := 10 / 0.27548209
	r := CheckOrderSize(OrderSizeCheckInput{
		Platforms: []string{"FB", "POLYMARKET"},
		BestAsks:  []float64{0.27548209, 0.78},
		AskSizes:  []float64{200, 200},
		PriceOnly: []bool{true, false},
		MinOrderQty: 40, MaxOrderQty: 200,
		LegMinQty: []float64{minPayout, 0},
		AmountLimits: AmountLimits{FBMinStake: 10},
	})
	if !r.OK {
		t.Fatalf("expected ok, %+v", r)
	}
	if r.Qty+1e-6 < minPayout {
		t.Fatalf("qty=%v < minPayout=%v", r.Qty, minPayout)
	}
}
