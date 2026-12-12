package yesno

import (
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
)

func TestCheckLegOrderGateFBNoConfigStake(t *testing.T) {
	px := 0.25 // odds 4，10 份需要本金 2.5，不能 floor 成 2
	fb := ExecSide{
		Platform: appcommon.PlatformFB,
		Side:     Side{YesPx: px},
	}
	amt := AmountLimits{FBMinStake: 2}
	r := fb.CheckLegOrderGate(true, 10, amt)
	if !r.OK {
		t.Fatalf("qty=10 with fb_min_stake=2 should pass, %+v", r)
	}
	rReject := fb.CheckLegOrderGate(true, 10, AmountLimits{FBMinStake: 10})
	if rReject.OK || rReject.FailReason != "fb_stake_below_min" {
		t.Fatalf("want fb_stake_below_min at odds=4 qty=10, got %+v", rReject)
	}
	if st, _ := r.Snapshot["stake"].(float64); st != 2.5 {
		t.Fatalf("stake=%v want 2.5", r.Snapshot["stake"])
	}
}

func TestCheckLegOrderGatePolyNotional(t *testing.T) {
	poly := ExecSide{
		Platform: appcommon.PlatformPolymarket,
		Side:     Side{YesPx: 0.05, YesSz: 100},
	}
	r := poly.CheckLegOrderGate(true, 10, AmountLimits{})
	if r.OK || r.FailReason != "poly_notional_below_min" {
		t.Fatalf("10@0.05=$0.50 want notional fail, got %+v", r)
	}
	r2 := poly.CheckLegOrderGate(true, 25, AmountLimits{})
	if !r2.OK {
		t.Fatalf("25@0.05=$1.25 want ok, %+v", r2)
	}
}

func TestApplyLegOrderGatesBlocksFireUnlessBothOK(t *testing.T) {
	chk := OrderSizeCheckResult{OK: true, Qty: 10}
	yes := ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{YesPx: 0.5, YesSz: 100}}
	no := ExecSide{Platform: appcommon.PlatformSxbet, Side: Side{NoPx: 0.4, NoSz: 100}}
	out := ApplyLegOrderGates(chk, yes, no, true, false, AmountLimits{})
	if !out.OK {
		t.Fatalf("10 shares both legs should pass, %+v", out)
	}
	chk2 := OrderSizeCheckResult{OK: true, Qty: 1}
	out2 := ApplyLegOrderGates(chk2, yes, no, true, false, AmountLimits{})
	if out2.OK || out2.FailReason != "poly_notional_below_min" {
		t.Fatalf("want poly notional fail, %+v", out2)
	}
}

func TestPolyBuyNotionalCentFloor(t *testing.T) {
	if got := polyBuyNotionalUSDC(0.33, 3); got != 0.99 {
		t.Fatalf("got %v want 0.99", got)
	}
	if got := polyBuyNotionalUSDC(0.40, 3); got != 1.20 {
		t.Fatalf("got %v want 1.20", got)
	}
}