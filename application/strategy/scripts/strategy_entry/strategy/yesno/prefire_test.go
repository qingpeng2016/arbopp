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

func TestFBPolyCooldownProbeNeverAllowsFire(t *testing.T) {
	p := FilledPick{Yes: ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: .4}},
		No: ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, NoPx: .35}}, YesBuyYes: true, Qty: 10}
	restOn := true
	probes := 0
	ops := &watchgroup.Ops{
		FBPolyJumpEnabled: func() bool { return true },
		FBPolyRESTEnabled: func() bool { return restOn },
		FBPolyJumpCheck:   func(int, bool, map[string]any) string { return "fb_poly_jump_short_window" },
		FBPolyCooldownProbe: func(o watchgroup.FBPolyOrderCheck, detail map[string]any) {
			probes++
			detail["status"] = "scheduled"
		},
		FBPolyRESTCheck: func(watchgroup.FBPolyOrderCheck, map[string]any) string {
			t.Fatal("full REST should run only after cooling")
			return ""
		},
	}
	detail := map[string]any{}
	if got := FBPolyPrefireCheck(ops, p, .95, detail); got != "fb_poly_jump_short_window" || probes != 1 {
		t.Fatal(got, probes, detail)
	}
	restOn = false
	if got := FBPolyPrefireCheck(ops, p, .95, map[string]any{}); got != "fb_poly_jump_short_window" || probes != 1 {
		t.Fatal(got, probes)
	}
}

func TestFBPolyPlanCostRejectsBeforeREST(t *testing.T) {
	p := FilledPick{Yes: ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: 1 / 2.87, Fee: .05}},
		No: ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, NoPx: .57, Fee: .05}}, YesBuyYes: true, Qty: 16.68}
	ops := &watchgroup.Ops{
		FBPolyJumpEnabled: func() bool { return true },
		FBPolyJumpCheck: func(int, bool, map[string]any) string {
			t.Fatal("cost should be checked before the cooldown")
			return ""
		},
		FBPolyRESTEnabled:  func() bool { return true },
		FBPolyPlanSlippage: func() (float64, bool) { return .03, true },
		FBPolyRESTCheck: func(watchgroup.FBPolyOrderCheck, map[string]any) string {
			t.Fatal("cost already exceeds the cap; REST request is unnecessary")
			return ""
		},
	}
	detail := map[string]any{}
	if got := FBPolyPrefireCheck(ops, p, .95, detail); got != "fb_poly_rest_cost_limit" || detail["stage"] != "plan" {
		t.Fatal(got, detail)
	}
}

func TestFBPolyCooldownRecheck(t *testing.T) {
	const jump = "fb_poly_jump_short_window"
	p := FilledPick{Yes: ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: .4}},
		No: ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, NoPx: .35}}, YesBuyYes: true, Qty: 30}
	for _, tc := range []struct {
		name        string
		disabled    bool
		initialEdit func(map[string]any)
		restEdit    func(map[string]any)
		finalEdit   func(map[string]any)
		restReason  string
		finalReason string
		want        string
		wantREST    int
	}{
		{name: "confirmed", finalReason: jump, wantREST: 1},
		{name: "expired_during_request", wantREST: 1},
		{name: "disabled", disabled: true, want: jump},
		{name: "upward", initialEdit: func(d map[string]any) { d["cooldown_recheck_eligible"] = false }, want: jump},
		{name: "missing_ws_time", initialEdit: func(d map[string]any) { delete(d, "book_exchange_at_ms") }, want: jump},
		{name: "fb_closed", restReason: "fb_sale_closed", want: "fb_sale_closed", wantREST: 1},
		{name: "depth_failed", restReason: "fb_poly_rest_poly_depth", want: "fb_poly_rest_poly_depth", wantREST: 1},
		{name: "cost_failed", restReason: "fb_poly_rest_cost_limit", want: "fb_poly_rest_cost_limit", wantREST: 1},
		{name: "rest_price_changed", restEdit: func(d map[string]any) { d["poly_best_ask"] = .36 }, want: "fb_poly_jump_rest_difference", wantREST: 1},
		{name: "rest_precedes_ws", restEdit: func(d map[string]any) { d["poly_book_at_ms"] = "999" }, want: "fb_poly_rest_stale_book", wantREST: 1},
		{name: "new_ws_sample", finalEdit: func(d map[string]any) { d["last_sample_at_ns"] = int64(1000000001) }, finalReason: jump, want: jump, wantREST: 1},
		{name: "gap_during_request", finalReason: "fb_poly_jump_book_unavailable", want: "fb_poly_jump_book_unavailable", wantREST: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jumps, restCalls := 0, 0
			ops := &watchgroup.Ops{
				FBPolyJumpEnabled: func() bool { return true },
				FBPolyRESTEnabled: func() bool { return true },
				FBPolyCooldownRecheckAllowed: func(_ watchgroup.FBPolyOrderCheck, detail map[string]any) bool {
					return !tc.disabled
				},
				FBPolyJumpCheck: func(_ int, _ bool, d map[string]any) string {
					jumps++
					d["token_id"] = "token"
					d["last_ask"] = .35
					d["last_sample_at_ns"] = int64(1000000000)
					d["book_exchange_at_ms"] = int64(1000)
					d["cooldown_recheck_eligible"] = true
					if jumps == 1 {
						if tc.initialEdit != nil {
							tc.initialEdit(d)
						}
						return jump
					}
					if tc.finalEdit != nil {
						tc.finalEdit(d)
					}
					return tc.finalReason
				},
				FBPolyRESTCheck: func(_ watchgroup.FBPolyOrderCheck, d map[string]any) string {
					restCalls++
					d["poly_best_ask"] = .35
					d["poly_book_at_ms"] = "1001"
					if tc.restEdit != nil {
						tc.restEdit(d)
					}
					return tc.restReason
				},
			}
			detail := map[string]any{}
			got := FBPolyPrefireCheck(ops, p, .95, detail)
			if got != tc.want || restCalls != tc.wantREST {
				t.Fatalf("got %q REST calls %d, want %q REST calls %d, detail %+v", got, restCalls, tc.want, tc.wantREST, detail)
			}
			if got == "" && (jumps != 2 || detail["cooldown_recheck"].(map[string]any)["status"] != "passed") {
				t.Fatalf("missing final confirmation: %+v", detail)
			}
		})
	}
}
