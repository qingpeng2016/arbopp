package makerarb

import (
	"math"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestBuildMakerArbProfitScalesBeyondShareCap(t *testing.T) {
	row := BuildMakerArbProfit(ProfitInput{
		ArbOppNo:       "mk_test",
		SXShares:       8,
		SXPrice:        0.30,
		SXStake:        2.4,
		PolyShares:     8,
		PolyPrice:      0.65,
		PolyFee:        0.16,
		FullyHedged:    true,
		PolyAsk:        0.65,
		PolyAskSz:      400,
		SXAsk:          0.31,
		SXAskSz:        50,
		MinQuoteShares: 6,
		MaxQuoteShares: 8,
	})
	if row.HedgeStatus != "FULL" {
		t.Fatalf("status %s", row.HedgeStatus)
	}
	profit, _ := row.ProfitUSDC.Float64()
	// payout 8 - cost (2.4+5.2+0.16) = 0.24
	if profit < 0.2 || profit > 0.3 {
		t.Fatalf("profit %v", profit)
	}
	theoSh, _ := row.TheoMaxShares.Float64()
	if theoSh != 50 {
		t.Fatalf("theo shares want 50 (sx depth), got %v reason=%s", theoSh, row.LimitReason)
	}
	if row.LimitReason != "sx_ask_depth" {
		t.Fatalf("reason %s", row.LimitReason)
	}
	theoPnL, _ := row.TheoMaxProfitUSDC.Float64()
	if theoPnL <= profit {
		t.Fatalf("theo pnl %v should exceed capped profit %v", theoPnL, profit)
	}
}

func TestBuildMakerArbProfitUnequalSharesUsesBothOutcomes(t *testing.T) {
	filled := time.Date(2026, 12, 5, 17, 43, 30, 0, time.UTC)
	settle := filled.Add(6 * time.Hour)
	row := BuildMakerArbProfit(ProfitInput{
		ArbOppNo:    "mk_dnczhbj1z3cr_1",
		SXShares:    5.99043,
		SXPrice:     0.52250005,
		SXStake:     3.13,
		PolyShares:  6.404762,
		PolyPrice:   0.42,
		FullyHedged: true,
		ErrMsg:      "poly_hedge_zero_fill",
		PolyAsk:     0.42,
		PolyAskSz:   534.63,
		SXAsk:       0.6275,
		SXAskSz:     31.375,
		FilledAt:    filled,
		SettleAt:    settle,
	})
	if row.HedgeStatus != "FULL" {
		t.Fatalf("status %s", row.HedgeStatus)
	}
	if row.ErrMsg != "" {
		t.Fatalf("stale err kept: %s", row.ErrMsg)
	}
	assertNear(t, "min", row.MinProfitUSDC, 0.17043)
	assertNear(t, "max", row.MaxProfitUSDC, 0.584762)
	assertNear(t, "avg", row.AvgProfitUSDC, 0.377596)
	assertNear(t, "profit", row.ProfitUSDC, 0.17043)
	assertNear(t, "cost", row.CostUSDC, 5.82)
	assertNear(t, "poly", row.PolyShares, 6.404762)
	if row.SettleAt == nil || !row.SettleAt.Equal(settle) {
		t.Fatalf("settle %v", row.SettleAt)
	}
	// 0.17043/5.82 * (365*24/6) ≈ 42.75
	assertNear(t, "min ann", row.MinAnnualized, 0.17043/5.82*(365*24/6))
	if row.HoldSeconds != 6*3600 {
		t.Fatalf("hold %d", row.HoldSeconds)
	}
}

func assertNear(t *testing.T, name string, got decimal.Decimal, want float64) {
	t.Helper()
	v, _ := got.Float64()
	if math.Abs(v-want) > 0.0005 {
		t.Fatalf("%s got %v want %v", name, v, want)
	}
}

func TestParseEventTimeUTCDateOnlyUsesEndOfDay(t *testing.T) {
	got, ok := ParseEventTimeUTC("2026-12-05")
	if !ok {
		t.Fatal("date only should parse")
	}
	want := time.Date(2026, 12, 5, 23, 59, 59, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("got %v", got)
	}
}

func TestBuildMakerArbProfitRecordsLoss(t *testing.T) {
	row := BuildMakerArbProfit(ProfitInput{
		SXShares: 10,
		SXPrice:  0.6,
		SXStake:  6,
		Failed:   true,
		ErrMsg:   "poly_hedge_zero_fill",
	})
	if row.HedgeStatus != "FAILED" {
		t.Fatalf("status %s", row.HedgeStatus)
	}
	profit, _ := row.ProfitUSDC.Float64()
	if profit >= 0 {
		t.Fatalf("expected loss, got %v", profit)
	}
}
