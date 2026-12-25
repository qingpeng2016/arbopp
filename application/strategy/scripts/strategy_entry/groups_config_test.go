package strategyentry

import (
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

func TestMigratedStrategyEntryConfigReadsThreshold(t *testing.T) {
	repo := categoryThresholdRepo{rows: map[string]entity.ConfigStrategyThreshold{
		thresholdLegacyMaxGroups: {
			ConfigValue: decimal.NewFromInt(1000),
			Status:      1,
		},
		thresholdLegacyPreEvent: {
			ConfigValue: decimal.NewFromInt(60),
			Status:      1,
		},
		thresholdLegacyEndEvent: {
			ConfigValue: decimal.NewFromInt(60),
			Status:      1,
		},
	}}

	if got := LoadMaxGroups(t.Context(), repo); got != 1000 {
		t.Fatalf("max_groups=%d, want 1000", got)
	}
	if got := LoadPreEventScanMinutes(t.Context(), repo); got != 60 {
		t.Fatalf("pre_event_scan_minutes=%d, want 60", got)
	}
	if got := LoadEndEventScanMinutes(t.Context(), repo); got != 60 {
		t.Fatalf("end_event_scan_minutes=%d, want 60", got)
	}
}
