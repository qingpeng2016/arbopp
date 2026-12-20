package yesno

import (
	"math"
	"testing"
)

func TestExtDataJSONKeepsAuditWithUnlimitedQuantity(t *testing.T) {
	audit := map[string]any{}
	SetOrderBlockAudit(audit, "size_check_failed", "platform_depth_below_min_qty")
	got := decodeSizeCheckFields(ExtDataJSON(map[string]any{"qty_high": math.Inf(1), "qty_low": 5.12}, audit))
	if got["skip_order_reason"] != "size_check_failed" || got["skip_order_detail"] != "platform_depth_below_min_qty" ||
		got["qty_low"] != 5.12 || got["qty_high"] != nil {
		t.Fatalf("unexpected ext_data: %v", got)
	}
}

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
		Platforms:    []string{"POLYMARKET", "FB"},
		BestAsks:     []float64{0.5, 0.2},
		AskSizes:     []float64{3, 500},
		MaxOrderQty:  200,
		AmountLimits: AmountLimits{FBMinStake: 10},
	})
	if r.OK {
		t.Fatalf("depth below FB-derived min should fail, got %+v", r)
	}
}
