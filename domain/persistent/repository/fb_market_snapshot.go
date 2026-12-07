package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// FixtureRefreshMeta 用于决定是否跳过本轮 getMatchDetail（TTL）。
type FixtureRefreshMeta struct {
	Status       string
	ObservedAtMS int64
}

// FBMarketSnapshotRepo stores the complete selection snapshot for one FB fixture.
type FBMarketSnapshotRepo interface {
	SaveFixture(ctx context.Context, fixture *entity.Market, options []*entity.MarketOutcome, observedAtMS int64) error
	// AssignFixtureMap updates the fixture and its options if the fixture identity still matches.
	AssignFixtureMap(ctx context.Context, fixture *entity.Market, mapKey *string) (bool, error)
	CloseMissingFixtures(ctx context.Context, category, subCategory string, seenFixtures map[string]struct{}, startedAtMS int64) error
	// FixtureRefreshMeta 批量读取场次 status 与 config.fb_observed_at_ms（仅请求的 platform_market_id）。
	FixtureRefreshMeta(ctx context.Context, category, subCategory string, platformMarketIDs []string) (map[string]FixtureRefreshMeta, error)
	// PriorityFixtureIDs 应对盘/近开赛等需优先刷新的 FB platform_market_id（仍须在 list 中才会 detail）。
	PriorityFixtureIDs(ctx context.Context, category, subCategory string, preEventMinutes int) (map[string]struct{}, error)
}
