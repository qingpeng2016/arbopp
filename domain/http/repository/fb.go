package repository

import (
	"context"
	"errors"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

var (
	ErrFBRateLimited         = errors.New("FB HTTP 429 rate limited")
	ErrFBSessionExpired      = errors.New("FB session is no longer authenticated")
	ErrFBMatchNotAccessible  = errors.New("FB match detail not accessible")
)

// FBRepo exposes only the fixture and pricing methods required by market_sync.
type FBRepo interface {
	GetSession(context.Context) (entity.FBSession, error)
	ListMatches(context.Context, entity.FBSession, entity.FBListMatchesParams) (entity.FBMatchPage, error)
	GetMatchDetail(context.Context, entity.FBSession, int64) (entity.FBMatch, error)
	HasQuoteCurrency() bool
	GetSelectionQuotes(context.Context, entity.FBSession, []entity.FBSelection) ([]entity.FBSelectionQuote, error)
}
