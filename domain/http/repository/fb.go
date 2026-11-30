package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

// FBRepo exposes only the fixture and pricing methods required by market_sync.
type FBRepo interface {
	GetSession(context.Context) (entity.FBSession, error)
	ListMatches(context.Context, entity.FBSession, entity.FBListMatchesParams) (entity.FBMatchPage, error)
	GetMatchDetail(context.Context, entity.FBSession, int64) (entity.FBMatch, error)
}
