package fbapp

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// FavoriteService 从 DB 解析 FB match_id 并调用 executor 收藏。
type FavoriteService struct {
	Markets  persistentrepo.MarketRepo
	Executor httprepo.FBExecutorRepo
}

func NewFavoriteService(markets persistentrepo.MarketRepo, executor httprepo.FBExecutorRepo) *FavoriteService {
	return &FavoriteService{Markets: markets, Executor: executor}
}

// FBMatchIDsInDB 未来 hours 小时内开赛、且 DB 有 FB 行的 platform_market_id（数值型 match_id）。
func (s *FavoriteService) FBMatchIDsInDB(ctx context.Context, hours float64) ([]int64, error) {
	if s == nil || s.Markets == nil {
		return nil, fmt.Errorf("market repo not configured")
	}
	if hours <= 0 || hours > 168 {
		return nil, fmt.Errorf("hours must be in (0, 168]")
	}
	rows, err := s.Markets.ListEventStartWithinUTC(ctx, hours)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]struct{})
	var ids []int64
	for _, m := range rows {
		if !strings.EqualFold(strings.TrimSpace(m.Platform), appcommon.PlatformFB) {
			continue
		}
		raw := strings.TrimSpace(m.PlatformMarketID)
		if raw == "" {
			continue
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids, nil
}

// FavoriteByHours 收藏 DB 时间窗内全部 FB 场次。
func (s *FavoriteService) FavoriteByHours(ctx context.Context, hours float64, verify bool) (entity.FBFavoriteMatchesResp, error) {
	var empty entity.FBFavoriteMatchesResp
	if s == nil || s.Executor == nil {
		empty.Reason = "fb executor not configured"
		return empty, fmt.Errorf("%s", empty.Reason)
	}
	ids, err := s.FBMatchIDsInDB(ctx, hours)
	if err != nil {
		empty.Reason = err.Error()
		return empty, err
	}
	empty.DBMatchCount = len(ids)
	empty.ResolvedMatchIDs = ids
	if len(ids) == 0 {
		empty.Reason = "no FB matches in DB for time window"
		return empty, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 300*time.Second)
	defer cancel()
	req := entity.FBFavoriteMatchesReq{MatchIDs: ids, Verify: verify}
	out, err := s.Executor.FavoriteMatches(ctx, req)
	if err != nil {
		if out.Reason == "" {
			out.Reason = err.Error()
		}
		out.DBMatchCount = len(ids)
		out.ResolvedMatchIDs = ids
		return out, err
	}
	out.DBMatchCount = len(ids)
	out.ResolvedMatchIDs = ids
	return out, nil
}