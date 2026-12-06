package makerarb

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestRuntimeSnapshot_FullAuditAndAtomicWrite(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.SimOrdersEnabled = true
	cfg.PreTargetMargin = 0.01
	cfg.DynamicSizing.Enabled = true
	cfg.DynamicSizing.SimSXWalletUSDC = 500
	cfg.DynamicSizing.SimPolyWalletUSDC = 500
	cfg.DynamicSizing.PreDepthSafetyMult = 2.0

	feeCache := NewPolyFeeCache()
	feeCache.Set("poly_no_1", 0, now)      // 零费盘口
	feeCache.Set("poly_yes_1", 1000, now)  // 收费盘口
	feeCache.Set("poly_hcp_no", 0, now)    // 让分零费盘口
	feeCache.Set("poly_hcp_yes", 0, now)

	eng := NewEngine(nil, NewHedger(nil, nil), cfg)
	eng.SetFeeCache(feeCache)

	pairs := []QuotePair{
		{
			MapKey:          "v1|NBA|lal-bos-2026-12-07",
			Category:        "BASKETBALL",
			SubCategory:     "NBA",
			MarketName:      "Lakers vs Celtics",
			OutcomeName:     "Lakers",
			EventStartTime:  now.Add(2 * time.Hour),
			HasEventStart:   true,
			SXMarketHash:    "0xsx_bin_1",
			PolyConditionID: "cond_bin_1",
			PolyYesTokenID:  "poly_yes_1",
			PolyNoTokenID:   "poly_no_1",
			StrategyType:    persistententity.StrategyTypeBinaryYesNo,
		},
		{
			MapKey:          "v1|NBA|lal-bos-2026-12-07",
			Category:        "BASKETBALL",
			SubCategory:     "NBA",
			MarketName:      "Lakers -3.5",
			OutcomeName:     "Lakers -3.5",
			EventStartTime:  now.Add(2 * time.Hour),
			HasEventStart:   true,
			SXMarketHash:    "0xsx_hcp_1",
			PolyConditionID: "cond_hcp_1",
			PolyYesTokenID:  "poly_hcp_yes",
			PolyNoTokenID:   "poly_hcp_no",
			StrategyType:    persistententity.StrategyTypeHandicapHalfYesNo,
		},
	}
	eng.UpdateConfig(ctx, cfg)
	eng.SetPairs(ctx, pairs)

	// 推送 SX 与 Poly 行情，触发两个策略槽位挂单
	eng.OnSXPublicBookUpdate(ctx, "0xsx_bin_1", 0.72, 100, 0.75, 100, now)
	eng.OnSXPublicBookUpdate(ctx, "0xsx_hcp_1", 0.55, 100, 0.60, 100, now)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID:   "poly_no_1",
		BestBid:   0.27,
		BestAsk:   0.28,
		BestAskSz: 300,
		Asks:      []dynamicsizing.PriceLevel{{Price: 0.28, Size: 300}},
		UpdatedAt: now,
	}, now)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID:   "poly_hcp_no",
		BestBid:   0.44,
		BestAsk:   0.45,
		BestAskSz: 300,
		Asks:      []dynamicsizing.PriceLevel{{Price: 0.45, Size: 300}},
		UpdatedAt: now,
	}, now)

	snap := eng.CaptureRuntimeSnapshot(now)

	if snap.Summary.PairsCount != 2 || snap.Summary.MapKeysCount != 1 {
		t.Fatalf("unexpected pair/mapkey counts: %+v", snap.Summary)
	}
	if snap.Summary.ActiveQuotes != 2 {
		t.Fatalf("expected 2 active quotes across BINARY + HANDICAP, got %d (unquoted=%v)", snap.Summary.ActiveQuotes, snap.UnquotedReasons)
	}
	if snap.FeeCache.CachedTokens != 4 || snap.FeeCache.ZeroFeeTokens != 3 || snap.FeeCache.PaidFeeTokens != 1 {
		t.Fatalf("unexpected fee cache audit: %+v", snap.FeeCache)
	}
	if !snap.Ledger.Enabled || snap.Ledger.RestingSX <= 0 {
		t.Fatalf("expected dynamic ledger active with positive RestingSX, got %+v", snap.Ledger)
	}

	// 校验所有健康检查均 PASS
	for _, hc := range snap.HealthChecks {
		if hc.Status != "PASS" {
			t.Fatalf("expected health check %s PASS, got %s (%s)", hc.Name, hc.Status, hc.Detail)
		}
	}

	// 校验策略矩阵分别命中了 BINARY_YES_NO 和 HANDICAP_HALF_YES_NO
	stratSeen := map[string]int{}
	for _, row := range snap.StrategyMatrix {
		stratSeen[row.StrategyType] = row.ActiveQuotes
	}
	if stratSeen[persistententity.StrategyTypeBinaryYesNo] != 1 || stratSeen[persistententity.StrategyTypeHandicapHalfYesNo] != 1 {
		t.Fatalf("unexpected strategy matrix active quotes: %+v", stratSeen)
	}

	// 校验原子写盘 & 反序列化完整无损
	outPath := filepath.Join(t.TempDir(), "runtime_snapshot.json")
	if err := writeRuntimeSnapshotAtomic(outPath, snap); err != nil {
		t.Fatalf("writeRuntimeSnapshotAtomic failed: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read snapshot file failed: %v", err)
	}
	var decoded RuntimeSnapshot
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json unmarshal failed: %v", err)
	}
	if len(decoded.Markets) != 2 || !decoded.Markets[0].YesSlot.Active || !decoded.Markets[0].YesSlot.PostOnlyOK || !decoded.Markets[0].YesSlot.ArbMathOK {
		t.Fatalf("decoded market view mismatch: %+v", decoded.Markets)
	}
}
