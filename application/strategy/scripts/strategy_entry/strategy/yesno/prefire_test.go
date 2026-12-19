package yesno

import (
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

func TestFBPolyPrefireSwitches(t *testing.T) {
	p := FilledPick{Yes: ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: .4}},
		No: ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, NoPx: .35}}, YesBuyYes: true, Qty: 30}
	var jumpOn, restOn, jumpReject bool
	var jump, rest, sale int
	ops := &watchgroup.Ops{
		FBPolyJumpEnabled: func() bool { return jumpOn },
		FBPolyRESTEnabled: func() bool { return restOn },
		FBPolyJumpCheck: func(index int, yes bool, detail map[string]any) string {
			jump++
			if index != 2 || yes {
				t.Fatal("wrong token direction")
			}
			if jumpReject {
				return "jump"
			}
			return ""
		},
		FBPolyRESTCheck: func(o watchgroup.FBPolyOrderCheck, detail map[string]any) string {
			rest++
			if o.Qty != 30 || o.FBIndex != 1 || o.PolyIndex != 2 {
				t.Fatal(o)
			}
			return ""
		},
		FBSaleOpen: func(int, map[string]any) (bool, error) { sale++; return true, nil },
	}
	if got := FBPolyPrefireSkipReason(ops, p, .95); got != "" || jump != 0 || rest != 0 || sale != 1 {
		t.Fatal(got, jump, rest, sale)
	}
	jumpOn, restOn, jumpReject = true, true, true
	if got := FBPolyPrefireSkipReason(ops, p, .95); got != "jump" || jump != 1 || rest != 0 || sale != 1 {
		t.Fatal(got, jump, rest, sale)
	}
	jumpReject = false
	if got := FBPolyPrefireSkipReason(ops, p, .95); got != "" || jump != 3 || rest != 1 || sale != 1 {
		t.Fatal(got, jump, rest, sale)
	}
	jumpOn = false
	if got := FBPolyPrefireSkipReason(ops, p, .95); got != "" || jump != 3 || rest != 2 || sale != 1 {
		t.Fatal(got, jump, rest, sale)
	}
}
