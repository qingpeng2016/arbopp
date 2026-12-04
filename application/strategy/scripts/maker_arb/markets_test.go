package makerarb

import (
	"testing"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func f64Ptr(v float64) *float64 { return &v }

func TestBuildQuotePairsFiltersAndMatching(t *testing.T) {
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	startSoon := now.Add(30 * time.Minute).Format(time.RFC3339)
	startTooFar := now.Add(6 * time.Hour).Format(time.RFC3339)

	mkNBA := "v1|NBA|nba-lal-bos-2026-12-04"
	mkSoccer := "v1|EPL|epl-ars-che-2026-12-04"
	mkTennis := "v1|ATP|atp-sin-alc-2026-12-04"
	mkFar := "v1|NBA|nba-mia-nyk-2026-12-05"

	fixtures := map[uint]persistententity.Market{
		// 1. NBA（Poly 0s 延迟，高成交额）
		1: {ID: 1, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), MapKey: &mkNBA, MapVerified: 1, EventStartTime: &startSoon, VolumeTotal: f64Ptr(50000)},
		2: {ID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), MapKey: &mkNBA, MapVerified: 1, EventStartTime: &startSoon, VolumeTotal: f64Ptr(80000)},
		// 2. 足球（Poly 1s 延迟）
		3: {ID: 3, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), MapKey: &mkSoccer, MapVerified: 1, EventStartTime: &startSoon, VolumeTotal: f64Ptr(30000)},
		4: {ID: 4, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), MapKey: &mkSoccer, MapVerified: 1, EventStartTime: &startSoon, VolumeTotal: f64Ptr(40000)},
		// 3. 网球（即使放行所有类目也应被结算黑名单拦截）
		5: {ID: 5, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Tennis"), MapKey: &mkTennis, MapVerified: 1, EventStartTime: &startSoon, VolumeTotal: f64Ptr(99999)},
		6: {ID: 6, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Tennis"), MapKey: &mkTennis, MapVerified: 1, EventStartTime: &startSoon, VolumeTotal: f64Ptr(99999)},
		// 4. 超过 pre_event_scan_minutes 的远期比赛
		7: {ID: 7, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), MapKey: &mkFar, MapVerified: 1, EventStartTime: &startTooFar, VolumeTotal: f64Ptr(99999)},
		8: {ID: 8, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), MapKey: &mkFar, MapVerified: 1, EventStartTime: &startTooFar, VolumeTotal: f64Ptr(99999)},
	}

	outcomes := []persistententity.MarketOutcome{
		// NBA 配对（贴合真实数据库字段：Competition/Slug/OutcomeName/MapKey）
		{ID: 101, MarketRowID: 1, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), Competition: strPtr("NBA"), MarketName: strPtr("Lakers vs. Celtics"), OutcomeName: strPtr("Lakers vs Celtics"), Slug: strPtr("l90000001"), MapKey: &mkNBA, PlatformMarketOutcomeID: "0xsx_nba", OutcomeType: "moneyline"},
		{ID: 102, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), Competition: strPtr("NBA"), MarketName: strPtr("Lakers vs. Celtics"), OutcomeName: strPtr("Lakers vs Celtics"), Slug: strPtr("nba-lal-bos-2026-12-04"), MapKey: &mkNBA, PlatformMarketOutcomeID: "0xpoly_nba", YesTokenID: "yes_nba", NoTokenID: "no_nba", OutcomeType: "moneyline", Config: strPtr(`{"negRisk":false,"secondsDelay":0}`)},
		// 足球配对（1s 延迟，含胜+平双盘口）
		{ID: 201, MarketRowID: 3, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("EPL"), MarketName: strPtr("Arsenal vs Chelsea"), OutcomeName: strPtr("Arsenal vs Not Arsenal [1X2]"), Slug: strPtr("l90000002"), MapKey: &mkSoccer, PlatformMarketOutcomeID: "0xsx_ars", OutcomeType: "moneyline"},
		{ID: 202, MarketRowID: 4, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("EPL"), MarketName: strPtr("Arsenal vs Chelsea"), OutcomeName: strPtr("Will Arsenal win on 2026-12-04?"), Slug: strPtr("epl-ars-che-2026-12-04-ars"), MapKey: &mkSoccer, PlatformMarketOutcomeID: "0xpoly_ars", YesTokenID: "yes_ars", NoTokenID: "no_ars", OutcomeType: "moneyline", Config: strPtr(`{"negRisk":true,"secondsDelay":1}`)},
		// 网球（即使数据齐全也必须被结算黑名单拦截）
		{ID: 301, MarketRowID: 5, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Tennis"), Competition: strPtr("ATP"), MarketName: strPtr("Sinner vs Alcaraz"), OutcomeName: strPtr("Sinner vs Alcaraz"), Slug: strPtr("l90000003"), MapKey: &mkTennis, PlatformMarketOutcomeID: "0xsx_ten", OutcomeType: "moneyline"},
		{ID: 302, MarketRowID: 6, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Tennis"), Competition: strPtr("ATP"), MarketName: strPtr("Sinner vs Alcaraz"), OutcomeName: strPtr("Sinner vs Alcaraz"), Slug: strPtr("atp-sin-alc-2026-12-04"), MapKey: &mkTennis, PlatformMarketOutcomeID: "0xpoly_ten", YesTokenID: "yes_ten", NoTokenID: "no_ten", OutcomeType: "moneyline"},
		// 远期
		{ID: 401, MarketRowID: 7, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), Competition: strPtr("NBA"), MarketName: strPtr("Heat vs Knicks"), OutcomeName: strPtr("Heat vs Knicks"), Slug: strPtr("l90000004"), MapKey: &mkFar, PlatformMarketOutcomeID: "0xsx_far", OutcomeType: "moneyline"},
		{ID: 402, MarketRowID: 8, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), Competition: strPtr("NBA"), MarketName: strPtr("Heat vs Knicks"), OutcomeName: strPtr("Heat vs Knicks"), Slug: strPtr("nba-mia-nyk-2026-12-05"), MapKey: &mkFar, PlatformMarketOutcomeID: "0xpoly_far", YesTokenID: "yes_far", NoTokenID: "no_far", OutcomeType: "moneyline"},
	}

	// 测试 A：允许 <=1s 延迟 + 放行全部类目 -> 命中 NBA + Football，排除 Tennis（黑名单）与 Far（超扫描窗）
	cfg := DefaultConfig()
	cfg.PreEventScanMinutes = 180
	cfg.MaxPolyDelaySec = 1
	pairs := BuildQuotePairs(fixtures, outcomes, cfg, now)
	if len(pairs) != 2 {
		t.Fatalf("want 2 pairs (NBA+Football), got %d: %+v", len(pairs), pairs)
	}
	if pairs[0].SXMarketHash != "0xsx_nba" || pairs[0].PolyDelaySec != 0 || pairs[0].PolyNegRisk {
		t.Fatalf("first pair should be NBA (higher vol): %+v", pairs[0])
	}
	if pairs[1].SXMarketHash != "0xsx_ars" || pairs[1].PolyDelaySec != 1 || !pairs[1].PolyNegRisk {
		t.Fatalf("second pair should be Arsenal (1s delay, negRisk=true): %+v", pairs[1])
	}

	// 测试 B：max_poly_delay_sec = 0（只跑 0 秒延迟盘）-> 仅剩 NBA
	cfgZero := cfg
	cfgZero.MaxPolyDelaySec = 0
	pairsZero := BuildQuotePairs(fixtures, outcomes, cfgZero, now)
	if len(pairsZero) != 1 || pairsZero[0].SXMarketHash != "0xsx_nba" {
		t.Fatalf("want only NBA when MaxPolyDelaySec=0, got %+v", pairsZero)
	}

	// 测试 C：strategy_watch_categories 仅限 football -> 仅剩 Football
	f, _ := ParseWatchCategoryJSON(`{"sports":["football"]}`)
	cfgFoot := cfg
	cfgFoot.WatchCategories = f
	pairsFoot := BuildQuotePairs(fixtures, outcomes, cfgFoot, now)
	if len(pairsFoot) != 1 || pairsFoot[0].SXMarketHash != "0xsx_ars" {
		t.Fatalf("want only football when filtered, got %+v", pairsFoot)
	}

	// 测试 D：allow_pre_event = false 时跳过未开赛比赛，只放行已开赛滚球
	cfgLiveOnly := cfg
	cfgLiveOnly.AllowPreEvent = false
	cfgLiveOnly.AllowLiveEvent = true
	if got := BuildQuotePairs(fixtures, outcomes, cfgLiveOnly, now); len(got) != 0 {
		t.Fatalf("want 0 pairs when AllowPreEvent=false and all games upcoming, got %d", len(got))
	}

	// 测试 E：开赛 30 分钟后的滚球，AllowLiveEvent=true 命中、AllowLiveEvent=false 过滤
	liveNow := now.Add(60 * time.Minute)
	if got := BuildQuotePairs(fixtures, outcomes, cfgLiveOnly, liveNow); len(got) != 2 {
		t.Fatalf("want 2 live pairs when AllowLiveEvent=true, got %d", len(got))
	}
	cfgPreOnly := cfg
	cfgPreOnly.AllowPreEvent = true
	cfgPreOnly.AllowLiveEvent = false
	if got := BuildQuotePairs(fixtures, outcomes, cfgPreOnly, liveNow); len(got) != 0 {
		t.Fatalf("want 0 pairs when AllowLiveEvent=false during live, got %d", len(got))
	}

	// 测试 F：推进 4 小时后，原 NBA/足球已开赛 3.5h（超过 EndEventScanMinutes=180）被自动淘汰，而原远期 Heat vs Knicks 进入赛前 2h 窗口被纳入
	endedNow := now.Add(4 * time.Hour)
	pairsAfter4h := BuildQuotePairs(fixtures, outcomes, cfg, endedNow)
	if len(pairsAfter4h) != 1 || pairsAfter4h[0].SXMarketHash != "0xsx_far" {
		t.Fatalf("want only newly-eligible 0xsx_far after 4h, got %+v", pairsAfter4h)
	}
	// 再推进到 10 小时后（所有比赛均超过赛后扫描窗）-> 全部清零
	if got := BuildQuotePairs(fixtures, outcomes, cfg, now.Add(10*time.Hour)); len(got) != 0 {
		t.Fatalf("want 0 pairs after all games ended, got %d", len(got))
	}

	// 测试 G：max_groups = 1 时按总成交额排序只保留最高的一场（NBA）
	cfgCap1 := cfg
	cfgCap1.MaxGroups = 1
	pairsCap1 := BuildQuotePairs(fixtures, outcomes, cfgCap1, now)
	if len(pairsCap1) != 1 || pairsCap1[0].SXMarketHash != "0xsx_nba" {
		t.Fatalf("want only top-volume NBA when MaxGroups=1, got %+v", pairsCap1)
	}
}

func TestBuildQuotePairsDrawMatchingAndParsePolyConfig(t *testing.T) {
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	start := now.Add(10 * time.Minute).Format(time.RFC3339)
	mk := "v1|J1|jap-cer-hol-2026-12-05"
	fixtures := map[uint]persistententity.Market{
		1: {ID: 1, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), MapKey: &mk, MapVerified: 1, EventStartTime: &start, VolumeTotal: f64Ptr(10000)},
		2: {ID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), MapKey: &mk, MapVerified: 1, EventStartTime: &start, VolumeTotal: f64Ptr(20000)},
	}
	outcomes := []persistententity.MarketOutcome{
		{ID: 10, MarketRowID: 1, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("J1"), MarketName: strPtr("Cerezo Osaka vs Mito Hollyhock"), OutcomeName: strPtr("Tie vs Not tie [1X2]"), Slug: strPtr("l21072247"), MapKey: &mk, PlatformMarketOutcomeID: "0xsx_draw", OutcomeType: "moneyline"},
		{ID: 11, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("J1"), MarketName: strPtr("Cerezo Ōsaka vs. FC Mito Holly Hock"), OutcomeName: strPtr("Will Cerezo Ōsaka vs. FC Mito Holly Hock end in a draw?"), Slug: strPtr("jap-cer-hol-2026-12-05-draw"), MapKey: &mk, PlatformMarketOutcomeID: "0xpoly_draw", YesTokenID: "yes_d", NoTokenID: "no_d", OutcomeType: "moneyline", Config: strPtr(`{"negRisk":true,"secondsDelay":1,"minTickSize":"0.01"}`)},
	}
	pairs := BuildQuotePairs(fixtures, outcomes, DefaultConfig(), now)
	if len(pairs) != 1 {
		t.Fatalf("want 1 draw pair, got %d", len(pairs))
	}
	if pairs[0].SXMarketHash != "0xsx_draw" || !pairs[0].PolyNegRisk || pairs[0].PolyDelaySec != 1 {
		t.Fatalf("unexpected draw pair: %+v", pairs[0])
	}

	// ReadPolyConfigMeta 边界
	if neg, delay := ReadPolyConfigMeta(nil); neg || delay != 0 {
		t.Fatalf("nil config should be false,0, got %v,%d", neg, delay)
	}
	bad := "{not-json"
	if neg, delay := ReadPolyConfigMeta(&bad); neg || delay != 0 {
		t.Fatalf("bad json should be false,0, got %v,%d", neg, delay)
	}
	// HedgeTokenForSide 方向映射：SX 买 YES -> Poly 买 NO；SX 买 NO -> Poly 买 YES
	tok1, side1 := pairs[0].HedgeTokenForSide(true)
	if tok1 != "no_d" || side1 != "NO" {
		t.Fatalf("sxBuyYes=true should hedge with NO token, got %s %s", tok1, side1)
	}
	tok2, side2 := pairs[0].HedgeTokenForSide(false)
	if tok2 != "yes_d" || side2 != "YES" {
		t.Fatalf("sxBuyYes=false should hedge with YES token, got %s %s", tok2, side2)
	}
}

func TestBuildQuotePairsFootball1X2RejectionAndNBAFlipAlignment(t *testing.T) {
	now := time.Date(2026, 12, 4, 15, 30, 0, 0, time.UTC)
	startSoon := now.Add(30 * time.Minute).Format(time.RFC3339)
	startLater := now.Add(90 * time.Minute).Format(time.RFC3339)

	mkFoot := "v1|德乙|bl2-bie-dyn-2026-12-04"
	mkFootDNBOnly := "v1|土超|tur-gal-riz-2026-12-04"
	mkNBAFlip := "v1|NBA|nba-bkn-chi-2026-12-04"

	// 故意让所有 market.VolumeTotal / Volume24hr = nil，同时验证按开赛时间兜底排序
	fixtures := map[uint]persistententity.Market{
		1: {ID: 1, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), MapKey: &mkFoot, MapVerified: 1, EventStartTime: &startLater},
		2: {ID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), MapKey: &mkFoot, MapVerified: 1, EventStartTime: &startLater},
		3: {ID: 3, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), MapKey: &mkFootDNBOnly, MapVerified: 1, EventStartTime: &startLater},
		4: {ID: 4, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), MapKey: &mkFootDNBOnly, MapVerified: 1, EventStartTime: &startLater},
		5: {ID: 5, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), MapKey: &mkNBAFlip, MapVerified: 1, EventStartTime: &startSoon},
		6: {ID: 6, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), MapKey: &mkNBAFlip, MapVerified: 1, EventStartTime: &startSoon},
	}

	outcomes := []persistententity.MarketOutcome{
		// 1. 复现真实 253 库致命 BUG #1：德乙 SX 2-Way [Moneyline] (ID=3082) 排在真正的 [1X2] (ID=3083) 前面！
		{ID: 3082, MarketRowID: 1, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("德乙"), MarketName: strPtr("DSC Arminia Bielefeld vs SG Dynamo Dresden"), OutcomeName: strPtr("DSC Arminia Bielefeld vs SG Dynamo Dresden [Moneyline]"), Slug: strPtr("l3082"), Config: strPtr(`{"no_label":"SG Dynamo Dresden","yes_label":"DSC Arminia Bielefeld"}`), MapKey: &mkFoot, PlatformMarketOutcomeID: "0xbad_dnb_3082", OutcomeType: "moneyline"},
		{ID: 3083, MarketRowID: 1, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("德乙"), MarketName: strPtr("DSC Arminia Bielefeld vs SG Dynamo Dresden"), OutcomeName: strPtr("DSC Arminia Bielefeld vs Not DSC Arminia Bielefeld [1X2]"), Slug: strPtr("l3083"), Config: strPtr(`{"no_label":"Not DSC Arminia Bielefeld","yes_label":"DSC Arminia Bielefeld"}`), MapKey: &mkFoot, PlatformMarketOutcomeID: "0xgood_1x2_3083", OutcomeType: "moneyline"},
		{ID: 6550, MarketRowID: 2, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("德乙"), MarketName: strPtr("DSC Arminia Bielefeld vs. SG Dynamo Dresden"), OutcomeName: strPtr("Will DSC Arminia Bielefeld win on 2026-12-04?"), Slug: strPtr("bl2-bie-dyn-2026-12-04-bie"), Config: strPtr(`{"negRisk":true}`), MapKey: &mkFoot, PlatformMarketOutcomeID: "7398440", YesTokenID: "poly_bie_yes", NoTokenID: "poly_bie_no", OutcomeType: "moneyline"},
		// 2. 只有 2-Way [Moneyline] 没有 [1X2] 的足球场次 -> 必须彻底拒配！
		{ID: 4001, MarketRowID: 3, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("土超"), MarketName: strPtr("Galatasaray SK vs Caykur Rizespor"), OutcomeName: strPtr("Galatasaray SK vs Caykur Rizespor [Moneyline]"), Slug: strPtr("l4001"), Config: strPtr(`{"no_label":"Caykur Rizespor","yes_label":"Galatasaray SK"}`), MapKey: &mkFootDNBOnly, PlatformMarketOutcomeID: "0xbad_tur_dnb", OutcomeType: "moneyline"},
		{ID: 4002, MarketRowID: 4, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Football"), Competition: strPtr("土超"), MarketName: strPtr("Galatasaray SK vs. Caykur Rizespor"), OutcomeName: strPtr("Will Galatasaray SK win on 2026-12-04?"), Slug: strPtr("tur-gal-riz-2026-12-04-gal"), Config: strPtr(`{"negRisk":true}`), MapKey: &mkFootDNBOnly, PlatformMarketOutcomeID: "7478674", YesTokenID: "poly_gal_yes", NoTokenID: "poly_gal_no", OutcomeType: "moneyline"},
		// 3. 复现真实 253 库致命 BUG #2：NBA Poly="Nets vs. Bulls"(YES=Nets, NO=Bulls) vs SX="Chicago Bulls vs Brooklyn Nets"(yes=Bulls, no=Nets)
		{ID: 5001, MarketRowID: 5, Platform: appcommon.PlatformSxbet, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), Competition: strPtr("NBA"), MarketName: strPtr("Chicago Bulls vs Brooklyn Nets"), OutcomeName: strPtr("Chicago Bulls vs Brooklyn Nets [Moneyline]"), Slug: strPtr("l5001"), Config: strPtr(`{"no_label":"Brooklyn Nets","yes_label":"Chicago Bulls"}`), MapKey: &mkNBAFlip, PlatformMarketOutcomeID: "0xsx_nba_chi_bkn", OutcomeType: "moneyline"},
		{ID: 5002, MarketRowID: 6, Platform: appcommon.PlatformPolymarket, Category: strPtr("Sports"), SubCategory: strPtr("Basketball"), Competition: strPtr("NBA"), MarketName: strPtr("Nets vs. Bulls"), OutcomeName: strPtr("Nets vs. Bulls"), Slug: strPtr("nba-bkn-chi-2026-12-04"), Config: strPtr(`{"negRisk":false}`), MapKey: &mkNBAFlip, PlatformMarketOutcomeID: "0xpoly_nba_bkn_chi", YesTokenID: "poly_nets_yes", NoTokenID: "poly_bulls_no", OutcomeType: "moneyline"},
	}

	cfg := DefaultConfig()
	cfg.MaxPolyDelaySec = 1
	pairs := BuildQuotePairs(fixtures, outcomes, cfg, now)
	if len(pairs) != 2 {
		t.Fatalf("want 2 safe pairs (NBA + Football 1X2, rejecting DNB-only), got %d: %+v", len(pairs), pairs)
	}

	// 验证 volume 全 NULL 时，更早开赛的 NBA 排在第一
	nba := pairs[0]
	foot := pairs[1]
	if nba.SXMarketHash != "0xsx_nba_chi_bkn" {
		t.Fatalf("expected earlier NBA game first, got %+v", nba)
	}
	if !nba.PolyFlipped {
		t.Fatalf("NBA reversed teams MUST set PolyFlipped=true")
	}
	if nba.PolyDelaySec != 0 {
		t.Fatalf("NBA missing secondsDelay should default to 0s, got %d", nba.PolyDelaySec)
	}
	// SX BuyYes=true（买公牛）-> 必须去 Poly 买 Nets（即 poly_nets_yes, side=YES）！
	if tok, side := nba.HedgeTokenForSide(true); tok != "poly_nets_yes" || side != "YES" {
		t.Fatalf("flipped NBA SX BuyYes(Bulls) must hedge with Poly Nets(YES), got %s %s", tok, side)
	}
	// SX BuyYes=false（买篮网）-> 必须去 Poly 买 Bulls（即 poly_bulls_no, side=NO）！
	if tok, side := nba.HedgeTokenForSide(false); tok != "poly_bulls_no" || side != "NO" {
		t.Fatalf("flipped NBA SX BuyNo(Nets) must hedge with Poly Bulls(NO), got %s %s", tok, side)
	}

	// 验证足球必须精准命中 0xgood_1x2_3083，绝不是 0xbad_dnb_3082！且缺失 secondsDelay 默认 1s
	if foot.SXMarketHash != "0xgood_1x2_3083" {
		t.Fatalf("football MUST select [1X2] hash 0xgood_1x2_3083, got %s", foot.SXMarketHash)
	}
	if foot.PolyFlipped || foot.PolyDelaySec != 1 {
		t.Fatalf("football 1X2 should have PolyFlipped=false and default delay=1s, got %+v", foot)
	}
}
