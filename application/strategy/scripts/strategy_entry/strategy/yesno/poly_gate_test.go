package yesno

import (
	"errors"
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

func TestPolyMarketCheckBlocksClosedBookBeforeFB(t *testing.T) {
	var got string
	ops := &watchgroup.Ops{PolyMarketOpen: func(token string) error {
		got = token
		return errors.New("polymarket orderbook 404")
	}}
	detail := map[string]any{}
	poly := ExecSide{Platform: appcommon.PlatformPolymarket, YesToken: "yes-token"}
	fb := ExecSide{Platform: appcommon.PlatformFB}
	if reason := PolyMarketCheck(ops, detail, fb, poly); reason != "poly_market_unavailable" {
		t.Fatalf("reason=%q", reason)
	}
	if got != "yes-token" {
		t.Fatalf("token=%q", got)
	}
	if detail["stage"] != "poly_market" {
		t.Fatalf("detail=%v", detail)
	}
}

func TestPolyMarketCheckAllowsEmptyMakerBook(t *testing.T) {
	ops := &watchgroup.Ops{PolyMarketOpen: func(string) error { return nil }}
	poly := ExecSide{Platform: appcommon.PlatformPolymarket, YesToken: "yes-token"}
	fb := ExecSide{Platform: appcommon.PlatformFB}
	if reason := PolyMarketCheck(ops, nil, fb, poly); reason != "" {
		t.Fatalf("reason=%q", reason)
	}
}
