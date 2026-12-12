package yesno

import (
	"math"
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
)

func TestFBMinNetQtyForStakeShimizuHome(t *testing.T) {
	odds := 8.45
	minStake := 10.0
	minQty := FBMinNetQtyForStake(minStake, odds)
	if broker.FBStakeForShares(minQty, odds)+1e-12 < minStake {
		t.Fatalf("stake still below min: qty=%v stake=%v", minQty, broker.FBStakeForShares(minQty, odds))
	}
	if minQty <= 10 {
		t.Fatalf("qty=%v want >10 net payout when min stake=10 odds=8.45", minQty)
	}
	// qty=10 must fail stake check
	if broker.FBStakeForShares(10, odds) >= minStake {
		t.Fatal("qty=10 should not meet min stake 10")
	}
}

func TestResolveNetQtyBandRejectsShimizuTripleAtQty10(t *testing.T) {
	// Draw ~4.09, Home ~8.45, Poly 0.56 — same arb as production failure.
	drawPx := 1.0 / 4.09
	homePx := 1.0 / 8.45
	polyPx := 0.56
	in := OrderSizeCheckInput{
		Platforms: []string{appcommon.PlatformFB, appcommon.PlatformFB, appcommon.PlatformPolymarket},
		BestAsks:  []float64{drawPx, homePx, polyPx},
		AskSizes:  []float64{500, 500, 200},
		PriceOnly: []bool{true, true, false},
		MinOrderQty: 10, MaxOrderQty: 10,
		AmountLimits: AmountLimits{FBMinStake: 10, PolyMinBuyUSDC: 1},
	}
	lo, hi, ok, reason := ResolveNetQtyBand(in)
	if ok {
		t.Fatalf("expected fail, band=[%v,%v]", lo, hi)
	}
	if reason != "no_qty_satisfies_share_and_amount_limits" && reason != "platform_depth_below_min_qty" {
		t.Fatalf("reason=%q lo=%v hi=%v", reason, lo, hi)
	}
	chk := CheckOrderSize(in)
	if chk.OK {
		t.Fatalf("CheckOrderSize should reject, %+v", chk)
	}
}

func TestResolveNetQtyBandPassesWhenQtyMeetsFBMin(t *testing.T) {
	px := 0.25 // odds 4
	minQty := FBMinNetQtyForStake(10, 4)
	in := OrderSizeCheckInput{
		Platforms: []string{appcommon.PlatformFB, appcommon.PlatformPolymarket},
		BestAsks:  []float64{px, 0.5},
		AskSizes:  []float64{500, 500},
		PriceOnly: []bool{true, false},
		MinOrderQty: 5, MaxOrderQty: 200,
		AmountLimits: AmountLimits{FBMinStake: 10},
	}
	_, hi, ok, _ := ResolveNetQtyBand(in)
	if !ok || hi+1e-12 < minQty {
		t.Fatalf("band ok=%v hi=%v need>=%v", ok, hi, minQty)
	}
	chk := CheckOrderSize(in)
	if !chk.OK || chk.Qty+1e-12 < minQty {
		t.Fatalf("chk=%+v want qty>=%v", chk, minQty)
	}
}

func TestPolyMinNetQtyForBuyUSDC(t *testing.T) {
	q := PolyMinNetQtyForBuyUSDC(1, 0.05)
	if q+1e-12 < 20 {
		t.Fatalf("q=%v want >=20 for $1@0.05", q)
	}
	if polyBuyNotionalUSDC(0.05, q) < 1 {
		t.Fatal("notional below $1")
	}
}

func TestFBMaxNetQtyForStake(t *testing.T) {
	maxQty := FBMaxNetQtyForStake(10, 2)
	if broker.FBStakeForShares(maxQty+1, 2) <= 10 {
		t.Fatal("expected stake to exceed max above maxQty")
	}
	if math.IsInf(FBMaxNetQtyForStake(0, 2), 1) == false {
		t.Fatal("zero max stake should be unlimited")
	}
}