package fbapp

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// UpcomingService 从本地 market 表查询未来 N 小时内开赛的场次（全平台、全运动）。
type UpcomingService struct {
	Markets persistentrepo.MarketRepo
}

func NewUpcomingService(markets persistentrepo.MarketRepo) *UpcomingService {
	return &UpcomingService{Markets: markets}
}

// UpcomingMatch 单场比赛摘要。
type UpcomingMatch struct {
	MatchID    string `json:"match_id,omitempty"`  // platform_market_id（便于收藏接口）
	MapKey     string `json:"map_key,omitempty"`
	Platform   string `json:"platform,omitempty"`
	SportCN    string `json:"sport_cn,omitempty"`
	SubCategory string `json:"sub_category,omitempty"`
	LeagueName string `json:"league_name"`
	MatchName  string `json:"match_name"`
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

// List 返回 UTC 现在起 hours 小时内仍未开赛的场次（读库，不调用 FB HTTP）。
func (s *UpcomingService) List(ctx context.Context, hours float64) (UpcomingResult, error) {
	out := UpcomingResult{OK: false, Hours: hours, Matches: []UpcomingMatch{}}
	if hours <= 0 || hours > 168 {
		out.Reason = "hours must be in (0, 168]"
		return out, fmt.Errorf("%s", out.Reason)
	}
	if s == nil || s.Markets == nil {
		out.Reason = "market repo not configured"
		return out, nil
	}

	rows, err := s.Markets.ListEventStartWithinUTC(ctx, hours)
	if err != nil {
		out.Reason = err.Error()
		return out, err
	}
	picked := dedupeMarkets(rows)
	matches := make([]UpcomingMatch, 0, len(picked))
	for _, m := range picked {
		matches = append(matches, marketToUpcoming(m))
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].StartAtUTC != matches[j].StartAtUTC {
			return matches[i].StartAtUTC < matches[j].StartAtUTC
		}
		return matches[i].MapKey < matches[j].MapKey
	})

	out.OK = true
	out.Count = len(matches)
	out.Matches = matches
	return out, nil
}

func marketToUpcoming(m persistententity.Market) UpcomingMatch {
	league := firstNonEmpty(ptrStr(m.Competition), ptrStr(m.CompetitionEn), ptrStr(m.League), ptrStr(m.SubCategory))
	name := ptrStr(m.Name)
	if name == "" {
		name = ptrStr(m.Desc)
	}
	start := strings.TrimSpace(ptrStr(m.EventStartTime))
	return UpcomingMatch{
		MatchID:     strings.TrimSpace(m.PlatformMarketID),
		MapKey:      strings.TrimSpace(ptrStr(m.MapKey)),
		Platform:    strings.TrimSpace(m.Platform),
		SportCN:     ptrStr(m.SportCN),
		SubCategory: ptrStr(m.SubCategory),
		LeagueName:  league,
		MatchName:   name,
		StartAtUTC:  normalizeEventStartUTC(start),
	}
}

func dedupeMarkets(rows []persistententity.Market) []persistententity.Market {
	byKey := make(map[string]persistententity.Market, len(rows))
	var orphans []persistententity.Market
	for _, m := range rows {
		mk := strings.TrimSpace(ptrStr(m.MapKey))
		if mk == "" {
			orphans = append(orphans, m)
			continue
		}
		prev, ok := byKey[mk]
		if !ok || platformRank(m.Platform) < platformRank(prev.Platform) {
			byKey[mk] = m
		}
	}
	out := make([]persistententity.Market, 0, len(byKey)+len(orphans))
	for _, m := range byKey {
		out = append(out, m)
	}
	out = append(out, orphans...)
	return out
}

func platformRank(p string) int {
	switch strings.ToUpper(strings.TrimSpace(p)) {
	case appcommon.PlatformFB:
		return 0
	case appcommon.PlatformPolymarket:
		return 1
	case appcommon.PlatformKalshi:
		return 2
	case appcommon.PlatformPredict:
		return 3
	case appcommon.PlatformSxbet:
		return 4
	default:
		return 9
	}
}

func ptrStr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func normalizeEventStartUTC(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	s := strings.Replace(strings.Split(raw, ".")[0], "Z", "", 1)
	s = strings.Replace(s, "T", " ", 1)
	for _, ly := range layouts {
		if t, err := time.Parse(ly, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.UTC); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return raw
}