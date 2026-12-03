package strategyentry

import (
	"context"
	"fmt"
	"strings"

	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

const (
	thresholdMarketFeedMode = "strategy_market_feed_mode"
	marketFeedWS            = "WS"
	marketFeedHTTP          = "HTTP"
)

func loadMarketFeedMode(ctx context.Context, repo persistentrepo.ConfigStrategyThresholdRepo) (bool, error) {
	row, err := readWatchCategoryConfig(ctx, repo, thresholdMarketFeedMode)
	if err != nil {
		return false, err
	}
	if row.Status != 1 {
		return false, nil
	}
	switch strings.ToUpper(deref(row.ConfigText)) {
	case "", marketFeedWS:
		return false, nil
	case marketFeedHTTP:
		return true, nil
	default:
		return false, fmt.Errorf("%s 必须是 WS 或 HTTP", thresholdMarketFeedMode)
	}
}

func (w *watch) feedActive() bool {
	return (w.Ctx == nil || w.Ctx.Err() == nil) && (w.entry == nil || w.entry.httpFeed.Load() == w.httpFeed)
}
