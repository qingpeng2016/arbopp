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
	CalibrateFavorites(ctx context.Context, matchIDs []int64) (entity.FBCalibrateFavoritesResp, error)
	ListFavoriteMatchIDs(ctx context.Context) (entity.FBFavoriteIDsResp, error)
	FavoriteMatch(ctx context.Context, matchID int64) (entity.FBFavoriteMatchResp, error)
	MarketLocked(ctx context.Context, req entity.FBMarketLockReq) (entity.FBMarketLockResp, error)
}
