package makerarb

import (
	"testing"
	"time"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

func strPtr(s string) *string { return &s }

func TestApplyConfigRowsAndCoreKeys(t *testing.T) {
	rows := []persistententity.ConfigStrategyMarker{
		{ConfigKey: KeyEnabled, ConfigValue: decimal.NewFromInt(1), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyMaxOrderCount, ConfigValue: decimal.NewFromInt(15), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeySimOrdersEnabled, ConfigValue: decimal.NewFromInt(0), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyWatchCategories, ConfigValue: decimal.Zero, ConfigText: strPtr(`{"Sports":["Basketball","Football"]}`), ValueType: "JSON", Status: 1},
		{ConfigKey: KeyMaxGroups, ConfigValue: decimal.NewFromInt(12), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyMaxPolyDelaySec, ConfigValue: decimal.NewFromInt(0), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyMaxQuoteShares, ConfigValue: decimal.NewFromFloat(25.5), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyPreTargetMargin, ConfigValue: decimal.NewFromFloat(0.02), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyLiveTargetMargin, ConfigValue: decimal.NewFromFloat(0.04), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyMaxPolySpread, ConfigValue: decimal.NewFromFloat(0.035), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyPolyStaleMs, ConfigValue: decimal.NewFromInt(1500), ValueType: "DECIMAL", Status: 1},
		// status=0 行应被忽略
		{ConfigKey: KeyMaxQuoteShares, ConfigValue: decimal.NewFromFloat(999), ValueType: "DECIMAL", Status: 0},
	}

	cfg, err := ApplyConfigRows(DefaultConfig(), rows)
	if err != nil {
		t.Fatalf("ApplyConfigRows err: %v", err)
	}
	if !cfg.Enabled || cfg.MaxOrderCount != 15 || cfg.SimOrdersEnabled {
		t.Fatalf("core flags mismatch: %+v", cfg)
	}
	if cfg.MaxGroups != 12 || cfg.MaxPolyDelaySec != 0 || cfg.MaxQuoteShares != 25.5 {
		t.Fatalf("numeric params mismatch: %+v", cfg)
	}
	if cfg.PreTargetMargin != 0.02 || cfg.LiveTargetMargin != 0.04 || cfg.MaxPolySpread != 0.035 || cfg.PolyStaleMs != 1500 {
		t.Fatalf("parsed cfg mismatch: %+v", cfg)
	}
	if cfg.PolyFeedDownAfter() != polyFeedDownMin {
		t.Fatalf("poly_stale_ms below floor must use %s, got %s", polyFeedDownMin, cfg.PolyFeedDownAfter())
	}
	cfg.PolyStaleMs = int64((2 * time.Minute) / time.Millisecond)
	if cfg.PolyFeedDownAfter() != 2*time.Minute {
		t.Fatalf("longer poly_stale_ms must be kept, got %s", cfg.PolyFeedDownAfter())
	}
	if !cfg.WatchCategories.Allows("SPORTS", "BASKETBALL") || !cfg.WatchCategories.Allows("sports", "football") {
		t.Fatalf("watch categories should allow basketball & football")
	}
	if cfg.WatchCategories.Allows("sports", "nhl") || cfg.WatchCategories.Allows("crypto", "btc") {
		t.Fatalf("watch categories should reject nhl & crypto")
	}
}

func TestConfigEdgeCases(t *testing.T) {
	// 负数 max_order_count 归零（不限制）；sim=0.5 视为 true；空 JSON 文本不滤
	rows := []persistententity.ConfigStrategyMarker{
		{ConfigKey: KeyMaxOrderCount, ConfigValue: decimal.NewFromInt(-5), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeySimOrdersEnabled, ConfigValue: decimal.NewFromFloat(0.5), ValueType: "DECIMAL", Status: 1},
		{ConfigKey: KeyWatchCategories, ConfigValue: decimal.Zero, ConfigText: strPtr(""), ValueType: "JSON", Status: 1},
	}
	cfg, err := ApplyConfigRows(DefaultConfig(), rows)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cfg.MaxOrderCount != 0 {
		t.Fatalf("want MaxOrderCount=0, got %d", cfg.MaxOrderCount)
	}
	if !cfg.SimOrdersEnabled {
		t.Fatalf("want SimOrdersEnabled=true at 0.5")
	}
	if !cfg.WatchCategories.Allows("anything", "sub") {
		t.Fatalf("empty watch categories should allow everything")
	}

	// 非法 JSON / 空类目 / 空子类目报错（与 strategy_entry 同口径）
	badInputs := []string{
		`not-json`,
		`{"": ["nba"]}`,
		`{"sports": [""]}`,
	}
	for _, raw := range badInputs {
		if _, err := ParseWatchCategoryJSON(raw); err == nil {
			t.Fatalf("expected error for invalid watch_categories JSON %q", raw)
		}
	}
}
