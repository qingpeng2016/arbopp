package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// FBMarketSnapshotRepo stores the complete selection snapshot for one FB fixture.
type FBMarketSnapshotRepo interface {
	SaveFixture(ctx context.Context, fixture *entity.Market, options []*entity.MarketOutcome, observedAtMS int64) error
	CloseMissingFixtures(ctx context.Context, category, subCategory string, seenFixtures map[string]struct{}, startedAtMS int64) error
}
