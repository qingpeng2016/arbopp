package yesno

import "testing"

func TestCheckOrderSizeUsePlatformMinQty(t *testing.T) {
	r := CheckOrderSize(OrderSizeCheckInput{
		BestAsks: []float64{0.4, 0.5}, AskSizes: []float64{12.5, 12.5},
		MaxOrderQty: 50,
	})
	if !r.OK || r.Qty != 12.5 {
		t.Fatalf("want qty=12.5 ok=true, got ok=%v qty=%v", r.OK, r.Qty)
	}
}

func TestCheckOrderSizeCapAtMaxQty(t *testing.T) {
	r := CheckOrderSize(OrderSizeCheckInput{
		BestAsks: []float64{0.4, 0.5}, AskSizes: []float64{100, 100},
		MaxOrderQty: 10,
	})
	if !r.OK || r.Qty != 10 {
		t.Fatalf("want qty=10 ok=true, got ok=%v qty=%v", r.OK, r.Qty)
	}
}

func TestCheckOrderSizeRejectDepthBelowPlatformMin(t *testing.T) {
	r := CheckOrderSize(OrderSizeCheckInput{
		Platforms:   []string{"POLYMARKET", "FB"},
		BestAsks:    []float64{0.5, 0.2},
		AskSizes:    []float64{3, 500},
		MaxOrderQty: 200,
		AmountLimits: AmountLimits{FBMinStake: 10},
	})
	if r.OK {
		t.Fatalf("depth below FB-derived min should fail, got %+v", r)
	}
}