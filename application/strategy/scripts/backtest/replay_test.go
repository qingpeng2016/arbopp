package backtest

import (
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestConvertWSRowsNormalizesPolyNoToken(t *testing.T) {
	mapKey := "map-key"
	outcomes := []entity.MarketOutcome{{
		ID: 11, MarketRowID: 7, Platform: appcommon.PlatformPolymarket,
		MapKey: &mapKey, YesTokenID: "yes-token", NoTokenID: "no-token",
	}}
	rows := []entity.OrderBookWS{{
		ID: 9, MapKey: &mapKey, Platform: appcommon.PlatformPolymarket, MarketRowID: 7,
		TokenID: "no-token", SnapshotAtMs: 1700000000000,
		OrderBookBids: `[[0.40,10]]`, OrderBookAsks: `[[0.50,8]]`,
	}}
	converted := convertWSRows(rows, outcomes)
	if len(converted) != 1 {
		t.Fatalf("converted rows = %d, want 1", len(converted))
	}
	if converted[0].MarketOutcomeID != 11 || converted[0].SnapshotAtMs != 1700000000000 {
		t.Fatalf("unexpected converted row: %+v", converted[0])
	}
	if converted[0].OrderBookBids != `[[0.5,8]]` || converted[0].OrderBookAsks != `[[0.6,10]]` {
		t.Fatalf("NO book was not inverted to YES view: bids=%s asks=%s", converted[0].OrderBookBids, converted[0].OrderBookAsks)
	}
}

func TestParseLevelPairsAcceptsStringNumbers(t *testing.T) {
	levels, err := parseLevelPairs(`[["0.016","362"],[0.02,3]]`)
	if err != nil {
		t.Fatalf("parseLevelPairs returned error: %v", err)
	}
	if len(levels) != 2 || levels[0].Price != 0.016 || levels[0].Size != 362 || levels[1].Price != 0.02 || levels[1].Size != 3 {
		t.Fatalf("unexpected levels: %+v", levels)
	}
}
