package yesno

import "testing"

func TestResolveNetQtyBandRejectsTightMax(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:   []string{"POLYMARKET", "POLYMARKET", "FB"},
		BestAsks:    []float64{0.46, 0.19, 0.11363636363636363},
		AskSizes:    []float64{37, 73, 999},
		PriceOnly:   []bool{false, false, true},
		MaxOrderQty: 10,
		AmountLimits: AmountLimits{FBMinStake: 10},
	}
	qtyLow, qtyHigh, ok, reason := ResolveNetQtyBand(in)
	if ok {
		t.Fatalf("expected band fail, low=%v high=%v", qtyLow, qtyHigh)
	}
	if reason != "no_qty_satisfies_share_and_amount_limits" {
		t.Fatalf("reason=%q", reason)
	}
	_ = qtyLow
	_ = qtyHigh
}

func TestCheckOrderSizePassesHighMaxWithFBMin(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms: []string{"FB", "POLYMARKET"},
		BestAsks:  []float64{0.2, 0.5},
		AskSizes:  []float64{500, 500},
		MaxOrderQty: 200,
		AmountLimits: AmountLimits{FBMinStake: 10},
	}
	chk := CheckOrderSize(in)
	if !chk.OK {
		t.Fatalf("CheckOrderSize should pass, %+v", chk)
	}
}