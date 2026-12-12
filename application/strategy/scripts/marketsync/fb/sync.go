package fb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketsync/batch"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketsync/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketsync/leagueopt"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
)

const (
	pageSize    = 50
	maxPages    = 1000
	regular     = 2
	category    = string(prediction.MarketCategorySports)
	outcomeType = "fb_odds"
)

type league struct {
	ID     int64  `json:"league_id"`
	Name   string `json:"name"`
	NameEn string `json:"name_en"`
}

type categoryConfig struct {
	SportID       int      `json:"sport_id"`
	MatchTypes    []int    `json:"match_types"`
	Items         []league `json:"items"`
	LeagueAliases []league `json:"league_aliases"`
	leagueNames   map[int64]league
}

type Syncer struct {
	API       httprepo.FBRepo
	Snapshots persistentrepo.FBMarketSnapshotRepo
	Tune      SyncTune
}

func (s Syncer) SyncCategory(ctx context.Context, session httpentity.FBSession, row persistententity.ConfigMarketCategory, concurrency int) (leagueopt.SaveStats, error) {
	cfg, err := parseCategory(row.ConfigJSON)
	if err != nil {
		return leagueopt.SaveStats{}, err
	}
	startedAtMS := time.Now().UnixMilli()
	fixtures, err := s.listFixtures(ctx, session, cfg)
	if err != nil {
		return leagueopt.SaveStats{}, err
	}
	sub := strings.TrimSpace(row.SubCategory)
	tune := s.Tune.merged()
	ids := make([]string, len(fixtures))
	for i, f := range fixtures {
		ids[i] = strconv.FormatInt(f.ID, 10)
	}
	meta, err := s.Snapshots.FixtureRefreshMeta(ctx, category, sub, ids)
	if err != nil {
		return leagueopt.SaveStats{}, fmt.Errorf("FB refresh meta: %w", err)
	}
	priority, err := s.Snapshots.PriorityFixtureIDs(ctx, category, sub, tune.PreEventPriorityMinutes)
	if err != nil {
		return leagueopt.SaveStats{}, fmt.Errorf("FB priority fixtures: %w", err)
	}
	nowMS := time.Now().UnixMilli()
	plan := buildDetailPlan(fixtures, meta, priority, nowMS, tune)
	logger.InfoZ(ctx, "market_sync-fb-detail-plan",
		zap.Int("listed", len(fixtures)),
		zap.Int("fetch", len(plan.FetchIndices)),
		zap.Int("ttl_skip", plan.TTLSkipped),
		zap.Int("priority_ids", len(priority)),
		zap.String("sub_category", sub),
	)

	seen := leagueopt.NewSeen()
	for _, id := range plan.TTLKeepIDs {
		seen.Keep(id, "")
	}
	var skippedDetail atomic.Int64
	if plan.TTLSkipped > 0 {
		logger.InfoZ(ctx, "market_sync-fb-detail-ttl-skip",
			zap.Int("count", plan.TTLSkipped),
			zap.String("sub_category", sub),
		)
	}
	if plan.ColdCapped > 0 {
		logger.InfoZ(ctx, "market_sync-fb-detail-cold-capped",
			zap.Int("deferred", plan.ColdCapped),
			zap.String("sub_category", sub),
		)
	}

	detailCtx, stopDetails := context.WithCancelCause(ctx)
	defer stopDetails(nil)
	leagueopt.Each(detailCtx, concurrency, len(plan.FetchIndices), func(j int) {
		if detailCtx.Err() != nil {
			return
		}
		i := plan.FetchIndices[j]
		fixture := fixtures[i]
		if tune.DetailMinInterval > 0 {
			time.Sleep(tune.DetailMinInterval)
		}
		detail, err := s.fetchMatchDetail(detailCtx, session, fixture.ID)
		if err != nil {
			if errors.Is(err, httprepo.ErrFBMatchNotAccessible) || fbDetailUnavailable(err) {
				skippedDetail.Add(1)
				return
			}
			wrapped := fmt.Errorf("FB match %d: %w", fixture.ID, err)
			if errors.Is(err, httprepo.ErrFBRateLimited) || errors.Is(err, httprepo.ErrFBSessionExpired) {
				stopDetails(wrapped)
			} else {
				seen.Fail(wrapped)
			}
			return
		}
		if detail.ID != fixture.ID {
			seen.Fail(fmt.Errorf("FB match detail returned ID %d, expected %d", detail.ID, fixture.ID))
			return
		}
		if detail.Groups == nil {
			seen.Fail(fmt.Errorf("FB match %d: detail has no market snapshot", fixture.ID))
			return
		}
		observedAt := time.Now().UTC()
		b, err := fixtureBatch(row, fixture, detail, cfg, observedAt)
		if err != nil {
			seen.Fail(err)
			return
		}
		if err := s.Snapshots.SaveFixture(ctx, b.Fixtures[0], b.Outcomes, observedAt.UnixMilli()); err != nil {
			seen.Fail(fmt.Errorf("FB match %d: write market data: %w", fixture.ID, err))
			return
		}
		id := b.Fixtures[0].PlatformMarketID
		seen.Keep(id, "")
		for _, outcome := range b.Outcomes {
			seen.Keep(id, outcome.PlatformMarketOutcomeID)
		}
	})
	stats := seen.SaveStats()
	if n := skippedDetail.Load(); n > 0 {
		logger.InfoZ(ctx, "market_sync-fb-detail-skipped",
			zap.Int64("count", n),
			zap.String("sub_category", sub),
			zap.String("reason", "getMatchDetail HTTP 403/404 or match not exposed to session"),
		)
	}
	if err := context.Cause(detailCtx); err != nil {
		return stats, err
	}
	if err := seen.Err(); err != nil {
		return stats, err
	}
	// Fail-closed: never mass-close ACTIVE FB rows when this round did not persist any fixture
	// (empty list, session/detail outage, or all getMatchDetail skipped). Prevents map 96→0 flapping.
	if stats.Fixtures == 0 {
		logger.InfoZ(ctx, "market_sync-fb-skip-close-missing",
			zap.String("sub_category", sub),
			zap.Int("listed_fixtures", len(fixtures)),
			zap.Int64("detail_skipped_403_404", skippedDetail.Load()),
			zap.String("reason", "no fixtures saved this round"),
		)
		return stats, nil
	}
	err = s.Snapshots.CloseMissingFixtures(ctx, category, sub, seen.Fixtures(), startedAtMS)
	return stats, err
}

func parseCategory(raw string) (categoryConfig, error) {
	var cfg categoryConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil || cfg.SportID <= 0 {
		return cfg, errors.New("FB market_category.config_json requires a positive sport_id")
	}
	if len(cfg.MatchTypes) == 0 {
		// Default excludes live (1): many FB merchants return API 14010 for global in-play getList.
		cfg.MatchTypes = []int{3, 4} // today, early
	}
	for _, t := range cfg.MatchTypes {
		switch t {
		case 1, 3, 4:
		default:
			return cfg, fmt.Errorf("FB unsupported match_types value %d (use 1, 3 or 4)", t)
		}
	}
	cfg.leagueNames = make(map[int64]league, len(cfg.Items)+len(cfg.LeagueAliases))
	for source, items := range [][]league{cfg.Items, cfg.LeagueAliases} {
		ids := make(map[int64]struct{}, len(items))
		for _, item := range items {
			if item.ID <= 0 {
				return cfg, errors.New("FB market_category league_id must be positive")
			}
			if _, exists := ids[item.ID]; exists {
				return cfg, fmt.Errorf("FB duplicate league_id %d", item.ID)
			}
			ids[item.ID] = struct{}{}
			item.Name = strings.TrimSpace(item.Name)
			item.NameEn = strings.TrimSpace(item.NameEn)
			if (item.Name == "") != (item.NameEn == "") || (source == 1 && item.Name == "") {
				return cfg, fmt.Errorf("FB league_id %d needs both name and name_en for mapping", item.ID)
			}
			if item.Name != "" {
				if len([]rune(item.Name)) > 64 || len([]rune(item.NameEn)) > 128 {
					return cfg, fmt.Errorf("FB league_id %d has a name exceeding the market column length", item.ID)
				}
				cfg.leagueNames[item.ID] = item
			}
		}
	}
	return cfg, nil
}

func fbListLiveUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "API code 14010") || strings.Contains(msg, "API code 14011")
}

// fbDetailUnavailable 单场 detail 被拒（含刷新会话后仍 14010/14011），跳过不拖死整轮同步。
func fbDetailUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "API code 14010") || strings.Contains(msg, "API code 14011")
}

func (s Syncer) fetchMatchDetail(ctx context.Context, session httpentity.FBSession, matchID int64) (httpentity.FBMatch, error) {
	detail, err := s.API.GetMatchDetail(ctx, session, matchID)
	if err == nil {
		return detail, nil
	}
	if !errors.Is(err, httprepo.ErrFBSessionExpired) {
		return detail, err
	}
	fresh, serr := s.API.GetSession(ctx)
	if serr != nil {
		return detail, err
	}
	return s.API.GetMatchDetail(ctx, fresh, matchID)
}

func (s Syncer) listFixtures(ctx context.Context, session httpentity.FBSession, cfg categoryConfig) ([]httpentity.FBMatch, error) {
	leagues := cfg.Items
	if len(leagues) == 0 {
		leagues = []league{{}} // omit leagueId and request all leagues for this configured sport
	}
	var result []httpentity.FBMatch
	seen := make(map[int64]struct{})
	for _, league := range leagues {
		for _, group := range cfg.MatchTypes {
			params := httpentity.FBListMatchesParams{
				SportID: cfg.SportID, LeagueID: league.ID, Type: group,
				Size: pageSize, LanguageType: "ENG", OddsType: 1,
			}
			bucket, err := s.listBucket(ctx, session, params, seen)
			if err != nil {
				return nil, fmt.Errorf("FB list sport=%d league=%d type=%d: %w", cfg.SportID, league.ID, group, err)
			}
			result = append(result, bucket...)
		}
	}
	return result, nil
}

func (s Syncer) listBucket(ctx context.Context, session httpentity.FBSession, params httpentity.FBListMatchesParams, seen map[int64]struct{}) ([]httpentity.FBMatch, error) {
	var matches []httpentity.FBMatch
	for params.Current = 1; params.Current <= maxPages; params.Current++ {
		page, err := s.API.ListMatches(ctx, session, params)
		if err != nil {
			// Live list (type=1) is often disabled at merchant/API tier (code 14010); do not fail today/early sync.
			if params.Type == 1 && params.Current == 1 && fbListLiveUnavailable(err) {
				logger.InfoZ(ctx, "market_sync-fb-list-skip-live",
					zap.Int("sport_id", params.SportID),
					zap.Int64("league_id", params.LeagueID),
					zap.Error(err),
				)
				return nil, nil
			}
			return nil, fmt.Errorf("page %d: %w", params.Current, err)
		}
		if page.Current != 0 && page.Current != params.Current {
			return nil, fmt.Errorf("page %d: response page is %d", params.Current, page.Current)
		}
		lastPage, err := isLastPage(page, params)
		if err != nil {
			return nil, err
		}
		for _, match := range page.Records {
			if match.Type != 0 && match.Type != regular {
				continue
			}
			if match.ID <= 0 || (match.SportID > 0 && match.SportID != params.SportID) {
				return nil, fmt.Errorf("page %d: invalid match ID or sport", params.Current)
			}
			if params.LeagueID > 0 && match.League.ID != params.LeagueID {
				continue
			}
			if _, exists := seen[match.ID]; exists {
				continue
			}
			seen[match.ID] = struct{}{}
			matches = append(matches, match)
		}
		if lastPage {
			return matches, nil
		}
	}
	return nil, fmt.Errorf("FB pagination exceeded %d pages", maxPages)
}

func isLastPage(page httpentity.FBMatchPage, params httpentity.FBListMatchesParams) (bool, error) {
	if page.Total == nil && page.PageTotal == nil {
		return false, fmt.Errorf("page %d: missing total/pageTotal", params.Current)
	}
	totalPages := 0
	if page.PageTotal != nil {
		if *page.PageTotal < 0 {
			return false, fmt.Errorf("page %d: negative pageTotal", params.Current)
		}
		totalPages = *page.PageTotal
	}
	if page.Total != nil {
		if *page.Total < 0 {
			return false, fmt.Errorf("page %d: negative total", params.Current)
		}
		size := page.Size
		if size <= 0 {
			size = params.Size
		}
		if *page.Total > 0 {
			if pages := (*page.Total-1)/size + 1; pages > totalPages {
				totalPages = pages
			}
		}
	}
	if len(page.Records) == 0 && params.Current <= totalPages {
		return false, fmt.Errorf("page %d: empty records before pagination finished", params.Current)
	}
	return params.Current >= totalPages, nil
}

type snapshot struct {
	MatchID          int64       `json:"match_id"`
	LeagueID         int64       `json:"league_id"`
	MarketID         int64       `json:"market_id"`
	MarketType       int         `json:"market_type"`
	Period           int         `json:"period"`
	Selection        int         `json:"selection_type"`
	SaleStatus       int         `json:"sale_status"`
	SourceSaleStatus *int        `json:"source_sale_status"`
	QuoteAvailable   bool        `json:"quote_available"`
	Line             string      `json:"line,omitempty"`
	DecimalOdds      json.Number `json:"decimal_odds,omitempty"`
	ObservedMS       int64       `json:"observed_at_ms"`
}

func fixtureBatch(row persistententity.ConfigMarketCategory, listed, detail httpentity.FBMatch, cfg categoryConfig, observed time.Time) (batch.FixtureOutcome, error) {
	var b batch.FixtureOutcome
	if len(detail.Teams) < 2 {
		detail.Teams = listed.Teams
	}
	if detail.StartsAtMS <= 0 {
		detail.StartsAtMS = listed.StartsAtMS
	}
	if detail.League.ID <= 0 {
		detail.League = listed.League
	} else if detail.League.ID == listed.League.ID && strings.TrimSpace(detail.League.Name) == "" {
		detail.League.Name = listed.League.Name
	}
	if len(detail.Teams) != 2 || detail.StartsAtMS <= 0 || detail.League.ID <= 0 {
		return b, fmt.Errorf("FB match %d: missing teams, start time or league", listed.ID)
	}
	home := strings.TrimSpace(detail.Teams[0].Name)
	away := strings.TrimSpace(detail.Teams[1].Name)
	if home == "" || away == "" {
		return b, fmt.Errorf("FB match %d: missing team name", listed.ID)
	}
	sourceLeague := strings.TrimSpace(detail.League.Name)
	if sourceLeague == "" {
		return b, fmt.Errorf("FB match %d: missing league name", listed.ID)
	}
	competition, english := sourceLeague, sourceLeague
	league, aligned := cfg.leagueNames[detail.League.ID]
	if aligned {
		competition, english = league.Name, league.NameEn
	}
	fixtureConfig, err := json.Marshal(persistententity.FBMarketConfig{LeagueID: detail.League.ID, LeagueAligned: aligned})
	if err != nil {
		return b, err
	}
	config := string(fixtureConfig)
	fixtureID := strconv.FormatInt(detail.ID, 10)
	start := time.UnixMilli(detail.StartsAtMS).UTC().Format(time.DateTime)
	fx := &persistententity.Market{
		Platform: appcommon.PlatformFB, PlatformMarketID: fixtureID, Slug: common.StrPtr255(fixtureID),
		Name: common.StrPtr(home + " vs " + away), EventStartTime: &start,
		Status: string(prediction.MarketStatusActive), Category: common.StrPtr200(category),
		SubCategory: common.StrPtr200(strings.TrimSpace(row.SubCategory)), SportCN: common.StrPtrOptional(row.SportCN),
		League: fbNamePtr(sourceLeague, 128), Competition: fbNamePtr(competition, 64),
		CompetitionEn: fbNamePtr(english, 128), Config: &config,
	}
	ids := map[string]struct{}{}
	for _, group := range detail.Groups {
		for _, m := range group.Markets {
			for _, option := range m.Options {
				if m.ID <= 0 || option.Type <= 0 {
					continue
				}
				selection := strconv.Itoa(option.Type)
				id := strconv.FormatInt(m.ID, 10) + ":" + selection
				if _, exists := ids[id]; exists {
					continue
				}
				ids[id] = struct{}{}
				odds := option.Odds
				price, err := odds.Float64()
				if err != nil || math.IsNaN(price) || math.IsInf(price, 0) {
					odds = ""
					price = 0
				}
				saleStatus := 0
				if m.SaleStatus != nil {
					saleStatus = *m.SaleStatus
				}
				if saleStatus == 1 && price <= 1 {
					saleStatus = 0
				}
				line := option.Line
				if line == "" {
					line = m.Line
				}
				raw, err := json.Marshal(snapshot{
					MatchID: detail.ID, LeagueID: detail.League.ID, MarketID: m.ID,
					MarketType: group.MarketType, Period: group.Period,
					Selection: option.Type, SaleStatus: saleStatus, SourceSaleStatus: m.SaleStatus,
					QuoteAvailable: saleStatus == 1, Line: line,
					DecimalOdds: odds, ObservedMS: observed.UnixMilli(),
				})
				if err != nil {
					return b, fmt.Errorf("FB match %d: encode option %s: %w", detail.ID, id, err)
				}
				label := strings.TrimSpace(option.Name)
				if label == "" {
					label = strings.TrimSpace(option.Label)
				}
				if label == "" {
					label = selection
				}
				config := string(raw)
				b.AddOutcome(&persistententity.MarketOutcome{
					Platform: fx.Platform, PlatformMarketID: fixtureID, PlatformMarketOutcomeID: id,
					SelectionID: &selection, OutcomeType: outcomeType, OutcomeName: common.StrPtr(label),
					Desc: common.StrPtrOptional(group.Name), MarketName: fx.Name, Slug: fx.Slug,
					Category: fx.Category, SubCategory: fx.SubCategory, MarketStartTime: fx.EventStartTime,
					Competition: fx.Competition, CompetitionEn: fx.CompetitionEn, Config: &config,
				})
			}
		}
	}
	b.AddFixture(fx)
	return b, nil
}

// MySQL VARCHAR lengths are in characters. Trim on rune boundaries for localized league names.
func fbNamePtr(s string, limit int) *string {
	runes := []rune(s)
	if len(runes) > limit {
		s = string(runes[:limit])
	}
	return &s
}
