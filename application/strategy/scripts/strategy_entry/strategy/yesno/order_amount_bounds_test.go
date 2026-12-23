package yesno

import (
	"math"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
)

func TestFBPolyEntryShareMismatch(t *testing.T) {
	for _, tt := range []struct {
		name                string
		polyDepth, mismatch float64
		fbPriceOnly, wantOK bool
	}{
		{"recorded shortage", 5, .03, true, true},
		{"exact threshold", 5.12 * .97, .03, true, true},
		{"over threshold", 4.96, .03, true, false},
		{"disabled", 5, 0, true, false},
		{"FB also short", 5, .03, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := OrderSizeCheckInput{
				Platforms: []string{"FB", "POLYMARKET"}, BestAsks: []float64{.390625, .53},
				AskSizes: []float64{5, tt.polyDepth}, PriceOnly: []bool{tt.fbPriceOnly, false},
				AmountLimits:                   AmountLimits{FBMinStake: 2, MaxOrderAmount: 10},
				FBPolyEntryMaxShareMismatchPct: tt.mismatch,
			}
			got := CheckOrderSize(in)
			if got.OK != tt.wantOK {
				t.Fatalf("got %+v, want OK=%v", got, tt.wantOK)
			}
			if got.OK && (math.Abs(got.Qty-5.12) > 1e-9 || got.PolyQty != tt.polyDepth) {
				t.Fatalf("got FB=%g POLY=%g, want FB=5.12 POLY=%g", got.Qty, got.PolyQty, tt.polyDepth)
			}
			if tt.name == "over threshold" {
				audit := map[string]any{}
				SetOrderBlockAudit(audit, "size_check_failed", got.FailReason)
				snap := decodeSizeCheckFields(ExtDataJSON(got.Snapshot, audit))
				pct, _ := snap["depth_shortfall_pct"].(float64)
				if snap["skip_order_detail"] != "platform_depth_below_min_qty" || pct <= tt.mismatch ||
					snap["max_share_mismatch_pct"] != tt.mismatch || snap["skip_order_reason_desc"] == "" {
					t.Fatalf("missing depth shortage evidence: %v", snap)
				}
			}
		})
	}
}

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

func TestNoSideDoesNotApplyYesSideMinimums(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms:    []string{"FB", "POLYMARKET"},
		BestAsks:     []float64{0.2, 0.8},
		AskSizes:     []float64{500, 500},
		PriceOnly:    []bool{true, false},
		LegBuyYes:    []bool{false, false},
		MaxOrderQty:  50,
		AmountLimits: AmountLimits{FBMinStake: 10, MaxOrderAmount: 10},
	}
	chk := CheckOrderSize(in)
	if !chk.OK {
		t.Fatalf("NO-side sizing must not inherit YES-side FB minimum, got %+v", chk)
	}
	if chk.Qty > 12.6 {
		t.Fatalf("POLY max amount cap not applied, qty=%v", chk.Qty)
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

// Replay the two different 15:10:14 books for the same match.
func TestTripleAmountAndDepthLimits151014(t *testing.T) {
	for _, tc := range []struct {
		name, third     string
		ask, depth, low float64
		wantFail        string
	}{
		{"16897", "FB", 1 / 14.2, 10, 28.4, "no_qty_satisfies_share_and_amount_limits"},
		{"16898", "POLYMARKET", .08, 10, 12.6, "platform_depth_below_min_qty"},
		{"16899", "POLYMARKET", .08, 110, 12.6, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckOrderSize(OrderSizeCheckInput{
				Platforms: []string{"FB", "POLYMARKET", tc.third}, BestAsks: []float64{1 / 6.3, .68, tc.ask},
				AskSizes: []float64{0, tc.depth, 34}, PriceOnly: []bool{true, false, tc.third == "FB"},
				LegBuyYes: []bool{true, true, true}, AmountLimits: AmountLimits{FBMinStake: 2, MaxOrderAmount: 10},
			})
			lo := got.Snapshot["qty_low"].(float64)
			hi := got.Snapshot["qty_high"].(float64)
			if got.FailReason != tc.wantFail || got.OK != (tc.wantFail == "") || math.Abs(lo-tc.low) > 1e-8 || math.Abs(hi-14.72058823527941) > 1e-8 || (got.OK && got.Qty != hi) {
				t.Fatalf("size=%+v", got)
			}
			if tc.name == "16897" {
				fields := map[string]string{}
				for _, field := range AppendOrderBlockAlert(nil, ExtDataJSON(got.Snapshot), "size_check_failed") {
					fields[field.Key] = field.Value
				}
				if fields["size_fb_min_stake_usd"] != "2" || fields["size_max_order_amount_usd"] != "10" {
					t.Fatalf("missing amount limits in alert: %v", fields)
				}
			}
		})
	}
}

func TestEgyptTripleUsesSlippedAmountAndFlexibleMinimum(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms: []string{"POLYMARKET", "FB", "POLYMARKET"},
		BestAsks:  []float64{.23, 1 / 6.45, .53}, AskSizes: []float64{20, 0, 496.47},
		PriceOnly: []bool{false, true, false}, LegBuyYes: []bool{true, true, true},
		AmountLimits: AmountLimits{FBMinStake: 2, MaxOrderAmount: 10, PolySlippage: .03},
	}
	for _, tc := range []struct {
		odds, qty float64
		rule      string
	}{
		{6.45, 17.85, "cap_at_poly_limit"}, {9, 18, "cap_poly_budget_at_min_qty"}, {10, 0, ""},
	} {
		in.BestAsks[1] = 1 / tc.odds
		got := CheckOrderSize(in)
		if got.OK != (tc.qty > 0) || got.Qty != tc.qty || (got.OK && got.Snapshot["qty_rule"] != tc.rule) {
			t.Fatalf("odds=%v got=%+v", tc.odds, got)
		}
	}
}

func TestFlexibleUnequalQtyAllowsProfitableMinimumStake(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms: []string{"FB", "POLYMARKET"}, BestAsks: []float64{1 / 4.34, .35},
		AskSizes: []float64{0, 8}, PriceOnly: []bool{true, false}, LegBuyYes: []bool{true, false},
		AmountLimits: AmountLimits{FBMinStake: 2, MaxOrderAmount: 10}, LegCosts: []float64{.24, .35},
		PayoutMultiplier: 1, AllowUnequalQty: true,
	}
	got := CheckOrderSize(in)
	if !got.OK || got.TargetQty < 7.99 || len(got.LegQty) != 2 || got.LegQty[0] <= got.LegQty[1] {
		t.Fatalf("expected unequal profitable plan, got %+v", got)
	}
	if got.Snapshot["flexible_share_mismatch"] != true {
		t.Fatalf("missing flexible audit %+v", got.Snapshot)
	}
}

func TestFlexibleUnequalQtyRejectsNegativeWorstCase(t *testing.T) {
	in := OrderSizeCheckInput{
		Platforms: []string{"POLYMARKET", "FB", "POLYMARKET"}, BestAsks: []float64{.24, 1 / 7.7, .46},
		AskSizes: []float64{7, 0, 10}, PriceOnly: []bool{false, true, false}, LegBuyYes: []bool{true, true, true},
		AmountLimits: AmountLimits{FBMinStake: 2, MaxOrderAmount: 10}, LegCosts: []float64{.24912, .13552032, .47242},
		PayoutMultiplier: 1, AllowUnequalQty: true,
	}
	got := CheckOrderSize(in)
	if got.OK || got.FailReason != "platform_depth_below_min_qty" {
		t.Fatalf("negative worst case must remain blocked, got %+v", got)
	}
}
