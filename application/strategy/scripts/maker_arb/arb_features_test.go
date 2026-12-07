package makerarb

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestPolyFeeCacheZeroAndScaledAndFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("token_id") {
		case "tok_zero":
			_, _ = w.Write([]byte(`{"base_fee":0}`))
		case "tok_1000":
			_, _ = w.Write([]byte(`{"base_fee":1000}`))
		case "tok_500":
			_, _ = w.Write([]byte(`{"base_fee":500}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cache := NewPolyFeeCache()
	cache.baseURL = srv.URL
	fetched, errs := cache.RefreshTokens(ctx, []string{"tok_zero", "tok_1000", "tok_500", "tok_err"}, nil, AccountCreds{}.Poly, false)
	if fetched != 3 || errs != 1 {
		t.Fatalf("expected fetched=3 errs=1, got fetched=%d errs=%d", fetched, errs)
	}
	if got := cache.EffectiveCoef("tok_zero", 0.05, now); got != 0 {
		t.Fatalf("expected 0 fee coef for base_fee=0, got %.6f", got)
	}
	if got := cache.EffectiveCoef("tok_1000", 0.05, now); math.Abs(got-0.05) > 1e-9 {
		t.Fatalf("expected 0.05 fee coef for base_fee=1000, got %.6f", got)
	}
	if got := cache.EffectiveCoef("tok_500", 0.05, now); math.Abs(got-0.025) > 1e-9 {
		t.Fatalf("expected 0.025 fee coef for base_fee=500, got %.6f", got)
	}
	if got := cache.EffectiveCoef("tok_err", 0.05, now); math.Abs(got-0.05) > 1e-9 {
		t.Fatalf("expected fail-safe fallback 0.05 for uncached/failed token, got %.6f", got)
	}

	// 验证零费率 token 注入 Engine 后，SX 挂单价确实高于 5% 费率默认挂价（竞争力提升 ~0.0125）
	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = true
	cfg.DynamicSizing.Enabled = false
	pair := samplePair(now, false)
	engNoCache := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	engNoCache.SetPairs(ctx, []QuotePair{pair})
	engNoCache.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.49, BestBidSz: 500, BestAsk: 0.50, BestAskSz: 500, UpdatedAt: now,
	}, now)
	qDefault, ok1 := engNoCache.ActiveQuoteFor("0xsx_lal", true)

	engZeroFee := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	zeroCache := NewPolyFeeCache()
	zeroCache.Set("poly_no_bos", 0, now)
	engZeroFee.SetFeeCache(zeroCache)
	engZeroFee.SetPairs(ctx, []QuotePair{pair})
	engZeroFee.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.49, BestBidSz: 500, BestAsk: 0.50, BestAskSz: 500, UpdatedAt: now,
	}, now)
	qZero, ok2 := engZeroFee.ActiveQuoteFor("0xsx_lal", true)
	if !ok1 || !ok2 {
		t.Fatalf("expected both quotes active, ok1=%v ok2=%v", ok1, ok2)
	}
	if qZero.Price <= qDefault.Price+0.009 {
		t.Fatalf("expected zero-fee SX bid strictly higher by ~0.0125, default=%.4f zero=%.4f", qDefault.Price, qZero.Price)
	}
}

func TestLiveToxicFlowGuards(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	// 1. 滚球延迟隔离：赛前允许 1s 延迟，进入滚球后 LiveMaxPolyDelaySec=0 立即撤单
	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = true
	cfg.MaxPolyDelaySec = 1
	cfg.LiveMaxPolyDelaySec = 0

	pair := samplePair(now, false) // 赛前 30 分钟
	pair.PolyDelaySec = 1
	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.SetPairs(ctx, []QuotePair{pair})
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.49, BestBidSz: 500, BestAsk: 0.50, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if _, ok := eng.ActiveQuoteFor("0xsx_lal", true); !ok {
		t.Fatalf("pre-game 1s delay market should be allowed")
	}
	// 开赛瞬间进入滚球，TickWatchdog 必须立刻撤单
	liveTime := pair.EventStartTime.Add(5 * time.Second)
	eng.TouchPolyFeed([]string{"poly_no_bos"}, liveTime)
	eng.TickWatchdog(ctx, liveTime)
	if _, ok := eng.ActiveQuoteFor("0xsx_lal", true); ok {
		t.Fatalf("live 1s delay market must be cancelled when live_max_poly_delay_sec=0")
	}

	// 2. 滚球极端价格防爆赔（<0.08 或 >0.92 拒绝挂单）
	livePair := samplePair(now, true)
	livePair.PolyDelaySec = 0
	livePair.EventEndTime = now.Add(60 * time.Minute)
	livePair.HasEventEnd = true
	eng2 := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng2.SetPairs(ctx, []QuotePair{livePair})
	eng2.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.04, BestBidSz: 5000, BestAsk: 0.05, BestAskSz: 5000, UpdatedAt: now,
	}, now)
	if _, ok := eng2.ActiveQuoteFor("0xsx_lal", true); ok {
		t.Fatalf("live extreme low price 0.05 must be rejected")
	}

	// 3. 滚球正常价格可挂单，随后 5 秒内 Poly 急跳 >=3% 触发 0 延迟急撤 + 冷静期（实盘）
	liveCfg := cfg
	liveCfg.SimOrdersEnabled = false
	engLive := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), liveCfg)
	engLive.UpdateCreds(sampleLiveCreds())
	engLive.SetPairs(ctx, []QuotePair{livePair})
	engLive.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.44, BestBidSz: 500, BestAsk: 0.45, BestAskSz: 500, UpdatedAt: now.Add(10 * time.Second),
	}, now.Add(10*time.Second))
	if _, ok := engLive.ActiveQuoteFor("0xsx_lal", true); !ok {
		t.Fatalf("normal live price 0.45 should quote")
	}
	engLive.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.48, BestBidSz: 500, BestAsk: 0.49, BestAskSz: 500, UpdatedAt: now.Add(12 * time.Second),
	}, now.Add(12*time.Second))
	if _, ok := engLive.ActiveQuoteFor("0xsx_lal", true); ok {
		t.Fatalf("live >=3%% jump within 5s must urgent-cancel quote and cool down")
	}
	// 回归验证：冷静期内继续收到高频 tick 绝不无限续期冷静期，且跳价计数只增 1 次
	engLive.mu.Lock()
	firstCooldownUntil := engLive.marketCooldownUntil[livePair.MapKey]
	engLive.mu.Unlock()
	for i := 1; i <= 10; i++ {
		ts := now.Add(time.Duration(12+i) * time.Second)
		engLive.OnPolyBookUpdate(ctx, PolyBookSnapshot{
			TokenID: "poly_no_bos", BestBid: 0.48, BestBidSz: 500, BestAsk: 0.49, BestAskSz: 500, UpdatedAt: ts,
		}, ts)
	}
	engLive.mu.Lock()
	afterCooldownUntil := engLive.marketCooldownUntil[livePair.MapKey]
	engLive.mu.Unlock()
	if !afterCooldownUntil.Equal(firstCooldownUntil) || engLive.livePolyJumpCount.Load() != 1 {
		t.Fatalf("cooldown must not extend infinitely during cooldown window: first=%v after=%v count=%d",
			firstCooldownUntil, afterCooldownUntil, engLive.livePolyJumpCount.Load())
	}
	// 冷静期结束后行情平稳应恢复正常挂单
	resumeTs := firstCooldownUntil.Add(time.Second)
	engLive.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.48, BestBidSz: 500, BestAsk: 0.49, BestAskSz: 500, UpdatedAt: resumeTs,
	}, resumeTs)
	if _, ok := engLive.ActiveQuoteFor("0xsx_lal", true); !ok {
		t.Fatalf("live market should resume quoting cleanly once cooldown expires")
	}

	// 模拟盘：跳价急撤后无需等冷静期即可重新挂单（实盘仍受 market_in_cooldown 约束）
	engSim := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	engSim.SetPairs(ctx, []QuotePair{livePair})
	engSim.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.44, BestBidSz: 500, BestAsk: 0.45, BestAskSz: 500, UpdatedAt: now,
	}, now)
	engSim.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.48, BestBidSz: 500, BestAsk: 0.49, BestAskSz: 500, UpdatedAt: now.Add(12 * time.Second),
	}, now.Add(12*time.Second))
	engSim.mu.Lock()
	if until, ok := engSim.marketCooldownUntil[livePair.MapKey]; ok && until.After(now) {
		t.Fatalf("sim must not use market_in_cooldown on poly jump, until=%v", until)
	}
	engSim.mu.Unlock()
	if _, ok := engSim.ActiveQuoteFor("0xsx_lal", true); !ok {
		t.Fatalf("sim must re-quote immediately without live_jump_cooldown_sec (same or next tick)")
	}

	// 4. 滚球 SX 卖一 5 秒内急跌 >=3%（聪明钱扫 SX）-> 立刻 0 延迟急撤
	eng3 := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng3.SetPairs(ctx, []QuotePair{livePair})
	eng3.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.44, BestBidSz: 500, BestAsk: 0.45, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if _, ok := eng3.ActiveQuoteFor("0xsx_lal", true); !ok {
		t.Fatalf("expected active quote before SX drop")
	}
	eng3.OnSXPublicBookUpdate(ctx, "0xsx_lal", 0.56, 100, 0.90, 100, now.Add(time.Second))
	eng3.OnSXPublicBookUpdate(ctx, "0xsx_lal", 0.52, 100, 0.90, 100, now.Add(2*time.Second))
	if _, ok := eng3.ActiveQuoteFor("0xsx_lal", true); ok {
		t.Fatalf("live SX rapid drop >=3%% must urgent-cancel quote")
	}

	// 5. 终场前 5 分钟防毒流保护
	eng4 := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng4.SetPairs(ctx, []QuotePair{livePair})
	eng4.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.44, BestBidSz: 500, BestAsk: 0.45, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if _, ok := eng4.ActiveQuoteFor("0xsx_lal", true); !ok {
		t.Fatalf("expected active quote well before end")
	}
	nearEnd := livePair.EventEndTime.Add(-3 * time.Minute)
	eng4.TouchPolyFeed([]string{"poly_no_bos"}, nearEnd)
	eng4.TickWatchdog(ctx, nearEnd)
	if _, ok := eng4.ActiveQuoteFor("0xsx_lal", true); ok {
		t.Fatalf("expected quote cancelled inside live_end_guard_minutes window")
	}
}

func TestDeterministicStrategiesPairingAndThreeLegExecution(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	startStr := now.Add(60 * time.Minute).Format(time.RFC3339)
	mk := "v1|英超|epl-ars-che-2026-12-06"
	fixtures := map[uint]persistententity.Market{
		1: {ID: 1, Platform: appcommon.PlatformSxbet, MapVerified: 1, MapKey: strPtr(mk), Category: strPtr("Sports"), SubCategory: strPtr("Football"), EventStartTime: strPtr(startStr)},
		2: {ID: 2, Platform: appcommon.PlatformPolymarket, MapVerified: 1, MapKey: strPtr(mk), Category: strPtr("Sports"), SubCategory: strPtr("Football"), EventStartTime: strPtr(startStr)},
	}

	outcomes := []persistententity.MarketOutcome{
		// Poly 1X2 三路（主胜 Arsenal / 平局 Draw / 客胜 Chelsea）
		{ID: 101, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("英超"), OutcomeType: "moneyline", MapKey: strPtr(mk), PlatformMarketOutcomeID: "poly_cond_ars", MarketName: strPtr("Arsenal vs Chelsea"), OutcomeName: strPtr("Will Arsenal win on 2026-12-06?"), Slug: strPtr("epl-ars-che-2026-12-06-ars"), YesTokenID: "p_ars_yes", NoTokenID: "p_ars_no", Config: strPtr(`{"negRisk":true,"secondsDelay":0}`)},
		{ID: 102, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("英超"), OutcomeType: "moneyline", MapKey: strPtr(mk), PlatformMarketOutcomeID: "poly_cond_draw", MarketName: strPtr("Arsenal vs Chelsea"), OutcomeName: strPtr("Will Arsenal vs. Chelsea end in a draw?"), Slug: strPtr("epl-ars-che-2026-12-06-draw"), YesTokenID: "p_draw_yes", NoTokenID: "p_draw_no", Config: strPtr(`{"negRisk":true,"secondsDelay":0}`)},
		{ID: 103, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("英超"), OutcomeType: "moneyline", MapKey: strPtr(mk), PlatformMarketOutcomeID: "poly_cond_che", MarketName: strPtr("Arsenal vs Chelsea"), OutcomeName: strPtr("Will Chelsea win on 2026-12-06?"), Slug: strPtr("epl-ars-che-2026-12-06-che"), YesTokenID: "p_che_yes", NoTokenID: "p_che_no", Config: strPtr(`{"negRisk":true,"secondsDelay":0}`)},
		// SX 1X2 Arsenal
		{ID: 201, MarketRowID: 1, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("英超"), OutcomeType: "moneyline", MapKey: strPtr(mk), PlatformMarketOutcomeID: "sx_1x2_ars", MarketName: strPtr("Arsenal vs Chelsea"), OutcomeName: strPtr("Arsenal vs Not Arsenal [1X2]"), Slug: strPtr("l90000101"), Config: strPtr(`{"yes_label":"Arsenal","no_label":"Not Arsenal"}`)},
		// SX ±0.5 让分（应触发 §5.3 两腿 + 三腿 YES + 三腿 NO 对偶）
		{ID: 202, MarketRowID: 1, Platform: appcommon.PlatformSxbet, OutcomeType: "handicap", PlatformMarketOutcomeID: "sx_sp_ars_m05", OutcomeName: strPtr("Arsenal -0.5 vs Chelsea +0.5 [Spread line=-0.5]"), Config: strPtr(`{"yes_label":"Arsenal -0.5","no_label":"Chelsea +0.5"}`)},
		// SX & Poly -1.5 半分让分（应触发 HANDICAP_HALF_YES_NO）
		{ID: 203, MarketRowID: 1, Platform: appcommon.PlatformSxbet, OutcomeType: "handicap", PlatformMarketOutcomeID: "sx_sp_ars_m15", OutcomeName: strPtr("Arsenal -1.5 vs Chelsea +1.5 [Spread line=-1.5]"), Config: strPtr(`{"yes_label":"Arsenal -1.5","no_label":"Chelsea +1.5"}`)},
		{ID: 104, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, OutcomeType: "handicap", PlatformMarketOutcomeID: "poly_cond_sp15", OutcomeName: strPtr("Spread: Arsenal (-1.5)"), Slug: strPtr("epl-ars-che-spread-home-1pt5"), YesTokenID: "p_sp15_yes", NoTokenID: "p_sp15_no", Config: strPtr(`{"negRisk":false,"secondsDelay":0}`)},
		// SX & Poly 整数让分 -1.0（必须被拒绝，防走盘风险！）
		{ID: 204, MarketRowID: 1, Platform: appcommon.PlatformSxbet, OutcomeType: "handicap", PlatformMarketOutcomeID: "sx_sp_int1", OutcomeName: strPtr("Arsenal -1 vs Chelsea +1 [Spread line=-1]"), Config: strPtr(`{"yes_label":"Arsenal -1","no_label":"Chelsea +1"}`)},
		{ID: 105, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, OutcomeType: "handicap", PlatformMarketOutcomeID: "poly_cond_sp1", OutcomeName: strPtr("Spread: Arsenal (-1)"), YesTokenID: "p_sp1_yes", NoTokenID: "p_sp1_no", Config: strPtr(`{"negRisk":false,"secondsDelay":0}`)},
		// SX & Poly 2.5 半分大小球（应触发 TOTAL_HALF_YES_NO）
		{ID: 205, MarketRowID: 1, Platform: appcommon.PlatformSxbet, OutcomeType: "total", PlatformMarketOutcomeID: "sx_tot_25", OutcomeName: strPtr("Over 2.5 vs Under 2.5 [Total line=2.5]"), Config: strPtr(`{"yes_label":"Over 2.5","no_label":"Under 2.5"}`)},
		{ID: 106, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, OutcomeType: "total", PlatformMarketOutcomeID: "poly_cond_tot25", OutcomeName: strPtr("Arsenal vs. Chelsea: O/U 2.5"), Slug: strPtr("epl-ars-che-total-2pt5"), YesTokenID: "p_tot25_yes", NoTokenID: "p_tot25_no", Config: strPtr(`{"negRisk":false,"secondsDelay":0}`)},
		// SX & Poly 整数大小球 2.0（必须被拒绝！）
		{ID: 206, MarketRowID: 1, Platform: appcommon.PlatformSxbet, OutcomeType: "total", PlatformMarketOutcomeID: "sx_tot_20", OutcomeName: strPtr("Over 2.0 vs Under 2.0 [Total line=2]"), Config: strPtr(`{"yes_label":"Over 2.0","no_label":"Under 2.0"}`)},
		{ID: 107, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, OutcomeType: "total", PlatformMarketOutcomeID: "poly_cond_tot20", OutcomeName: strPtr("Arsenal vs. Chelsea: O/U 2.0"), YesTokenID: "p_tot20_yes", NoTokenID: "p_tot20_no", Config: strPtr(`{"negRisk":false,"secondsDelay":0}`)},
	}

	cfg := DefaultConfig()
	cfg.MaxPolyDelaySec = 1
	pairs := BuildQuotePairs(fixtures, outcomes, cfg, now)

	byHash := map[string]QuotePair{}
	for _, p := range pairs {
		byHash[p.SXMarketHash] = p
	}
	if _, bad := byHash["sx_sp_int1"]; bad {
		t.Fatalf("integer handicap -1 MUST NOT be paired")
	}
	if _, bad := byHash["sx_tot_20"]; bad {
		t.Fatalf("integer total 2.0 MUST NOT be paired")
	}

	// 验证所有 8 种必然事件策略均已生成对应路径
	p1x2, ok := byHash["sx_1x2_ars"]
	if !ok || len(p1x2.YesHedgeRoutes) != 2 || len(p1x2.NoHedgeRoutes) != 2 {
		t.Fatalf("expected 1X2 pair with BINARY_YES_NO + ONE_X2_YES/NO_TRIPLE routes, got %+v", p1x2)
	}
	if p1x2.YesHedgeRoutes[1].StrategyType != persistententity.StrategyTypeOneX2YesTriple ||
		p1x2.NoHedgeRoutes[1].StrategyType != persistententity.StrategyTypeOneX2NoTriple {
		t.Fatalf("unexpected 1X2 triple routes: yes=%+v no=%+v", p1x2.YesHedgeRoutes, p1x2.NoHedgeRoutes)
	}

	pSp15, ok := byHash["sx_sp_ars_m15"]
	if !ok || pSp15.StrategyType != persistententity.StrategyTypeHandicapHalfYesNo {
		t.Fatalf("expected HANDICAP_HALF_YES_NO pair, got %+v", pSp15)
	}
	pTot25, ok := byHash["sx_tot_25"]
	if !ok || pTot25.StrategyType != persistententity.StrategyTypeTotalHalfYesNo {
		t.Fatalf("expected TOTAL_HALF_YES_NO pair, got %+v", pTot25)
	}
	pCross, ok := byHash["sx_sp_ars_m05"]
	if !ok || len(pCross.YesHedgeRoutes) != 2 || len(pCross.NoHedgeRoutes) != 2 {
		t.Fatalf("expected cross-market 1X2<->±0.5 pair with 2+2 routes, got %+v", pCross)
	}
	if pCross.YesHedgeRoutes[0].StrategyType != persistententity.StrategyTypeOneX2VsHalfSpread2Leg ||
		pCross.YesHedgeRoutes[1].StrategyType != persistententity.StrategyTypeOneX2VsHalfSpread3Leg ||
		pCross.NoHedgeRoutes[1].StrategyType != persistententity.StrategyTypeOneX2NoVsHalfSpread3Leg {
		t.Fatalf("unexpected §5.3 routes: yes=%+v no=%+v", pCross.YesHedgeRoutes, pCross.NoHedgeRoutes)
	}

	// 端到端测试：3 腿 NO 合成套利（ONE_X2_NO_VS_HALF_SPREAD_3LEG，赔付 2.0）报价 -> 成交 -> 双腿 Poly 并发对冲 -> 3 行 orders 落库 + 精确利润！
	cfg.SimOrdersEnabled = true
	cfg.DynamicSizing.Enabled = true
	cfg.DynamicSizing.QuoteSizeBuckets = []float64{10}
	cfg.DynamicSizing.SimSXWalletUSDC = 2000
	cfg.DynamicSizing.SimPolyWalletUSDC = 2000

	rec := &mockRecorder{}
	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, rec), cfg)
	zeroFees := NewPolyFeeCache()
	for _, tok := range pCross.AllPolyTokens() {
		zeroFees.Set(tok, 0, now)
	}
	eng.SetFeeCache(zeroFees)
	eng.SetPairs(ctx, []QuotePair{pCross})

	// 令 2 腿路线（Poly Arsenal YES）昂贵到无利可图（ask=0.95），同时 3 腿 NO 合成路线（Poly Draw NO 0.65 + Poly Chelsea NO 0.70 = 1.35 < 2.0）有利可图！
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "p_ars_yes", BestBid: 0.94, BestBidSz: 500, BestAsk: 0.95, BestAskSz: 500,
		Asks: []dynamicsizing.PriceLevel{{Price: 0.95, Size: 500}}, UpdatedAt: now,
	}, now)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "p_draw_no", BestBid: 0.64, BestBidSz: 500, BestAsk: 0.65, BestAskSz: 500,
		Asks: []dynamicsizing.PriceLevel{{Price: 0.65, Size: 500}}, UpdatedAt: now,
	}, now)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "p_che_no", BestBid: 0.69, BestBidSz: 500, BestAsk: 0.70, BestAskSz: 500,
		Asks: []dynamicsizing.PriceLevel{{Price: 0.70, Size: 500}}, UpdatedAt: now,
	}, now)

	qNo, ok := eng.ActiveQuoteFor("sx_sp_ars_m05", false)
	if !ok {
		t.Fatalf("expected active SX BuyNo quote via ONE_X2_NO_VS_HALF_SPREAD_3LEG")
	}
	if qNo.BoundRoute.StrategyType != persistententity.StrategyTypeOneX2NoVsHalfSpread3Leg {
		t.Fatalf("expected bound route ONE_X2_NO_VS_HALF_SPREAD_3LEG, got %+v", qNo.BoundRoute)
	}
	// SX BuyNo 成交 10 份 -> 并发吃 Poly Draw NO + Poly Chelsea NO，每份固定赔付 $2.00！
	out, err := eng.SimulateFill(ctx, "sx_sp_ars_m05", false, qNo.Shares, now.Add(time.Second))
	if err != nil {
		t.Fatalf("SimulateFill err: %v", err)
	}
	if !out.FullyHedged || out.LockedPnLUSDC <= 0 {
		t.Fatalf("expected profitable full 3-leg NO hedge (payout 2.0), got %+v", out)
	}
	if len(rec.rows) != 3 {
		t.Fatalf("expected 3 order rows (SX + 2 Poly legs), got %d", len(rec.rows))
	}
	for i, row := range rec.rows {
		if row.StrategyMode != persistententity.StrategyModeMakerArb {
			t.Fatalf("row %d expected strategy_mode=MAKER_ARB, got %q", i, row.StrategyMode)
		}
		if row.StrategyType != persistententity.StrategyTypeOneX2NoVsHalfSpread3Leg {
			t.Fatalf("row %d expected strategy_type=ONE_X2_NO_VS_HALF_SPREAD_3LEG, got %q", i, row.StrategyType)
		}
	}
}
