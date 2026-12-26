package orderresultnotify

import (
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

func filledOrder(strategy, platform string, side uint8, qty, amount float64) *entity.ArbBinaryOrder {
	return &entity.ArbBinaryOrder{
		StrategyType: strategy,
		ArbOppNo:     "opp-1",
		MapKey:       "map-1",
		SideNo:       side,
		Platform:     platform,
		Side:         "YES",
		Status:       "FILLED",
		TradeQty:     decimal.NewFromFloat(qty),
		TradeAmount:  decimal.NewFromFloat(amount),
	}
}

func TestBuildResultBinaryUsesBothPlatformsAndComputesPnL(t *testing.T) {
	rows := []*entity.ArbBinaryOrder{
		filledOrder("BINARY_YES_NO", "FB", 1, 10, 4),
		filledOrder("BINARY_YES_NO", "POLYMARKET", 2, 10, 5),
	}

	got, ok := buildResult(rows)
	if !ok {
		t.Fatal("expected a cross-platform result")
	}
	if got.cost != 9 || got.worst != 1 || got.best != 1 {
		t.Fatalf("unexpected result: cost=%v worst=%v best=%v", got.cost, got.worst, got.best)
	}
}

func TestBuildResultIncludesRepairFillOnce(t *testing.T) {
	original := filledOrder("BINARY_YES_NO", "FB", 1, 10, 4)
	second := filledOrder("BINARY_YES_NO", "POLYMARKET", 2, 0, 0)
	second.Status = "NO_FILL"
	repair := filledOrder(entity.StrategyTypeLegRepair, "POLYMARKET", 2, 10, 5)
	rows := []*entity.ArbBinaryOrder{original, second, repair}

	got, ok := buildResult(rows)
	if !ok {
		t.Fatal("expected a repaired cross-platform result")
	}
	if len(got.legs) != 2 || got.legs[1].fill != 10 {
		t.Fatalf("repair fill was not aggregated: %#v", got.legs)
	}
	if got.cost != 9 || got.worst != 1 {
		t.Fatalf("unexpected repaired result: cost=%v worst=%v", got.cost, got.worst)
	}
}

func TestBuildResultRejectsSinglePlatformFill(t *testing.T) {
	rows := []*entity.ArbBinaryOrder{
		filledOrder("BINARY_YES_NO", "FB", 1, 10, 4),
		filledOrder("BINARY_YES_NO", "FB", 2, 10, 4),
	}
	if _, ok := buildResult(rows); ok {
		t.Fatal("single-platform fills must not produce an order-webhook result")
	}
}

func TestBuildResultReportsCrossPlatformPartialTriple(t *testing.T) {
	rows := []*entity.ArbBinaryOrder{
		filledOrder("ONE_X2_YES_TRIPLE", "POLYMARKET", 1, 10, 2),
		filledOrder("ONE_X2_YES_TRIPLE", "POLYMARKET", 2, 0, 0),
		filledOrder("ONE_X2_YES_TRIPLE", "FB", 3, 10, 3),
	}
	got, ok := buildResult(rows)
	if !ok || len(got.legs) != 3 {
		t.Fatalf("expected a partial cross-platform result, got ok=%v legs=%d", ok, len(got.legs))
	}
	if got.legs[1].fill != 0 {
		t.Fatalf("expected the unfilled leg to remain visible: %#v", got.legs)
	}
	if got.complete {
		t.Fatal("partial triple must not be marked complete")
	}
}

func TestBuildResultDistinguishesUnbalancedFullFills(t *testing.T) {
	rows := []*entity.ArbBinaryOrder{
		filledOrder("ONE_X2_YES_TRIPLE", "FB", 1, 25.32, 6.7),
		filledOrder("ONE_X2_YES_TRIPLE", "POLYMARKET", 2, 24.691357, 4.9),
		filledOrder("ONE_X2_YES_TRIPLE", "POLYMARKET", 3, 34.482759, 6.9),
	}
	got, ok := buildResult(rows)
	if !ok || !got.complete || got.aligned {
		t.Fatalf("expected complete but unbalanced fills, got ok=%v complete=%v aligned=%v", ok, got.complete, got.aligned)
	}
	fields := got.fields()
	if fields[0].Key != "成交状态" || fields[0].Value != "各腿均有成交，份额不一致" {
		t.Fatalf("unexpected status field: %#v", fields[0])
	}
}
