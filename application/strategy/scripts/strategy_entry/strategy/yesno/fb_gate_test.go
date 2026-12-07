package yesno

import (
	"errors"
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

func TestFBMinPayoutQtyFromMinStake(t *testing.T) {
	fb := ExecSide{
		Platform: appcommon.PlatformFB,
		Side:     Side{YesPx: 0.27548209, YesSz: 100},
	}
	got := fb.FBMinPayoutQty(true, 10)
	want := 10 / 0.27548209
	if got < want-0.02 || got > want+0.02 {
		t.Fatalf("FBMinPayoutQty=%v want ~%v", got, want)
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
	})
	if r.OK {
		t.Fatalf("expected below_platform_min_payout_qty, got qty=%v ok", r.Qty)
	}
	if r.FailReason != "below_platform_min_payout_qty" {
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
	})
	if !r.OK {
		t.Fatalf("expected ok, %+v", r)
	}
	if r.Qty+1e-6 < minPayout {
		t.Fatalf("qty=%v < minPayout=%v", r.Qty, minPayout)
	}
}

func TestFireFBMockFirstSkipsPolyWhenFBFails(t *testing.T) {
	var polyCalls int
	snd := senderFunc(func(side Side, buyYes bool, px, qty float64) (watchgroup.SendResult, error) {
		if side.Index == 1 {
			return watchgroup.SendResult{}, errors.New("fb bet rejected: stake=2 < min_stake=10")
		}
		polyCalls++
		return watchgroup.SendResult{Fill: qty}, nil
	})
	yes := ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: 0.27}}
	no := ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, NoPx: 0.78}}
	_, _, errA, errB := FireFBMockFirst(snd, yes, no, true, false, 7.26)
	if errA == nil {
		t.Fatal("expected FB error")
	}
	if errB != nil {
		t.Fatalf("poly err should be nil, got %v", errB)
	}
	if polyCalls != 0 {
		t.Fatalf("poly send calls=%d want 0", polyCalls)
	}
}

func TestFireFBMockFirstPolyAfterFBSuccess(t *testing.T) {
	var order []int
	snd := senderFunc(func(side Side, buyYes bool, px, qty float64) (watchgroup.SendResult, error) {
		order = append(order, side.Index)
		return watchgroup.SendResult{Fill: qty}, nil
	})
	yes := ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: 0.27}}
	no := ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, NoPx: 0.78}}
	ra, rb, errA, errB := FireFBMockFirst(snd, yes, no, true, false, 40)
	if errA != nil || errB != nil {
		t.Fatalf("errs %v %v", errA, errB)
	}
	if ra.Fill != 40 || rb.Fill != 40 {
		t.Fatalf("fills %v %v", ra.Fill, rb.Fill)
	}
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Fatalf("order %v want FB then Poly", order)
	}
}

type senderFunc func(side Side, buyYes bool, px, qty float64) (watchgroup.SendResult, error)

func (f senderFunc) Send(side Side, buyYes bool, px, qty float64) (watchgroup.SendResult, error) {
	return f(side, buyYes, px, qty)
}

func (f senderFunc) Flatten(Side, bool, float64, float64) {}