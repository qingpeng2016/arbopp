package makerarb

import (
	"math"
	"testing"
	"time"
)

func TestPolyTakerFeeFormula(t *testing.T) {
	// 官方费率表：100 份，Sports coef=0.05 -> p=0.50 收 $1.25；p=0.40/0.60 收 $1.20；p=0.20/0.80 收 $0.80
	cases := []struct {
		p       float64
		want100 float64
	}{
		{0.50, 1.25},
		{0.40, 1.20},
		{0.60, 1.20},
		{0.20, 0.80},
		{0.80, 0.80},
		{0.10, 0.45},
	}
	for _, tc := range cases {
		got := 100 * PolyTakerFeePerShare(tc.p, 0.05)
		if math.Abs(got-tc.want100) > 1e-6 {
			t.Fatalf("p=%.2f fee100=%.6f want %.6f", tc.p, got, tc.want100)
		}
	}
}

func TestComputeSafeMakerBidWithAndWithoutMakerFee(t *testing.T) {
	// Poly 卖一 0.44，coef=0.05 -> fee=0.01232，slipBuf=0.005 -> polyEff=0.45732
	// targetMargin=0.025 -> maxSxNetCost = 1 - 0.45732 - 0.025 = 0.51768
	// step=0.0025 向下取整 -> 0.5175
	px, eff, ok := ComputeSafeMakerBid(0.44, 0.05, 0.0, 0.025, 0.005, 0.0025)
	if !ok {
		t.Fatalf("expected valid maker bid")
	}
	if math.Abs(eff-0.45732) > 1e-6 {
		t.Fatalf("polyEff=%.6f want 0.45732", eff)
	}
	if math.Abs(px-0.5175) > 1e-6 {
		t.Fatalf("px=%.6f want 0.5175", px)
	}

	// 若账号存在 2% makerPayoutFee，则反算价格必须更低以保证净成本不越界
	pxFee, _, ok := ComputeSafeMakerBid(0.44, 0.05, 0.02, 0.025, 0.005, 0.0025)
	if !ok {
		t.Fatalf("expected valid maker bid with fee")
	}
	if pxFee >= px {
		t.Fatalf("expected maker bid with 2%% fee (%.4f) < zero-fee bid (%.4f)", pxFee, px)
	}
	// 验证反算后的净成本满足 <= 1 - eff - margin
	netCost := pxFee / (1.0 - 0.02*(1.0-pxFee))
	if netCost > 1.0-eff-0.025+1e-9 {
		t.Fatalf("netCost=%.6f exceeded max %.6f", netCost, 1.0-eff-0.025)
	}

	// Poly 卖一太高（0.97）无利润空间 -> ok=false
	if _, _, ok := ComputeSafeMakerBid(0.97, 0.05, 0, 0.025, 0.005, 0.0025); ok {
		t.Fatalf("expected ok=false when polyAsk=0.97")
	}

	// 验证 min_quote_shares=5 / max_quote_shares=10 为份额口径：
	// 低价 SX 挂单（0.2325 vs Poly 0.71）精确按 <= 10 份计算，绝不放大 Poly 腿打爆余额！
	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.MaxQuoteShares = 10.0
	cfg.MinQuoteShares = 5.0
	cfg.PreTargetMargin = 0.04
	q := ComputeDesiredQuote(PolyBookSnapshot{BestBid: 0.70, BestAsk: 0.71, BestAskSz: 500, UpdatedAt: time.Now()}, false, 100.0, cfg)
	if !q.Valid {
		t.Fatalf("expected valid desired quote, got %+v", q)
	}
	if q.Shares > cfg.MaxQuoteShares+1e-4 || q.Shares < cfg.MinQuoteShares {
		t.Fatalf("shares (%.4f) must be within [%.1f, %.1f]: %+v", q.Shares, cfg.MinQuoteShares, cfg.MaxQuoteShares, q)
	}
	combinedCost := q.StakeUSDC + q.Shares*q.PolyEffCost
	if combinedCost > cfg.MaxQuoteShares {
		t.Fatalf("combined SX+Poly cost (%.2f) must be < MaxQuoteShares (%.2f): %+v", combinedCost, cfg.MaxQuoteShares, q)
	}
	// 剩余实盘敞口仅够 3 份（< min_quote_shares=5）时，实盘不挂单
	if qSmall := ComputeDesiredQuote(PolyBookSnapshot{BestBid: 0.70, BestAsk: 0.71, BestAskSz: 500, UpdatedAt: time.Now()}, false, 2.8, cfg); qSmall.Valid {
		t.Fatalf("expected invalid quote when remaining budget only affords < min_quote_shares, got %+v", qSmall)
	}
}

func TestCheckPolyHealthAllConditions(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultConfig()
	good := PolyBookSnapshot{
		TokenID:   "tok1",
		BestBid:   0.43,
		BestBidSz: 500,
		BestAsk:   0.44,
		BestAskSz: 500, // 500 份 ($220) >= 3*20 & >= $50
		UpdatedAt: now.Add(-100 * time.Millisecond),
	}
	if h := CheckPolyHealth(good, 20, now, cfg); !h.Healthy {
		t.Fatalf("expected healthy book, got %+v", h)
	}

	// 1. 盘口几秒没变化仍然健康。安静不是断流，断流看连接消息。
	quiet := good
	quiet.UpdatedAt = now.Add(-3 * time.Second)
	if h := CheckPolyHealth(quiet, 20, now, cfg); !h.Healthy {
		t.Fatalf("quiet book must stay healthy, got %+v", h)
	}

	// 2. 价差拉宽（突发进球/封盘特征）
	wide := good
	wide.BestBid = 0.25
	wide.BestAsk = 0.65
	if h := CheckPolyHealth(wide, 20, now, cfg); h.Healthy {
		t.Fatalf("expected wide spread unhealthy")
	}

	// 3. 卖一深度份数不足倍数
	thinShares := good
	thinShares.BestAskSz = 50 // < 20 * 3
	if h := CheckPolyHealth(thinShares, 20, now, cfg); h.Healthy {
		t.Fatalf("expected thin shares unhealthy")
	}

	// 4. 卖一深度美元不足
	thinUSDC := good
	thinUSDC.BestAsk = 0.20
	thinUSDC.BestBid = 0.19
	thinUSDC.BestAskSz = 100 // 100 * 0.20 = $20 < $50
	if h := CheckPolyHealth(thinUSDC, 10, now, cfg); h.Healthy {
		t.Fatalf("expected thin usdc unhealthy")
	}

	// 5. 买一卖一倒挂
	crossed := good
	crossed.BestBid = 0.45
	crossed.BestAsk = 0.44
	if h := CheckPolyHealth(crossed, 20, now, cfg); h.Healthy {
		t.Fatalf("expected crossed book unhealthy")
	}
}

func TestApplyPostOnlyGuard(t *testing.T) {
	d := DesiredQuote{Valid: true, Price: 0.755, Shares: 10, StakeUSDC: 7.55, PolyAsk: 0.19}
	if g := ApplyPostOnlyGuard(d, 0); !g.Valid {
		t.Fatalf("no SX ask should pass through: %+v", g)
	}
	if g := ApplyPostOnlyGuard(d, 0.80); !g.Valid || g.Price != 0.755 {
		t.Fatalf("bid below ask should pass: %+v", g)
	}
	if g := ApplyPostOnlyGuard(d, 0.755); g.Valid || g.Reason != "post_only_would_cross" {
		t.Fatalf("bid == ask must block: %+v", g)
	}
	if g := ApplyPostOnlyGuard(d, 0.693); g.Valid || g.Reason != "post_only_would_cross" {
		t.Fatalf("bid > ask must block: %+v", g)
	}
	invalid := DesiredQuote{Valid: false, Reason: "no_positive_margin"}
	if g := ApplyPostOnlyGuard(invalid, 0.50); g.Valid || g.Reason != "no_positive_margin" {
		t.Fatalf("invalid desired must keep original reason: %+v", g)
	}
}

func TestDecideQuoteActionAsymmetricRepricing(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.SafeRepriceCooldownMs = 3000
	cfg.MinRepriceTick = 0.005
	cfg.SxOddsStep = 0.0025

	healthy := HealthCheckResult{Healthy: true, Reason: "ok"}
	unhealthy := HealthCheckResult{Healthy: false, Reason: "poly_spread_wide"}
	desired := DesiredQuote{Valid: true, Price: 0.515, Shares: 19.4, StakeUSDC: 10}

	// 1. 无挂单 + 健康 + 有效 -> PLACE
	if d := DecideQuoteAction(nil, desired, healthy, now, cfg); d.Action != ActionPlace {
		t.Fatalf("want PLACE, got %+v", d)
	}

	active := &ActiveQuote{
		OrderID:        "0x1",
		Price:          0.515,
		PlacedAt:       now.Add(-500 * time.Millisecond),
		LastRepricedAt: now.Add(-500 * time.Millisecond),
	}

	// 2. 盘口不健康 -> URGENT CANCEL
	if d := DecideQuoteAction(active, desired, unhealthy, now, cfg); d.Action != ActionCancel || !d.Urgent {
		t.Fatalf("want URGENT CANCEL, got %+v", d)
	}

	// 3. 危险方向（Poly 涨价 -> desired.Price 降到 0.5125，仅差 1 档且在冷却期内）-> 0 延迟 URGENT REPLACE
	dangerDesired := desired
	dangerDesired.Price = 0.5125
	if d := DecideQuoteAction(active, dangerDesired, healthy, now, cfg); d.Action != ActionReplace || !d.Urgent {
		t.Fatalf("danger direction must bypass cooldown and URGENT REPLACE, got %+v", d)
	}

	// 4. 安全方向（Poly 跌价 -> desired.Price 涨到 0.530），但在冷却期内 -> NOOP
	safeDesired := desired
	safeDesired.Price = 0.530
	if d := DecideQuoteAction(active, safeDesired, healthy, now, cfg); d.Action != ActionNoop {
		t.Fatalf("safe direction within cooldown should NOOP, got %+v", d)
	}

	// 5. 安全方向过冷却，但变动 < MinRepriceTick (0.0025 < 0.005) -> NOOP
	smallUp := desired
	smallUp.Price = 0.5175
	later := now.Add(5 * time.Second)
	if d := DecideQuoteAction(active, smallUp, healthy, later, cfg); d.Action != ActionNoop {
		t.Fatalf("safe direction below min tick should NOOP, got %+v", d)
	}

	// 6. 安全方向过冷却且变动 >= MinRepriceTick -> 非紧急 REPLACE
	if d := DecideQuoteAction(active, safeDesired, healthy, later, cfg); d.Action != ActionReplace || d.Urgent {
		t.Fatalf("safe direction after cooldown should non-urgent REPLACE, got %+v", d)
	}
}
