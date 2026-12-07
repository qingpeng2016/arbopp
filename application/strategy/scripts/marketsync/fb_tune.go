package marketsync

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketsync/fb"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	configKeyFBDetailTTLHotSec         = "fb_detail_ttl_hot_sec"
	configKeyFBDetailTTLColdSec        = "fb_detail_ttl_cold_sec"
	configKeyFBDetailMinIntervalMS     = "fb_detail_min_interval_ms"
	configKeyFBColdDetailMaxPerRound     = "fb_cold_detail_max_per_round"
	configKeyFBPreEventPriorityMinutes = "fb_pre_event_priority_minutes"
)

func (j *MarketSync) resolveFBSyncTune(ctx context.Context) fb.SyncTune {
	tune := fb.DefaultSyncTune()
	if j.configStrategyRepo == nil {
		return tune
	}
	items := []struct {
		key string
		apply func(string)
	}{
		{configKeyFBDetailTTLHotSec, func(v string) {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				tune.DetailTTLHotSec = n
			}
		}},
		{configKeyFBDetailTTLColdSec, func(v string) {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				tune.DetailTTLColdSec = n
			}
		}},
		{configKeyFBDetailMinIntervalMS, func(v string) {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
				tune.DetailMinInterval = time.Duration(n) * time.Millisecond
			}
		}},
		{configKeyFBColdDetailMaxPerRound, func(v string) {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				tune.ColdDetailMaxPerRound = n
			}
		}},
		{configKeyFBPreEventPriorityMinutes, func(v string) {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				tune.PreEventPriorityMinutes = n
			}
		}},
	}
	for _, item := range items {
		cfg, err := j.configStrategyRepo.FindOne(ctx, nil, map[string]interface{}{
			"group_name = ?": configGroupMarketSync,
			"item_key = ?":   item.key,
			"is_enabled = ?": 1,
		}, "")
		if err != nil {
			if err != gorm.ErrRecordNotFound {
				logger.InfoZ(ctx, "market_sync-fb-tune-read-failed", zap.String("key", item.key), zap.Error(err))
			}
			continue
		}
		item.apply(cfg.ItemValue)
	}
	logger.InfoZ(ctx, "market_sync-fb-tune-loaded",
		zap.Int("detail_ttl_hot_sec", tune.DetailTTLHotSec),
		zap.Int("detail_ttl_cold_sec", tune.DetailTTLColdSec),
		zap.Duration("detail_min_interval", tune.DetailMinInterval),
		zap.Int("cold_detail_max", tune.ColdDetailMaxPerRound),
		zap.Int("pre_event_priority_min", tune.PreEventPriorityMinutes),
	)
	return tune
}