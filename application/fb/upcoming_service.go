package fbapp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

const (
	upcomingPageSize = 50
	upcomingMaxPages = 40
)

// 常见 FB 运动 sid（与站点一致；用于「全运动」扫描，不仅足球）。
var defaultFBSportIDs = []int{
	1, 2, 3, 4, 5, 6, 7, 8, 9, 10,
	11, 12, 13, 14, 15, 16, 17, 18, 19, 20,
	21, 22, 23, 24, 25, 26, 27, 28, 29, 30,
	31, 32, 33, 34, 35, 36, 37, 38, 39, 40,
}

// match list type：1=滚球 3=今日 4=早盘
var upcomingMatchTypes = []int{3, 4, 1}

// UpcomingService 查询 FB 在未来 N 小时内开赛的比赛。
type UpcomingService struct {
	API  httprepo.FBRepo
	Cats persistentrepo.ConfigMarketCategoryRepo
}

func NewUpcomingService(api httprepo.FBRepo, cats persistentrepo.ConfigMarketCategoryRepo) *UpcomingService {
	return &UpcomingService{API: api, Cats: cats}
}

// UpcomingMatch 单场比赛摘要。
type UpcomingMatch struct {
	MatchID    int64  `json:"match_id"`
	SportID    int    `json:"sport_id"`
	LeagueName string `json:"league_name"`
	MatchName  string `json:"match_name"`
	StartAtMS  int64  `json:"start_at_ms"`
	StartAtUTC string `json:"start_at_utc"`
}

// UpcomingResult HTTP 响应体。
type UpcomingResult struct {
	OK      bool            `json:"ok"`
	Hours   float64         `json:"hours"`
	Count   int             `json:"count"`
	Matches []UpcomingMatch `json:"matches"`
	Reason  string          `json:"reason,omitempty"`
}

// List 返回 UTC 现在起 hours 小时内开赛的比赛（含刚进入滚球的场）。
func (s *UpcomingService) List(ctx context.Context, hours float64) (UpcomingResult, error) {
	out := UpcomingResult{OK: false, Hours: hours, Matches: []UpcomingMatch{}}
	if s == nil || s.API == nil {
		out.Reason = "FB API not configured"
		return out, nil
	}
	if hours <= 0 || hours > 168 {
		out.Reason = "hours must be in (0, 168]"
		return out, fmt.Errorf("%s", out.Reason)
	}

	session, err := s.API.GetSession(ctx)
	if err != nil {
		out.Reason = err.Error()
		return out, err
	}

	now := time.Now().UTC()
	windowEnd := now.Add(time.Duration(hours * float64(time.Hour)))
	nowMS := now.UnixMilli()
	endMS := windowEnd.UnixMilli()

	sportIDs := s.resolveSportIDs(ctx)
	seen := make(map[int64]httpentity.FBMatch)
	for _, sid := range sportIDs {
		for _, listType := range upcomingMatchTypes {
			bucket, err := s.listAllPages(ctx, session, sid, listType)
			if err != nil {
				if listType == 1 && fbListLiveUnavailable(err) {
					continue
				}
				out.Reason = err.Error()
				return out, err
			}
			for _, m := range bucket {
				if m.ID <= 0 || m.StartsAtMS <= 0 {
					continue
				}
				if m.StartsAtMS < nowMS || m.StartsAtMS > endMS {
					continue
				}
				seen[m.ID] = m
			}
		}
	}

	matches := make([]UpcomingMatch, 0, len(seen))
	for _, m := range seen {
		home, away := teamNames(m)
		league := strings.TrimSpace(m.League.Name)
		matchName := strings.TrimSpace(home)
		if away != "" {
			if matchName != "" {
				matchName += " vs "
			}
			matchName += away
		}
		start := time.UnixMilli(m.StartsAtMS).UTC()
		matches = append(matches, UpcomingMatch{
			MatchID:    m.ID,
			SportID:    m.SportID,
			LeagueName: league,
			MatchName:  matchName,
			StartAtMS:  m.StartsAtMS,
			StartAtUTC: start.Format(time.RFC3339),
		})
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].StartAtMS != matches[j].StartAtMS {
			return matches[i].StartAtMS < matches[j].StartAtMS
		}
		return matches[i].MatchID < matches[j].MatchID
	})

	out.OK = true
	out.Count = len(matches)
	out.Matches = matches
	return out, nil
}

func (s *UpcomingService) resolveSportIDs(ctx context.Context) []int {
	set := make(map[int]struct{}, len(defaultFBSportIDs)+4)
	for _, id := range defaultFBSportIDs {
		if id > 0 {
			set[id] = struct{}{}
		}
	}
	if s != nil && s.Cats != nil {
		rows, err := s.Cats.ListCategories(ctx, nil, true)
		if err == nil {
			for _, row := range rows {
				if !strings.EqualFold(strings.TrimSpace(row.Platform), appcommon.PlatformFB) {
					continue
				}
				var cfg struct {
					SportID int `json:"sport_id"`
				}
				if json.Unmarshal([]byte(strings.TrimSpace(row.ConfigJSON)), &cfg) == nil && cfg.SportID > 0 {
					set[cfg.SportID] = struct{}{}
				}
			}
		}
	}
	out := make([]int, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}

func (s *UpcomingService) listAllPages(ctx context.Context, session httpentity.FBSession, sportID, listType int) ([]httpentity.FBMatch, error) {
	params := httpentity.FBListMatchesParams{
		SportID: sportID, Type: listType, Size: upcomingPageSize,
		LanguageType: "CMN", OddsType: 1,
	}
	var all []httpentity.FBMatch
	for params.Current = 1; params.Current <= upcomingMaxPages; params.Current++ {
		page, err := s.API.ListMatches(ctx, session, params)
		if err != nil {
			return nil, fmt.Errorf("sport=%d type=%d page=%d: %w", sportID, listType, params.Current, err)
		}
		all = append(all, page.Records...)
		last, err := upcomingIsLastPage(page, params)
		if err != nil {
			return nil, err
		}
		if last {
			return all, nil
		}
	}
	return nil, fmt.Errorf("FB pagination exceeded %d pages (sport=%d type=%d)", upcomingMaxPages, sportID, listType)
}

func upcomingIsLastPage(page httpentity.FBMatchPage, params httpentity.FBListMatchesParams) (bool, error) {
	if page.PageTotal != nil && *page.PageTotal >= 0 {
		return params.Current >= *page.PageTotal, nil
	}
	if page.Total != nil && *page.Total >= 0 && params.Size > 0 {
		pages := (*page.Total + params.Size - 1) / params.Size
		if pages < 1 {
			pages = 1
		}
		return params.Current >= pages, nil
	}
	if len(page.Records) < params.Size {
		return true, nil
	}
	return false, fmt.Errorf("page %d: missing total/pageTotal", params.Current)
}

func fbListLiveUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "API code 14010") || strings.Contains(msg, "API code 14011")
}

func teamNames(m httpentity.FBMatch) (home, away string) {
	if len(m.Teams) > 0 {
		home = strings.TrimSpace(m.Teams[0].Name)
	}
	if len(m.Teams) > 1 {
		away = strings.TrimSpace(m.Teams[1].Name)
	}
	return home, away
}

// sportIDsFromCategories 供测试或外部读取。
func sportIDsFromCategories(rows []persistententity.ConfigMarketCategory) []int {
	set := make(map[int]struct{})
	for _, row := range rows {
		if !strings.EqualFold(strings.TrimSpace(row.Platform), appcommon.PlatformFB) {
			continue
		}
		var cfg struct {
			SportID int `json:"sport_id"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(row.ConfigJSON)), &cfg) == nil && cfg.SportID > 0 {
			set[cfg.SportID] = struct{}{}
		}
	}
	out := make([]int, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}