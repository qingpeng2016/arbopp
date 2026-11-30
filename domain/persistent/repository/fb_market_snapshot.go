package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// FBMarketSnapshotRepo stores the complete selection snapshot for one FB fixture.
type FBMarketSnapshotRepo interface {
	SaveFixture(ctx context.Context, fixture *entity.Market, options []*entity.MarketOutcome, observedAtMS int64) error
	// AssignFixtureMap updates the fixture and its options if the fixture identity still matches.
	AssignFixtureMap(ctx context.Context, fixture *entity.Market, mapKey *string) (bool, error)
	CloseMissingFixtures(ctx context.Context, category, subCategory string, seenFixtures map[string]struct{}, startedAtMS int64) error
}
