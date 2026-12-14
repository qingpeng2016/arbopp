package yesno

import (
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
)

func TestThreeUSDMatchesSixPolyShares(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:    []string{"FB", "POLYMARKET"},
		BestAsks:     []float64{0.5, 0.5},
		AskSizes:     []float64{100, 100},
		PriceOnly:    []bool{true, false},
		LegBuyYes:    []bool{true, false},
		AmountLimits: AmountLimits{FBMinStake: 3, MaxOrderAmount: 3},
	}
	chk := CheckOrderSize(in)
	if !chk.OK {
		t.Fatalf("3 USD at odds 2 should size, %+v", chk)
	}
	if chk.Qty < 5.99 || chk.Qty > 6.01 {
		t.Fatalf("qty=%v want 6 poly shares", chk.Qty)
	}
	stake := broker.FBStakeForShares(chk.Qty, 2)
	if stake < 19.79 || stake > 19.81 {
		t.Fatalf("fb stake=%v want 19.8 CNY", stake)
	}
}

func TestResolveNetQtyBandRejectsTightMax(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:    []string{"POLYMARKET", "POLYMARKET", "FB"},
		BestAsks:     []float64{0.46, 0.19, 0.11363636363636363},
		AskSizes:     []float64{37, 73, 999},
		PriceOnly:    []bool{false, false, true},
		MaxOrderQty:  10,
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

func TestMaxOrderAmount14SkipsWhenFBMinForcesPolyOver(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:    []string{"FB", "POLYMARKET"},
		BestAsks:     []float64{0.2, 0.8},
		AskSizes:     []float64{500, 500},
		PriceOnly:    []bool{true, false},
		LegBuyYes:    []bool{true, false},
		MaxOrderQty:  50,
		AmountLimits: AmountLimits{FBMinStake: 10, MaxOrderAmount: 14},
	}
	chk := CheckOrderSize(in)
	if chk.OK {
		t.Fatalf("FB min stake 10 at 0.2 needs 50 shares, Poly 0.8 costs $40, cap 14 should skip, got %+v", chk)
	}
}

func TestMaxOrderAmount14CapsBothLegs(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:    []string{"FB", "POLYMARKET"},
		BestAsks:     []float64{0.5, 0.4},
		AskSizes:     []float64{500, 500},
		PriceOnly:    []bool{true, false},
		LegBuyYes:    []bool{true, false},
		MaxOrderQty:  50,
		AmountLimits: AmountLimits{FBMinStake: 1, MaxOrderAmount: 14},
	}
	chk := CheckOrderSize(in)
	if !chk.OK {
		t.Fatalf("expected cap, %+v", chk)
	}
	if polyBuyNotionalUSDC(0.4, chk.Qty) > 14+1e-9 {
		t.Fatalf("poly notional %.4f qty %.4f", polyBuyNotionalUSDC(0.4, chk.Qty), chk.Qty)
	}
	if broker.FBStakeForShares(chk.Qty, 2) > 14*broker.FBCNYPerUSD+1e-6 {
		t.Fatalf("fb stake %.4f qty %.4f", broker.FBStakeForShares(chk.Qty, 2), chk.Qty)
	}
}

func TestMaxOrderAmountCapsWhenShareLimitUnset(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:    []string{"FB", "POLYMARKET"},
		BestAsks:     []float64{0.5, 0.4},
		AskSizes:     []float64{500, 500},
		PriceOnly:    []bool{true, false},
		LegBuyYes:    []bool{true, false},
		AmountLimits: AmountLimits{FBMinStake: 1, MaxOrderAmount: 14},
	}
	chk := CheckOrderSize(in)
	if !chk.OK {
		t.Fatalf("expected amount cap, %+v", chk)
	}
	if polyBuyNotionalUSDC(0.4, chk.Qty) > 14+1e-9 {
		t.Fatalf("poly notional %.4f qty %.4f", polyBuyNotionalUSDC(0.4, chk.Qty), chk.Qty)
	}
	if chk.Qty > 40 {
		t.Fatalf("qty %.4f should follow the $14 poly cap", chk.Qty)
	}
}

func TestMaxOrderAmountSkipsWhenPolyWouldExceed(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:    []string{"FB", "POLYMARKET"},
		BestAsks:     []float64{0.2, 0.8},
		AskSizes:     []float64{500, 500},
		PriceOnly:    []bool{true, false},
		LegBuyYes:    []bool{true, false},
		MaxOrderQty:  80,
		AmountLimits: AmountLimits{FBMinStake: 10, MaxOrderAmount: 30},
	}
	chk := CheckOrderSize(in)
	if chk.OK {
		t.Fatalf("FB 0.2 needs 50 shares for stake 10, Poly 0.8 at $30 only allows ~37.5, got %+v", chk)
	}
}

func TestCheckOrderSizePassesHighMaxWithFBMin(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:    []string{"FB", "POLYMARKET"},
		BestAsks:     []float64{0.2, 0.5},
		AskSizes:     []float64{500, 500},
		MaxOrderQty:  400,
		AmountLimits: AmountLimits{FBMinStake: 10},
	}
	chk := CheckOrderSize(in)
	if !chk.OK {
		t.Fatalf("CheckOrderSize should pass, %+v", chk)
	}
}
