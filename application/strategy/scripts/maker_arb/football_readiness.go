package makerarb

import (
	"context"
	"math"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// FootballPipelineAudit §5.1 / §5.3 数据管道就绪度（market_sync + market_map + maker_arb 路由层）。
type FootballPipelineAudit struct {
	EnableCrossMarket     bool     `json:"enable_cross_market"`
	FootballWatchMapKeys  int      `json:"football_watch_map_keys"`
	Poly1X2CompleteKeys  int      `json:"poly_1x2_complete_keys"`
	SXHalf05LineKeys     int      `json:"sx_half_05_line_keys"`
	Ready51Keys          int      `json:"ready_51_keys"`
	Ready53Keys          int      `json:"ready_53_keys"`
	MakerFootballPairs   int      `json:"maker_football_pairs"`
	MakerSlotsTotal      int      `json:"maker_football_slots_total"`
	SlotsWith51Routes    int      `json:"slots_with_51_routes"`
	SlotsWith53Routes    int      `json:"slots_with_53_routes"`
	PrimaryStrategy53    int      `json:"primary_strategy_53_pairs"`
	SampleIncompleteKeys []string `json:"sample_incomplete_1x2_keys,omitempty"`
}

// FootballDataInventory 按 enrich 同源规则统计 map_key 级 §5.1 / §5.3 数据是否齐。
func FootballDataInventory(
	selected map[string]selectedKeyMeta,
	fixtures map[uint]persistententity.Market,
	outcomes []persistententity.MarketOutcome,
	cfg Config,
) FootballPipelineAudit {
	out := FootballPipelineAudit{EnableCrossMarket: cfg.EnableCrossMarket}
	if !cfg.EnableCrossMarket || len(selected) == 0 {
		return out
	}

	polyOneX2ByKey := make(map[string]*polyOneX2Set)
	sxHalf05 := make(map[string]bool)

	for i := range outcomes {
		oc := &outcomes[i]
		fx, ok := fixtures[oc.MarketRowID]
		if !ok || fx.MapKey == nil {
			continue
		}
		mk := strings.TrimSpace(*fx.MapKey)
		km, ok := selected[mk]
		if !ok || !isFootballSubCategory(km.subCategory) {
			continue
		}
		plat := strings.ToUpper(strings.TrimSpace(oc.Platform))
		oType := strings.ToLower(strings.TrimSpace(oc.OutcomeType))
		switch oType {
		case "moneyline":
			if plat == appcommon.PlatformPolymarket {
				if leg := parsePolyOneX2Leg(oc, km.subCategory); leg != nil {
					if cfg.MaxPolyDelaySec >= 0 && leg.delaySec > cfg.MaxPolyDelaySec {
						continue
					}
					set := polyOneX2ByKey[mk]
					if set == nil {
						set = &polyOneX2Set{}
						polyOneX2ByKey[mk] = set
					}
					if leg.isDraw {
						if set.draw == nil {
							set.draw = leg
						}
					} else {
						dup := false
						for _, existing := range set.teams {
							if existing.oc.YesTokenID == leg.oc.YesTokenID {
								dup = true
								break
							}
						}
						if !dup {
							set.teams = append(set.teams, leg)
						}
					}
				}
			}
		case "handicap":
			if plat == appcommon.PlatformSxbet && strings.TrimSpace(oc.PlatformMarketOutcomeID) != "" {
				_, yl, _, nl, ok := parseSXHandicap(oc)
				if ok && mathAbsHalf05(yl) && mathAbsHalf05(nl) {
					sxHalf05[mk] = true
				}
			}
		}
	}

	for mk := range selected {
		if !isFootballSubCategory(selected[mk].subCategory) {
			continue
		}
		out.FootballWatchMapKeys++
		set := polyOneX2ByKey[mk]
		complete := set != nil && set.complete()
		if complete {
			out.Poly1X2CompleteKeys++
			out.Ready51Keys++
		} else if len(out.SampleIncompleteKeys) < 5 {
			out.SampleIncompleteKeys = append(out.SampleIncompleteKeys, mk)
		}
		if sxHalf05[mk] {
			out.SXHalf05LineKeys++
		}
		if complete && sxHalf05[mk] {
			out.Ready53Keys++
		}
	}
	return out
}

func mathAbsHalf05(line float64) bool {
	const eps = 1e-6
	a := math.Abs(line)
	return a > 0.5-eps && a < 0.5+eps
}

// MergeFootballPairStats 在 maker 已构建配对列表上叠加路由槽位统计。
func MergeFootballPairStats(inv FootballPipelineAudit, pairs []QuotePair) FootballPipelineAudit {
	for _, p := range pairs {
		if !isFootballSubCategory(p.SubCategory) {
			continue
		}
		inv.MakerFootballPairs++
		has51, has53 := false, false
		inspectRoutes := func(routes []HedgeRoute) {
			for _, r := range routes {
				switch r.StrategyType {
				case persistententity.StrategyTypeOneX2YesTriple, persistententity.StrategyTypeOneX2NoTriple:
					has51 = true
				case persistententity.StrategyTypeOneX2VsHalfSpread2Leg,
					persistententity.StrategyTypeOneX2VsHalfSpread3Leg,
					persistententity.StrategyTypeOneX2NoVsHalfSpread3Leg:
					has53 = true
				}
			}
		}
		inspectRoutes(p.YesHedgeRoutes)
		inspectRoutes(p.NoHedgeRoutes)
		inv.MakerSlotsTotal += 2
		if has51 {
			inv.SlotsWith51Routes += 2
		}
		if has53 {
			inv.SlotsWith53Routes += 2
		}
		if stringsContains53(p.StrategyType) {
			inv.PrimaryStrategy53++
		}
	}
	return inv
}

func stringsContains53(strategyType string) bool {
	switch strategyType {
	case persistententity.StrategyTypeOneX2VsHalfSpread2Leg,
		persistententity.StrategyTypeOneX2VsHalfSpread3Leg,
		persistententity.StrategyTypeOneX2NoVsHalfSpread3Leg:
		return true
	default:
		return false
	}
}

// AuditFootballPipeline 从 DB 加载与 maker_arb 相同口径的配对，并输出 §5.1/§5.3 就绪度。
func AuditFootballPipeline(
	ctx context.Context,
	marketRepo persistentrepo.MarketRepo,
	outcomeRepo persistentrepo.MarketOutcomeRepo,
	platformRepo persistentrepo.PlatformRepo,
	configRepo persistentrepo.ConfigStrategyMarkerRepo,
	now time.Time,
) (FootballPipelineAudit, error) {
	cfg, err := LoadConfig(ctx, configRepo)
	if err != nil {
		return FootballPipelineAudit{}, err
	}
	bundle, err := loadQuotePairsBundle(ctx, marketRepo, outcomeRepo, platformRepo, cfg, now)
	if err != nil {
		return FootballPipelineAudit{}, err
	}
	inv := FootballDataInventory(bundle.Selected, bundle.Fixtures, bundle.Outcomes, cfg)
	return MergeFootballPairStats(inv, bundle.Pairs), nil
}