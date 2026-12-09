package fbapp

import (
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestDedupeMarketsPrefersFB(t *testing.T) {
	mk := "v1|test|x"
	rows := []persistententity.Market{
		{Platform: appcommon.PlatformPolymarket, PlatformMarketID: "p1", MapKey: &mk},
		{Platform: appcommon.PlatformFB, PlatformMarketID: "f1", MapKey: &mk},
	}
	got := dedupeMarkets(rows)
	if len(got) != 1 {
		t.Fatalf("want 1 row, got %d", len(got))
	}
	if got[0].PlatformMarketID != "f1" {
		t.Fatalf("want FB row, got %s", got[0].PlatformMarketID)
	}
}

func TestNormalizeEventStartUTC(t *testing.T) {
	if normalizeEventStartUTC("2026-12-10 18:00:00") == "" {
		t.Fatal("expected parsed time")
	}
}