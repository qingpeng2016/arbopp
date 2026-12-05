package makerarb

import "testing"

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
