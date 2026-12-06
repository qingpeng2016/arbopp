package makerarb

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

// TestDynamicSizing_SimMode_MultiLevelAndHysteresis 验证模拟盘全链路：
// 1. 单档 Ask1 不足旧门限时，dynamic_sizing 跨档吃 Ask1+Ask2 选出动态大桶并绑定 polyMaxSignPrice；
// 2. Poly 深度跌入迟滞维持区（2.0x~3.0x）时，Engine 与 Watchdog 均保持静默不撤单、不误改价；
// 3. SX 模拟盘口两次吃单（先部分成交 10 份、再吃完剩余），Poly 模拟盘跨档成交、守恒台账无双扣、最终归零。
func TestDynamicSizing_SimMode_MultiLevelAndHysteresis(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.SimOrdersEnabled = true
	cfg.DynamicSizing.Enabled = true
	cfg.DynamicSizing.SimSXWalletUSDC = 500
	cfg.DynamicSizing.SimPolyWalletUSDC = 500
	cfg.DynamicSizing.QuoteSizeBuckets = []float64{6, 10, 15, 25, 40, 60}
	cfg.DynamicSizing.PreMaxQuoteShares = 60
	cfg.DynamicSizing.PreMaxSXStakeUSDC = 200
	cfg.DynamicSizing.PreMaxPolyHedgeUSDC = 200

	rec := &mockRecorder{}
	hedger := NewHedger(&mockPolyClient{}, rec)
	eng := NewEngine(&mockSXClient{}, hedger, cfg)
	eng.SetSimHedgeAsync(false)

	pair := samplePair(now, false) // 赛前
	eng.SetPairs(ctx, []QuotePair{pair})

	// Step 1: Poly NO 卖一仅有 25 份 @0.50（$12.50，旧单档 $35 规则根本不会挂单），
	// 但卖二 0.51 有 100 份，跨档在 <=0.51 合计 125 份（足够 40 份桶的 3.0x = 120 份安全深度！）。
	snap1 := PolyBookSnapshot{
		TokenID:   pair.PolyNoTokenID,
		BestBid:   0.49,
		BestBidSz: 80,
		BestAsk:   0.50,
		BestAskSz: 25,
		Asks: []dynamicsizing.PriceLevel{
			{Price: 0.50, Size: 25},
			{Price: 0.51, Size: 100},
		},
		UpdatedAt: now,
	}
	eng.OnPolyBookUpdate(ctx, snap1, now)

	eng.mu.Lock()
	q := eng.activeQuotes[quoteSlotKey{MarketHash: pair.SXMarketHash, BuyYes: true}]
	eng.mu.Unlock()
	if q == nil {
		t.Fatalf("expected sim dynamic quote placed using multi-level Poly depth (Ask1+Ask2)")
	}
	if !q.SimOrder {
		t.Fatalf("expected SimOrder=true")
	}
	if q.Shares < 24 || q.Shares > 41 {
		t.Fatalf("expected dynamic bucket around 25..40 shares, got %.4f", q.Shares)
	}
	if q.PolyMaxSignPrice < 0.509 || q.PolyMaxSignPrice > 0.511 {
		t.Fatalf("expected bound PolyMaxSignPrice=0.51, got %.4f", q.PolyMaxSignPrice)
	}
	origOrderID := q.OrderID
	origShares := q.Shares
	origPrice := q.Price

	ls1 := eng.DynamicLedgerSnapshot()
	if ls1.RestingSX <= 0 || ls1.RestingPoly <= 0 {
		t.Fatalf("expected ledger resting reservation > 0, got %+v", ls1)
	}

	// Step 2: Poly 深度降到迟滞维持区（总深度 = origShares * 2.3，低于 3.0x 入场但高于 2.0x 急撤，且总名义 >= $35）
	now2 := now.Add(2 * time.Second)
	holdDepth := math.Max(origShares*2.3, 72.0) // 72 * 0.50 = $36 >= $35
	snap2 := PolyBookSnapshot{
		TokenID:   pair.PolyNoTokenID,
		BestBid:   0.49,
		BestBidSz: 80,
		BestAsk:   0.50,
		BestAskSz: 25,
		Asks: []dynamicsizing.PriceLevel{
			{Price: 0.50, Size: 25},
			{Price: 0.51, Size: holdDepth - 25},
		},
		UpdatedAt: now2,
	}
	eng.OnPolyBookUpdate(ctx, snap2, now2)
	eng.TickWatchdog(ctx, now2)

	eng.mu.Lock()
	qAfterHold := eng.activeQuotes[quoteSlotKey{MarketHash: pair.SXMarketHash, BuyYes: true}]
	eng.mu.Unlock()
	if qAfterHold == nil || qAfterHold.OrderID != origOrderID {
		t.Fatalf("expected hysteresis hold (no cancel/reprice), orig=%s got=%+v", origOrderID, qAfterHold)
	}

	// Step 3: SX 公共盘口出现 10 份对手卖单穿过我方挂单价 → 模拟部分成交 10 份 + Poly 模拟对冲
	now3 := now2.Add(2 * time.Second)
	eng.OnSXPublicBookUpdate(ctx, pair.SXMarketHash, origPrice, 10, 0, 0, now3)

	c1, okC := eng.DynamicOrderConservation(origOrderID)
	if !okC {
		t.Fatalf("missing conservation state for %s", origOrderID)
	}
	sumStake := c1.RestingStakeUSDC + c1.ConfirmedFilledStakeUSDC + c1.ConfirmedCancelledStakeUSDC + c1.VanishedStakeUSDC
	if math.Abs(sumStake-c1.InitialStakeUSDC) > 1e-6 {
		t.Fatalf("conservation violated: sum=%.6f init=%.6f (%+v)", sumStake, c1.InitialStakeUSDC, c1)
	}
	if math.Abs(c1.ConfirmedFilledShares-10.0) > 0.25 {
		t.Fatalf("expected ~10 confirmed filled shares (no double deduct), got %.4f", c1.ConfirmedFilledShares)
	}
	if c1.RestingStakeUSDC <= 0 {
		t.Fatalf("expected remaining resting stake > 0 after partial fill, got %.4f", c1.RestingStakeUSDC)
	}

	// Step 4: SX 再次出现大卖单吃完剩余份额 → 第二次模拟对冲跨 Ask1+Ask2 成交
	now4 := now3.Add(2 * time.Second)
	eng.OnSXPublicBookUpdate(ctx, pair.SXMarketHash, origPrice, 100, 0, 0, now4)

	eng.mu.Lock()
	qDone := eng.activeQuotes[quoteSlotKey{MarketHash: pair.SXMarketHash, BuyYes: true}]
	eng.mu.Unlock()
	if qDone != nil {
		t.Fatalf("expected sim quote fully consumed, still active: %+v", qDone)
	}

	lsFinal := eng.DynamicLedgerSnapshot()
	if lsFinal.RestingSX > 1e-6 || lsFinal.PendingHedgePoly > 1e-6 {
		t.Fatalf("expected resting & pending hedge cleared after full sim hedge, got %+v", lsFinal)
	}
	if eng.Stat().SimOrderCount != 2 {
		t.Fatalf("expected 2 sim hedged orders (partial + remainder), got %d", eng.Stat().SimOrderCount)
	}
	rec.mu.Lock()
	rowsN := len(rec.rows)
	rec.mu.Unlock()
	if rowsN < 4 {
		t.Fatalf("expected at least 4 recorded order rows (2 SX + 2 Poly), got %d", rowsN)
	}
}

// TestDynamicSizing_SimMode_AtomicWalletCap 验证多场并发竞争小钱包（$100）时：
// 多个槽位并发抢单，原子预留台账严守 wallet*0.85=$85 上限，绝不超配，且完整保留 $15 应急缓冲。
func TestDynamicSizing_SimMode_AtomicWalletCap(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.SimOrdersEnabled = true
	cfg.DynamicSizing.Enabled = true
	cfg.DynamicSizing.SimSXWalletUSDC = 100
	cfg.DynamicSizing.SimPolyWalletUSDC = 100
	cfg.DynamicSizing.CashBalanceSafetyRatio = 0.85
	cfg.DynamicSizing.MaxRestingPolyLeverage = 1.0
	cfg.DynamicSizing.QuoteSizeBuckets = []float64{6, 10, 15, 25, 40, 60, 100}

	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.SetSimHedgeAsync(false)

	pairs := make([]QuotePair, 3)
	for i := 0; i < 3; i++ {
		p := samplePair(now, false)
		p.MapKey = fmt.Sprintf("v1|NBA|game-%d", i+1)
		p.SXMarketHash = fmt.Sprintf("0xsx_game_%d", i+1)
		p.PolyConditionID = fmt.Sprintf("0xpoly_game_%d", i+1)
		p.PolyYesTokenID = fmt.Sprintf("poly_yes_%d", i+1)
		p.PolyNoTokenID = fmt.Sprintf("poly_no_%d", i+1)
		pairs[i] = p
	}
	eng.SetPairs(ctx, pairs)

	var wg sync.WaitGroup
	for _, p := range pairs {
		p := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
				TokenID:   p.PolyNoTokenID,
				BestBid:   0.49,
				BestBidSz: 500,
				BestAsk:   0.50,
				BestAskSz: 500,
				Asks:      []dynamicsizing.PriceLevel{{Price: 0.50, Size: 500}},
				UpdatedAt: now,
			}, now)
		}()
	}
	wg.Wait()

	ls := eng.DynamicLedgerSnapshot()
	if ls.TotalSXReservedUSDC > 85.01 {
		t.Fatalf("SX reserved %.4f exceeded wallet*0.85 (85.00)", ls.TotalSXReservedUSDC)
	}
	if ls.RawPolyReservedUSDC > 85.01 {
		t.Fatalf("Poly reserved %.4f exceeded wallet*0.85 (85.00)", ls.RawPolyReservedUSDC)
	}
	if ls.EmergencyBufferPoly < 14.99 {
		t.Fatalf("expected >= $15 emergency Poly buffer preserved, got %.4f", ls.EmergencyBufferPoly)
	}
	if eng.Stat().ActiveQuotes == 0 {
		t.Fatalf("expected at least 1 active quote placed within $85 cap")
	}
}

// TestDynamicSizing_Live_PartialFAKAndChase 验证实盘模式 P0-1/P0-2/P0-3：
// 1. 首枪 FAK 部分成交 20/60 份 → 追第二枪补齐 40 份 → FullyHedged=true；
// 2. 若第二枪未成 → FullyHedged=false, PartiallyHedged=true，结算表状态严格为 PARTIAL（不再误标 FULL）。
func TestDynamicSizing_Live_PartialFAKAndChase(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	pair := samplePair(now, false)

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.SimOrdersEnabled = false
	cfg.DynamicSizing.Enabled = true

	t.Run("partial_first_shot_then_chase_fills_all", func(t *testing.T) {
		poly := &mockPolyClient{
			handler: func(callIdx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error) {
				if callIdx == 0 {
					return "poly_shot_1", 20.0, 0.50, nil
				}
				return "poly_shot_2", shares, 0.52, nil
			},
		}
		hedger := NewHedger(poly, &mockRecorder{})
		tr, _ := dynamicsizing.NewHedgeTracker("")
		hedger.SetDynamicTracker(tr, nil, nil, nil)

		ev := SXFillEvent{
			FillID:                "fill_p01_a",
			OrderID:               "sx_ord_p01_a",
			MarketHash:            pair.SXMarketHash,
			IsBettingOutcomeOne:   true,
			IsMaker:               true,
			Status:                "MATCHED",
			StakeUSDC:             60.0 * 0.45,
			FillOdds:              0.45,
			NetShares:             60.0,
			AvgPrice:              0.45,
			ReceivedAt:            now,
			BoundPolyMaxSignPrice: 0.51,
		}
		out := hedger.HedgeFill(ctx, pair, ev, sampleLiveCreds().Poly, true, func(tokenID string) (PolyBookSnapshot, bool) {
			return PolyBookSnapshot{
				TokenID:   tokenID,
				BestBid:   0.49,
				BestBidSz: 100,
				BestAsk:   0.50,
				BestAskSz: 100,
				Asks:      []dynamicsizing.PriceLevel{{Price: 0.50, Size: 100}},
				UpdatedAt: now,
			}, true
		}, cfg, false, now)

		if !out.FullyHedged {
			t.Fatalf("expected FullyHedged=true after 20+40 chase, got %+v", out)
		}
		if math.Abs(out.PolyShares-60.0) > 1e-6 {
			t.Fatalf("expected PolyShares=60, got %.4f", out.PolyShares)
		}
		if len(out.PolyOrderIDs) != 2 {
			t.Fatalf("expected 2 poly shots, got %v", out.PolyOrderIDs)
		}
		def := tr.DeficitFor(pair.MapKey, pair.PolyNoTokenID)
		if def.ConfirmedDeficitShares > 0.01 {
			t.Fatalf("expected 0 remaining deficit, got %+v", def)
		}
	})

	t.Run("partial_only_marks_PARTIAL_not_FULL", func(t *testing.T) {
		poly := &mockPolyClient{
			handler: func(callIdx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error) {
				if callIdx == 0 {
					return "poly_shot_only", 20.0, 0.50, nil
				}
				return "poly_shot_miss", 0, 0, nil
			},
		}
		hedger := NewHedger(poly, &mockRecorder{})
		tr, _ := dynamicsizing.NewHedgeTracker("")
		hedger.SetDynamicTracker(tr, nil, nil, nil)

		ev := SXFillEvent{
			FillID:                "fill_p01_b",
			OrderID:               "sx_ord_p01_b",
			MarketHash:            pair.SXMarketHash,
			IsBettingOutcomeOne:   true,
			IsMaker:               true,
			Status:                "MATCHED",
			StakeUSDC:             60.0 * 0.45,
			FillOdds:              0.45,
			NetShares:             60.0,
			AvgPrice:              0.45,
			ReceivedAt:            now,
			BoundPolyMaxSignPrice: 0.51,
		}
		out := hedger.HedgeFill(ctx, pair, ev, sampleLiveCreds().Poly, true, func(tokenID string) (PolyBookSnapshot, bool) {
			return PolyBookSnapshot{
				TokenID:   tokenID,
				BestBid:   0.49,
				BestBidSz: 100,
				BestAsk:   0.50,
				BestAskSz: 100,
				Asks:      []dynamicsizing.PriceLevel{{Price: 0.50, Size: 100}},
				UpdatedAt: now,
			}, true
		}, cfg, false, now)

		if out.FullyHedged || !out.PartiallyHedged {
			t.Fatalf("expected FullyHedged=false, PartiallyHedged=true, got %+v", out)
		}
		// 同步验证 ComputeSettlement 绝不把 20/60 标为 FULL
		st := ComputeSettlement(60.0, 20.0, 27.0, 10.0, 0, 0.30, now, now.Add(time.Hour))
		if st.Status != "PARTIAL" {
			t.Fatalf("expected Status=PARTIAL for 20/60 fill, got %+v", st)
		}
	})
}

// TestDynamicSizing_ConfigApplyRows 验证 dynamic_sizing_config 单行 JSON 配置解析：
// 1. 局部 JSON 覆盖 + 省略字段沿用默认值 + config_value=0 时以 JSON.enabled=true 为准；
// 2. JSON 省略 enabled 时回退使用 config_value >= 0.5；
// 3. status=0 禁用该行；
// 4. 拼错未知字段名时严格报错不静默吞掉。
func TestDynamicSizing_ConfigApplyRows(t *testing.T) {
	jsonText := `{
		"enabled": true,
		"sim_sx_wallet_usdc": 800,
		"sim_poly_wallet_usdc": 600,
		"pre_max_quote_shares": 50,
		"live_max_quote_shares": 20,
		"pre_depth_safety_mult": 3.2,
		"live_depth_safety_mult": 4.5,
		"urgent_depth_safety_mult": 2.1,
		"poly_book_walk_levels": 4,
		"max_walk_price_sacrifice": 0.025,
		"cash_balance_safety_ratio": 0.85,
		"max_resting_poly_leverage": 1.0,
		"quote_size_buckets": [50, 12, 6, 25]
	}`
	cfg, err := ApplyConfigRows(DefaultConfig(), []persistententity.ConfigStrategyMarker{
		{
			Status:      1,
			ConfigKey:   KeyDynamicSizingConfig,
			ConfigValue: decimal.Zero,
			ValueType:   "JSON",
			ConfigText:  &jsonText,
		},
	})
	if err != nil {
		t.Fatalf("ApplyConfigRows failed: %v", err)
	}
	if !cfg.DynamicSizing.Enabled {
		t.Fatalf("expected DynamicSizing.Enabled=true from JSON")
	}
	if len(cfg.DynamicSizing.QuoteSizeBuckets) != 4 || cfg.DynamicSizing.QuoteSizeBuckets[0] != 6 || cfg.DynamicSizing.QuoteSizeBuckets[3] != 50 {
		t.Fatalf("expected sorted buckets [6 12 25 50], got %v", cfg.DynamicSizing.QuoteSizeBuckets)
	}
	if cfg.DynamicSizing.PreDepthSafetyMult != 3.2 || cfg.DynamicSizing.LiveDepthSafetyMult != 4.5 || cfg.DynamicSizing.UrgentDepthSafetyMult != 2.1 {
		t.Fatalf("unexpected depth multipliers: %+v", cfg.DynamicSizing)
	}
	if cfg.DynamicSizing.PolyBookWalkLevels != 4 || cfg.DynamicSizing.MaxWalkPriceSacrifice != 0.025 {
		t.Fatalf("unexpected walk config: %+v", cfg.DynamicSizing)
	}
	if cfg.DynamicSizing.SimSXWalletUSDC != 800 || cfg.DynamicSizing.SimPolyWalletUSDC != 600 {
		t.Fatalf("unexpected sim wallets: sx=%.2f poly=%.2f", cfg.DynamicSizing.SimSXWalletUSDC, cfg.DynamicSizing.SimPolyWalletUSDC)
	}
	// 省略字段应沿用 DefaultConfig
	if cfg.DynamicSizing.SizeUpCooldownMs != 12000 || cfg.DynamicSizing.HoldDepthUSDCRatio != 0.70 {
		t.Fatalf("omitted fields should keep defaults, got cooldown=%d holdRatio=%.2f", cfg.DynamicSizing.SizeUpCooldownMs, cfg.DynamicSizing.HoldDepthUSDCRatio)
	}

	// JSON 省略 enabled 时回退使用 config_value >= 0.5
	noEnabledJSON := `{"sim_sx_wallet_usdc": 300}`
	cfg2, err := ApplyConfigRows(DefaultConfig(), []persistententity.ConfigStrategyMarker{
		{
			Status:      1,
			ConfigKey:   KeyDynamicSizingConfig,
			ConfigValue: decimal.NewFromInt(1),
			ValueType:   "JSON",
			ConfigText:  &noEnabledJSON,
		},
	})
	if err != nil || !cfg2.DynamicSizing.Enabled || cfg2.DynamicSizing.SimSXWalletUSDC != 300 {
		t.Fatalf("expected fallback enabled=true & sim_sx=300, got err=%v cfg=%+v", err, cfg2.DynamicSizing)
	}

	// status=0 忽略该行
	cfgDisabled, err := ApplyConfigRows(DefaultConfig(), []persistententity.ConfigStrategyMarker{
		{
			Status:      0,
			ConfigKey:   KeyDynamicSizingConfig,
			ConfigValue: decimal.NewFromInt(1),
			ValueType:   "JSON",
			ConfigText:  &jsonText,
		},
	})
	if err != nil || cfgDisabled.DynamicSizing.Enabled {
		t.Fatalf("expected status=0 ignored, got err=%v enabled=%v", err, cfgDisabled.DynamicSizing.Enabled)
	}

	// 未知字段名严格报错（防止数据库拼错 key 无声失效）
	typoJSON := `{"enabled": true, "sim_sx_walet_typo": 999}`
	if _, err := ApplyConfigRows(DefaultConfig(), []persistententity.ConfigStrategyMarker{
		{
			Status:     1,
			ConfigKey:  KeyDynamicSizingConfig,
			ValueType:  "JSON",
			ConfigText: &typoJSON,
		},
	}); err == nil {
		t.Fatalf("expected error on unknown JSON field")
	}
}

// TestDynamicSizing_SimMode_DoesNotFreezeOnLiveExposureCapOrDustRemainder 回归验证：
// 1. 库里保留实盘 max_market/total_exposure_usdc=100 时，模拟盘不受累计成交敞口卡死；
// 2. 模拟盘部分成交留 <$1 残余被摘除虚拟簿时，不遗留僵尸 RestingSX，也不锁死 slot_already_reserved。
func TestDynamicSizing_SimMode_DoesNotFreezeOnLiveExposureCapOrDustRemainder(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.SimOrdersEnabled = true
	cfg.MaxMarketExposureUSDC = 100 // 模拟真实 DB 里的实盘风控值
	cfg.MaxTotalExposureUSDC = 100
	cfg.DynamicSizing.Enabled = true
	cfg.DynamicSizing.SimSXWalletUSDC = 500
	cfg.DynamicSizing.SimPolyWalletUSDC = 500
	cfg.DynamicSizing.PreMaxQuoteShares = 60
	cfg.DynamicSizing.PreMaxSXStakeUSDC = 60
	cfg.DynamicSizing.PreMaxPolyHedgeUSDC = 60
	cfg.DynamicSizing.QuoteSizeBuckets = []float64{6, 10, 15, 25, 40, 60}

	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.SetSimHedgeAsync(false)
	pair := samplePair(now, false)
	eng.SetPairs(ctx, []QuotePair{pair})

	book := func(ts time.Time) PolyBookSnapshot {
		return PolyBookSnapshot{
			TokenID:   pair.PolyNoTokenID,
			BestBid:   0.49,
			BestBidSz: 300,
			BestAsk:   0.50,
			BestAskSz: 300,
			Asks:      []dynamicsizing.PriceLevel{{Price: 0.50, Size: 300}},
			UpdatedAt: ts,
		}
	}

	// 连跑 5 轮（每轮 ~60 份 ≈ $57 双边名义，累计 > $280 远超 max_total_exposure_usdc=100）
	for round := 0; round < 5; round++ {
		ts := now.Add(time.Duration(round*10) * time.Second)
		eng.OnPolyBookUpdate(ctx, book(ts), ts)

		eng.mu.Lock()
		q := eng.activeQuotes[quoteSlotKey{MarketHash: pair.SXMarketHash, BuyYes: true}]
		eng.mu.Unlock()
		if q == nil {
			t.Fatalf("round %d: sim stopped quoting (frozen by exposure or zombie slot), ledger=%+v", round, eng.DynamicLedgerSnapshot())
		}
		// 第 0 轮故意部分成交留 0.8 份 (<$1) 残渣，检验不会泄漏僵尸 RestingSX！
		fillSz := q.Shares
		if round == 0 {
			fillSz = q.Shares - 0.8
		}
		if _, err := eng.SimulateFill(ctx, pair.SXMarketHash, true, fillSz, ts.Add(time.Second)); err != nil {
			t.Fatalf("round %d SimulateFill err: %v", round, err)
		}
		ls := eng.DynamicLedgerSnapshot()
		if ls.RestingSX > 1e-6 || ls.PendingHedgeSX > 1e-6 || ls.SettledTotalExposure > 1e-6 {
			t.Fatalf("round %d: expected clean recycled sim ledger after settle, got %+v", round, ls)
		}
	}
}

// TestDynamicSizing_ConcurrentPartialFills_IncrementalPendingHedge 回归验证：
// 同一笔挂单未结算前收到 OnOrderUpdate 或第二笔部分成交，PendingHedge 严格累加、绝不被覆盖清零。
func TestDynamicSizing_ConcurrentPartialFills_IncrementalPendingHedge(t *testing.T) {
	l := dynamicsizing.NewReservationLedger(200, 200, 0.85, 1.0, 200, 200)
	if ok, r := l.TryReservePlace("s1", "m1", 30.0, 30.0); !ok {
		t.Fatalf("reserve failed: %s", r)
	}
	l.PromotePlaceToResting("s1", "ord-1")
	osm := dynamicsizing.NewOrderStateMachine("ord-1", 0.50, 0, 30.0)

	// Fill 1 ($6) 开始对冲
	_, c1 := osm.OnFill("f1", 6.0, 12.0)
	l.SyncOrderConservation("ord-1", c1, 6.0)

	// Fill 1 尚未完成对冲时收到 OnOrderUpdate(rem=24) -> delta=0，PendingHedgeSX 必须仍为 6！
	cUpd := osm.OnOrderUpdate(24.0)
	l.SyncOrderConservation("ord-1", cUpd, 0)
	if got := l.Snapshot().PendingHedgeSX; math.Abs(got-6.0) > 1e-6 {
		t.Fatalf("OnOrderUpdate wiped PendingHedgeSX! want 6.0 got %.4f", got)
	}

	// Fill 1 尚未完成对冲时又收到 Fill 2 ($8) -> PendingHedgeSX 必须累加至 14！
	_, c2 := osm.OnFill("f2", 8.0, 16.0)
	l.SyncOrderConservation("ord-1", c2, 8.0)
	if got := l.Snapshot().PendingHedgeSX; math.Abs(got-14.0) > 1e-6 {
		t.Fatalf("second concurrent fill overwrote PendingHedgeSX! want 14.0 got %.4f", got)
	}

	// 依次结算两笔对冲
	l.RecordSettledHedge("ord-1", "m1", 6.0, 12.0)
	if got := l.Snapshot().PendingHedgeSX; math.Abs(got-8.0) > 1e-6 {
		t.Fatalf("after settle f1 want PendingHedgeSX=8.0 got %.4f", got)
	}
	l.RecordSettledHedge("ord-1", "m1", 8.0, 16.0)
	if got := l.Snapshot().PendingHedgeSX; got > 1e-6 {
		t.Fatalf("after settle f2 want PendingHedgeSX=0 got %.4f", got)
	}
}

// TestDynamicSizing_Live_AmbiguousTimeoutFreezes_AndMultiShotOrders 回归验证：
// 1. 实盘首枪遇到 context.DeadlineExceeded（无 orderID）标为 IntentUnknown，绝不盲发第二枪双买；
// 2. 实盘两枪补齐（20+40）时 orders 表独立落库两行 Poly 记录（保留两枪真实 orderID）。
func TestDynamicSizing_Live_AmbiguousTimeoutFreezes_AndMultiShotOrders(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	pair := samplePair(now, false)

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.SimOrdersEnabled = false
	cfg.DynamicSizing.Enabled = true

	t.Run("ambiguous_timeout_freezes_second_shot", func(t *testing.T) {
		poly := &mockPolyClient{
			handler: func(callIdx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error) {
				return "", 0, 0, context.DeadlineExceeded
			},
		}
		hedger := NewHedger(poly, &mockRecorder{})
		tr, _ := dynamicsizing.NewHedgeTracker("")
		hedger.SetDynamicTracker(tr, nil, nil, nil)

		ev := SXFillEvent{
			FillID:                "fill_timeout_1",
			OrderID:               "sx_ord_timeout_1",
			MarketHash:            pair.SXMarketHash,
			IsBettingOutcomeOne:   true,
			IsMaker:               true,
			Status:                "MATCHED",
			StakeUSDC:             20.0 * 0.45,
			FillOdds:              0.45,
			NetShares:             20.0,
			AvgPrice:              0.45,
			ReceivedAt:            now,
			BoundPolyMaxSignPrice: 0.51,
		}
		hedger.HedgeFill(ctx, pair, ev, sampleLiveCreds().Poly, true, func(tokenID string) (PolyBookSnapshot, bool) {
			return PolyBookSnapshot{
				TokenID:   tokenID,
				BestBid:   0.49,
				BestBidSz: 100,
				BestAsk:   0.50,
				BestAskSz: 100,
				Asks:      []dynamicsizing.PriceLevel{{Price: 0.50, Size: 100}},
				UpdatedAt: now,
			}, true
		}, cfg, false, now)

		poly.mu.Lock()
		callCount := len(poly.calls)
		poly.mu.Unlock()
		if callCount != 1 {
			t.Fatalf("must NOT send second shot on ambiguous timeout, got %d calls", callCount)
		}
		def := tr.DeficitFor(sampleLiveCreds().Poly.ProxyAddress, pair.PolyNoTokenID)
		if def.DispatchableDeficitShares > 1e-6 {
			t.Fatalf("expected DispatchableDeficitShares=0 while IntentUnknown frozen, got %+v", def)
		}
	})

	t.Run("multi_shot_persists_separate_poly_order_rows", func(t *testing.T) {
		poly := &mockPolyClient{
			handler: func(callIdx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error) {
				if callIdx == 0 {
					return "poly_shot_A", 20.0, 0.50, nil
				}
				// 第二枪限价应为 retryAsk(0.50)+SecondLegMaxSlippage(0.03)=0.53，绝不能被第一枪压价覆盖
				if limitPrice < 0.529 {
					t.Errorf("expected chase limit >= 0.53, got %.4f", limitPrice)
				}
				return "poly_shot_B", shares, 0.52, nil
			},
		}
		rec := &mockRecorder{}
		hedger := NewHedger(poly, rec)
		tr, _ := dynamicsizing.NewHedgeTracker("")
		hedger.SetDynamicTracker(tr, nil, nil, nil)

		ev := SXFillEvent{
			FillID:                "fill_multi_1",
			OrderID:               "sx_ord_multi_1",
			MarketHash:            pair.SXMarketHash,
			IsBettingOutcomeOne:   true,
			IsMaker:               true,
			Status:                "MATCHED",
			StakeUSDC:             60.0 * 0.45,
			FillOdds:              0.45,
			NetShares:             60.0,
			AvgPrice:              0.45,
			ReceivedAt:            now,
			BoundPolyMaxSignPrice: 0.51,
		}
		out := hedger.HedgeFill(ctx, pair, ev, sampleLiveCreds().Poly, true, func(tokenID string) (PolyBookSnapshot, bool) {
			return PolyBookSnapshot{
				TokenID:   tokenID,
				BestBid:   0.49,
				BestBidSz: 100,
				BestAsk:   0.50,
				BestAskSz: 100,
				Asks:      []dynamicsizing.PriceLevel{{Price: 0.50, Size: 100}},
				UpdatedAt: now,
			}, true
		}, cfg, false, now)

		if !out.FullyHedged || len(out.PolyShots) != 2 {
			t.Fatalf("expected FullyHedged=true with 2 PolyShots, got %+v", out)
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if len(rec.rows) != 3 {
			t.Fatalf("expected 3 persisted order rows (1 SX + 2 Poly shots), got %d", len(rec.rows))
		}
		if rec.rows[1].PlatformOrderID != "poly_shot_A" || rec.rows[2].PlatformOrderID != "poly_shot_B" {
			t.Fatalf("expected both poly shot orderIDs persisted, got %q and %q", rec.rows[1].PlatformOrderID, rec.rows[2].PlatformOrderID)
		}
	})
}

// TestDynamicSizing_ToggleOffReleasesLedger 回归验证：热切换关闭 dynamic_sizing 时撤光挂单并完整释放台账占用。
func TestDynamicSizing_ToggleOffReleasesLedger(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.SimOrdersEnabled = true
	cfg.DynamicSizing.Enabled = true
	cfg.DynamicSizing.SimSXWalletUSDC = 500
	cfg.DynamicSizing.SimPolyWalletUSDC = 500

	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	pair := samplePair(now, false)
	eng.SetPairs(ctx, []QuotePair{pair})
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID:   pair.PolyNoTokenID,
		BestBid:   0.49,
		BestBidSz: 200,
		BestAsk:   0.50,
		BestAskSz: 200,
		Asks:      []dynamicsizing.PriceLevel{{Price: 0.50, Size: 200}},
		UpdatedAt: now,
	}, now)

	if eng.DynamicLedgerSnapshot().RestingSX <= 0 {
		t.Fatalf("expected RestingSX > 0 before toggle off")
	}

	// 热关 dynamic_sizing -> 必须把旧挂单在 dynLedger 中的预留彻底释放
	cfgOff := cfg
	cfgOff.DynamicSizing.Enabled = false
	eng.UpdateConfig(ctx, cfgOff)

	ls := eng.DynamicLedgerSnapshot()
	if ls.TotalSXReservedUSDC > 1e-6 || ls.RawPolyReservedUSDC > 1e-6 {
		t.Fatalf("expected ledger fully released after toggling dynamic_sizing off, got %+v", ls)
	}
}

// TestDynamicSizing_PostOnlyClampAndDiagnostics 验证：
// 1) SXBestAsk 低于理论安全挂价时自动贴卖一下移 1 tick 钳位挂单（不再拒挂）；
// 2) DiagnosticSnapshot 准确输出 clamped_quotes、min_sx_ask_gap、bucket_dist 与 unquoted_reasons；
// 3) 随后 SXBestAsk 再下探 1 tick 命中挂单，模拟成交 + 对冲闭环成功。
func TestDynamicSizing_PostOnlyClampAndDiagnostics(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.SimOrdersEnabled = true
	cfg.PreTargetMargin = 0.03
	cfg.DynamicSizing.Enabled = true
	cfg.DynamicSizing.SimSXWalletUSDC = 3000
	cfg.DynamicSizing.SimPolyWalletUSDC = 3000
	cfg.DynamicSizing.PreMaxQuoteShares = 40
	cfg.DynamicSizing.PreMaxSXStakeUSDC = 40
	cfg.DynamicSizing.PreMaxPolyHedgeUSDC = 40

	rec := &mockRecorder{}
	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, rec), cfg)
	pair := samplePair(now, false)
	eng.SetPairs(ctx, []QuotePair{pair})

	// 先推 SX 公共盘口：YES 卖一 = 0.68（低于 Poly 0.25 反算的安全价 ~0.70）
	eng.OnSXPublicBookUpdate(ctx, pair.SXMarketHash, 0.68, 100, 0.80, 100, now)
	// 再推 Poly NO 卖盘 = 0.25（对应 SX BuyYes 槽位）
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID:   pair.PolyNoTokenID,
		BestBid:   0.24,
		BestBidSz: 500,
		BestAsk:   0.25,
		BestAskSz: 500,
		Asks:      []dynamicsizing.PriceLevel{{Price: 0.25, Size: 500}},
		UpdatedAt: now,
	}, now)

	q, ok := eng.ActiveQuoteFor(pair.SXMarketHash, true)
	if !ok {
		t.Fatalf("expected clamped active quote on BuyYes slot")
	}
	if !q.PostOnlyClamped || math.Abs(q.Price-0.6775) > 1e-9 {
		t.Fatalf("expected PostOnlyClamped at 0.6775, got %+v", q)
	}

	diag := eng.DiagnosticSnapshot(now)
	if diag.ActivePre != 1 || diag.ClampedQuotes != 1 || math.Abs(diag.MinSXAskGap-0.0025) > 1e-6 {
		t.Fatalf("unexpected diagnostics: %+v", diag)
	}
	if diag.BucketDist == "" || diag.UnquotedReasons == "" {
		t.Fatalf("expected non-empty bucket_dist and unquoted_reasons, got %+v", diag)
	}

	// SX 卖一下探 1 tick 至 0.6775 -> 触发模拟成交 + Poly 对冲闭环
	eng.OnSXPublicBookUpdate(ctx, pair.SXMarketHash, 0.6775, 100, 0.80, 100, now.Add(time.Second))
	if eng.Stat().SimOrderCount != 1 {
		t.Fatalf("expected 1 sim fill after SX ask touched clamped bid 0.6775, got %+v", eng.Stat())
	}
	ls := eng.DynamicLedgerSnapshot()
	if ls.PendingHedgeSX > 1e-6 || ls.PendingHedgePoly > 1e-6 || ls.RestingSX > 1e-6 {
		t.Fatalf("expected ledger clean after full sim fill+hedge, got %+v", ls)
	}
}

type captureOrderRecorder struct {
	mu   sync.Mutex
	rows []*persistententity.ArbBinaryOrder
}

func (c *captureOrderRecorder) RecordOrders(_ context.Context, rows []*persistententity.ArbBinaryOrder) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows = append(c.rows, rows...)
	return nil
}

func TestHedgerDynamic_TwoShotNoFillPreservesLimitPriceAndErrMsg(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	rec := &captureOrderRecorder{}
	hedger := NewHedger(nil, rec)
	hedger.SetSimDelayWait(func(ctx context.Context, d time.Duration) {})

	cfg := DefaultConfig()
	cfg.DynamicSizing.Enabled = true
	cfg.DynamicSizing.SecondLegMaxSlippage = 0.02
	cfg.DynamicSizing.SecondLegMaxLossUSDC = 5.0

	pair := QuotePair{
		MapKey:          "v1|意甲|test-laz-ata",
		SXMarketHash:    "0xsx_shot_test",
		PolyConditionID: "7421669",
		PolyYesTokenID:  "tok_yes",
		PolyNoTokenID:   "tok_no",
		StrategyType:    "BINARY_YES_NO",
	}
	fill := SXFillEvent{
		FillID:                "fill_two_shot_1",
		OrderID:               "sim_sx_1",
		ClientOrderID:         "mk_1",
		MarketHash:            pair.SXMarketHash,
		IsBettingOutcomeOne:   true,
		NetShares:             4.965,
		StakeUSDC:             1.415,
		AvgPrice:              0.285,
		BoundPolyMaxSignPrice: 0.70,
	}
	// 最新 Poly NO 卖一已跳涨到 0.73（> 绑定限价 0.70），导致第 1 枪 NO_FILL，第 2 枪在 0.73 追平
	slippedBook := PolyBookSnapshot{
		TokenID:   pair.PolyNoTokenID,
		BestBid:   0.71,
		BestAsk:   0.73,
		BestAskSz: 50,
		Asks:      []dynamicsizing.PriceLevel{{Price: 0.73, Size: 50}},
		UpdatedAt: now,
	}

	out := hedger.HedgeFill(
		ctx, pair, fill,
		httpentity.PolymarketAccount{}, false,
		func(tokenID string) (PolyBookSnapshot, bool) { return slippedBook, true },
		cfg, true, now,
	)
	if !out.FullyHedged {
		t.Fatalf("expected second shot to complete hedge, got %+v", out)
	}
	if len(rec.rows) != 3 {
		t.Fatalf("expected 3 order rows (SX + shot1 NO_FILL + shot2 FILLED), got %d", len(rec.rows))
	}

	shot1Row := rec.rows[1]
	shot2Row := rec.rows[2]
	if shot1Row.Status != "NO_FILL" {
		t.Fatalf("expected shot1 NO_FILL, got %s", shot1Row.Status)
	}
	if px1, _ := shot1Row.Price.Float64(); math.Abs(px1-0.70) > 1e-6 {
		t.Fatalf("expected shot1 Price=0.70 (limit price), got %.6f", px1)
	}
	if tpx1, _ := shot1Row.TradePrice.Float64(); tpx1 != 0 {
		t.Fatalf("expected shot1 TradePrice=0, got %.6f", tpx1)
	}
	if !strings.Contains(shot1Row.ErrMsg, "sim_fak1_slipped_ask_0.7300_gt_limit_0.7000") {
		t.Fatalf("expected shot1 ErrMsg to preserve slip reason, got %q", shot1Row.ErrMsg)
	}

	if shot2Row.Status != "FILLED" {
		t.Fatalf("expected shot2 FILLED, got %s", shot2Row.Status)
	}
	if px2, _ := shot2Row.Price.Float64(); math.Abs(px2-0.75) > 1e-6 {
		t.Fatalf("expected shot2 Price=0.75 (chase limit), got %.6f", px2)
	}
	if tpx2, _ := shot2Row.TradePrice.Float64(); math.Abs(tpx2-0.73) > 1e-6 {
		t.Fatalf("expected shot2 TradePrice=0.73 (actual fill price), got %.6f", tpx2)
	}
	if shot2Row.ErrMsg != "" {
		t.Fatalf("expected shot2 ErrMsg empty on full fill, got %q", shot2Row.ErrMsg)
	}
}
