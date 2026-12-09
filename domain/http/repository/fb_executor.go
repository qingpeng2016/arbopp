package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

// FBExecutorRepo talks to the persistent browser automation daemon (fb_browser_executor).
type FBExecutorRepo interface {
	Health(ctx context.Context) (entity.FBExecutorHealthResp, error)
	PlaceBet(ctx context.Context, req entity.FBPlaceBetReq) (entity.FBPlaceBetResp, error)
	GetOrderStatus(ctx context.Context, clientOrderID string) (entity.FBOrderStatusResp, error)
	PrewarmMatch(ctx context.Context, req entity.FBPrewarmReq) error
	CalibrateFavorites(ctx context.Context) (entity.FBCalibrateFavoritesResp, error)
	MarketLocked(ctx context.Context, req entity.FBMarketLockReq) (entity.FBMarketLockResp, error)
	FavoriteMatches(ctx context.Context, req entity.FBFavoriteMatchesReq) (entity.FBFavoriteMatchesResp, error)
}
