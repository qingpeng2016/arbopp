package makerarb

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

func TestRecoveryFillEventSkipsAlreadyRecordedShares(t *testing.T) {
	meta := journalQuote{OrderID: "0x1", MarketHash: "0xmh", BuyYes: true, Price: 0.4}
	fill := &httprepo.SxbetOrderFill{NetPayoutQty: 8, AvgPrice: 0.4, FeeUSDT: 0.1}
	if _, ok := recoveryFillEvent(meta, fill, 8, time.Unix(1, 0)); ok {
		t.Fatal("shares already in orders must not be hedged again")
	}
}

func TestRecoveryFillEventEmitsUnhedgedDelta(t *testing.T) {
	meta := journalQuote{
		OrderID:       "0xabc",
		ClientOrderID: "cid",
		MarketHash:    "0xmh",
		BuyYes:        false,
		Price:         0.42,
	}
	fill := &httprepo.SxbetOrderFill{NetPayoutQty: 10, AvgPrice: 0.4, FeeUSDT: 0.2}
	ev, ok := recoveryFillEvent(meta, fill, 4, time.Unix(10, 0).UTC())
	if !ok {
		t.Fatal("expected a recovery fill")
	}
	if !ev.ForceLive || ev.IsBettingOutcomeOne || ev.NetShares < 5.99 || ev.NetShares > 6.01 {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if ev.StakeUSDC < 2.39 || ev.StakeUSDC > 2.41 {
		t.Fatalf("stake = %v", ev.StakeUSDC)
	}
	if ev.CeRefundFeeUSDC < 0.11 || ev.CeRefundFeeUSDC > 0.13 {
		t.Fatalf("fee = %v", ev.CeRefundFeeUSDC)
	}
}

func TestQuoteJournalRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "open.json")
	j := newQuoteJournal(path)
	j.Upsert(journalQuote{
		OrderID:    "0xord",
		MarketHash: "0xmh",
		BuyYes:     true,
		Price:      0.31,
		PlacedAt:   time.Unix(20, 0).UTC(),
		Pair:       QuotePair{SXMarketHash: "0xmh", MapKey: "nba|phi", PolyNoTokenID: "no-token"},
	})
	j2 := newQuoteJournal(path)
	list := j2.List()
	if len(list) != 1 || list[0].Pair.PolyNoTokenID != "no-token" || list[0].Pair.MapKey != "nba|phi" {
		t.Fatalf("journal reload = %+v", list)
	}
	j2.Retain(map[string]struct{}{})
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if n := len(newQuoteJournal(path).List()); n != 0 {
		t.Fatalf("retain dropped nothing, left %d", n)
	}
}
