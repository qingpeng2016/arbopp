package orderfillsync

import (
	"context"

	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

const thresholdFillShareMismatchPct = "fill_share_mismatch_pct"

func fillShareMismatchPct(ctx context.Context, repo persistentrepo.ConfigStrategyThresholdRepo) float64 {
	const def = 0.01
	if repo == nil {
		return def
	}
	row, err := repo.FindOne(ctx, nil, map[string]interface{}{
		"config_key = ?": thresholdFillShareMismatchPct,
		"status = ?":     1,
	}, "")
	if err != nil {
		return def
	}
	f := row.ConfigValue.InexactFloat64()
	if f < 0 {
		return def
	}
	return f
}