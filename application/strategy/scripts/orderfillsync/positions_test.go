package orderfillsync

import (
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
	"math"
	"testing"
)

func TestRepairedSettlementKeepsLegIdentity(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		floor float64
	}{
		{entity.StrategyTypeOneX2YesTriple, 18},
		{entity.StrategyTypeOneX2NoTriple, 37},
		{entity.StrategyTypeOneX2VsHalfSpread3Leg, 18},
		{entity.StrategyTypeOneX2NoVsHalfSpread3Leg, 37},
	} {
		var legs []*entity.ArbBinaryOrder
		for i, q := range []int64{19, 4, 21} {
			legs = append(legs, &entity.ArbBinaryOrder{ArbOppNo: "source", StrategyType: tc.kind, SideNo: uint8(i + 1), Side: "YES", Platform: "POLYMARKET",
				TokenID: string(rune('a' + i)), TradeQty: decimal.NewFromInt(q), TradeAmount: decimal.NewFromInt(4)})
		}
		repair := *legs[1]
		repair.StrategyType = entity.StrategyTypeLegRepair
		repair.Action = "BUY"
		repair.TradeQty = decimal.NewFromInt(14)
		repair.Fee = decimal.NewFromFloat(.1)
		repair.TimeList = `{"source_arb_opp_no":"source"}`
		qty, cost, floor, ok := positions(legs, []*entity.ArbBinaryOrder{&repair})
		if !ok || qty[1] != 18 || math.Abs(cost-16.1) > 1e-6 || floor != tc.floor {
			t.Fatalf("kind=%s qty=%v cost=%f floor=%f", tc.kind, qty, cost, floor)
		}
		repair.TokenID = "wrong"
		if _, _, _, ok := positions(legs, []*entity.ArbBinaryOrder{&repair}); ok {
			t.Fatal("unrelated repair counted")
		}
	}
}
