package marketsync

import (
	"context"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketsync/fb"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketsync/leaguecfg"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketsync/leagueopt"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

func (j *MarketSync) syncFB(ctx context.Context, rows []persistententity.ConfigMarketCategory) leagueopt.SaveStats {
	if j.fb == nil {
		notification.SendErrorLog(ctx, "market_sync-FB-skipped", zap.String("reason", "FB token and APP API configuration unavailable"))
		return leagueopt.SaveStats{}
	}
	plan := leaguecfg.PlatformCategoryRuns(rows, appcommon.PlatformFB)
	if len(plan) == 0 {
		notification.SendErrorLog(ctx, "market_sync-FB-skipped", zap.String("reason", "no enabled FB market_category"))
		return leagueopt.SaveStats{}
	}
	start := time.Now()
	session, err := j.fb.GetSession(ctx)
	if err != nil {
		notification.SendErrorLog(ctx, "market_sync-FB-session-failed", zap.Error(err))
		return leagueopt.SaveStats{}
	}
	bySub := make(map[prediction.SubMarketCategory]persistententity.ConfigMarketCategory, len(plan))
	for _, row := range rows {
		if strings.EqualFold(strings.TrimSpace(row.Platform), appcommon.PlatformFB) {
			bySub[prediction.SubMarketCategory(strings.TrimSpace(row.SubCategory))] = row
		}
	}
	syncer := fb.Syncer{API: j.fb, Snapshots: j.fbSnapshots, Tune: j.resolveFBSyncTune(ctx)}
	saved := j.syncPlatformCategoryRuns(ctx, appcommon.PlatformFB, rows, plan,
		func(sub prediction.SubMarketCategory, concurrency int) (leagueopt.SaveStats, error) {
			return syncer.SyncCategory(ctx, session, bySub[sub], concurrency)
		})
	notifyPlatformDone(ctx, "market_sync FB 完成", appcommon.PlatformFB, saved, categoryRunSubs(plan), time.Since(start))
	return saved
}
