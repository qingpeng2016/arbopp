package makerarb

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

var (
	reTrailingSignedNum = regexp.MustCompile(`([+-]?\d+(?:\.\d+)?)\s*$`)
	rePolySpread        = regexp.MustCompile(`(?i)spread:\s*(.+?)\s*\(([+-]?\d+(?:\.\d+)?)\)`)
	rePolyTotalOU       = regexp.MustCompile(`(?i)(?:o/u|over/under)\s*(\d+(?:\.\d+)?)`)
	rePolySlugTotal     = regexp.MustCompile(`(?i)total-(\d+)(?:pt(\d+))?$`)
	rePolySlugSpread    = regexp.MustCompile(`(?i)spread-(?:home|away)-(\d+)(?:pt(\d+))?$`)
	reSXTotalNum        = regexp.MustCompile(`(?i)\b(over|under)\s+(\d+(?:\.\d+)?)`)
)

// isStrictHalfLine 严格校验必须为 .5 半分盘口（如 ±0.5, ±1.5, 2.5, 224.5），
// 坚决剔除整数盘口（±1, 2.0 等存在走盘退款风险）与四分之一盘口（±0.25, ±0.75）。
func isStrictHalfLine(v float64) bool {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return false
	}
	absV := math.Abs(v)
	if absV < 0.5-1e-9 {
		return false
	}
	frac := absV - math.Floor(absV+1e-9)
	return math.Abs(frac-0.5) < 1e-6
}

func isFootballSubCategory(sub string) bool {
	s := strings.ToLower(strings.TrimSpace(sub))
	return s == "football" || s == "soccer"
}

type polyOneX2Leg struct {
	oc       *persistententity.MarketOutcome
	teamName string // 空串表示平局 Draw
	isDraw   bool
	negRisk  bool
	delaySec int
}

type polyOneX2Set struct {
	draw  *polyOneX2Leg
	teams []*polyOneX2Leg // 恰好 2 支队（主/客）时完整
}

func (s *polyOneX2Set) complete() bool {
	return s != nil && s.draw != nil && len(s.teams) == 2
}

// parsePolyOneX2Team 从 Poly 足球 1X2 outcome 中识别平局或队名。
func parsePolyOneX2Leg(oc *persistententity.MarketOutcome, subCategory string) *polyOneX2Leg {
	if oc == nil || strings.TrimSpace(oc.YesTokenID) == "" || strings.TrimSpace(oc.NoTokenID) == "" || oc.YesTokenID == oc.NoTokenID {
		return nil
	}
	neg, delay := EffectivePolyDelaySec(oc.Config, subCategory)
	name := strings.TrimSpace(derefStr(oc.OutcomeName))
	low := strings.ToLower(name)
	slug := strings.ToLower(strings.TrimSpace(derefStr(oc.Slug)))
	if strings.Contains(low, "draw") || strings.Contains(low, "tie") ||
		strings.HasSuffix(slug, "-draw") || strings.HasSuffix(slug, "-tie") {
		return &polyOneX2Leg{oc: oc, isDraw: true, negRisk: neg, delaySec: delay}
	}
	// 提取 "Will Galatasaray SK win on 2026-12-06?" -> "Galatasaray SK"
	team := name
	if strings.HasPrefix(low, "will ") {
		team = strings.TrimSpace(team[5:])
	}
	lowT := strings.ToLower(team)
	for _, cut := range []string{" win on ", " win?", " win ", " beat "} {
		if idx := strings.Index(lowT, cut); idx > 0 {
			team = strings.TrimSpace(team[:idx])
			break
		}
	}
	team = strings.Trim(team, " ?.")
	if team == "" {
		return nil
	}
	return &polyOneX2Leg{oc: oc, teamName: team, isDraw: false, negRisk: neg, delaySec: delay}
}

func polyLegFromOneX2(leg *polyOneX2Leg, side string) PolyHedgeLeg {
	tok := strings.TrimSpace(leg.oc.NoTokenID)
	s := "NO"
	if strings.EqualFold(side, "YES") {
		tok = strings.TrimSpace(leg.oc.YesTokenID)
		s = "YES"
	}
	return PolyHedgeLeg{
		ConditionID: strings.TrimSpace(leg.oc.PlatformMarketOutcomeID),
		TokenID:     tok,
		Side:        s,
		NegRisk:     leg.negRisk,
		DelaySec:    leg.delaySec,
	}
}

// parseSXHandicap 解析 SX Bet 让分盘两侧队名与数值（如 "Galatasaray SK -1.5" vs "Caykur Rizespor +1.5"）。
func parseSXHandicap(oc *persistententity.MarketOutcome) (yesTeam string, yesLine float64, noTeam string, noLine float64, ok bool) {
	yesLbl, noLbl := readSXLabels(oc)
	if yesLbl == "" || noLbl == "" {
		return "", 0, "", 0, false
	}
	yt, yl, yok := splitTeamAndLine(yesLbl)
	nt, nl, nok := splitTeamAndLine(noLbl)
	if !yok || !nok || yt == "" || nt == "" {
		return "", 0, "", 0, false
	}
	if math.Abs(yl+nl) > 1e-6 {
		return "", 0, "", 0, false
	}
	return yt, yl, nt, nl, true
}

func splitTeamAndLine(label string) (team string, line float64, ok bool) {
	label = strings.TrimSpace(label)
	m := reTrailingSignedNum.FindStringSubmatchIndex(label)
	if m == nil {
		return "", 0, false
	}
	numStr := label[m[2]:m[3]]
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return "", 0, false
	}
	team = strings.TrimSpace(label[:m[0]])
	if team == "" {
		return "", 0, false
	}
	return team, v, true
}

// parsePolyHandicap 解析 Polymarket 让分盘（如 "Spread: Hawks (-2.5)"）。
// Poly YES = favTeam 以 favLine 胜出，Poly NO = 对手以 -favLine 胜出。
func parsePolyHandicap(oc *persistententity.MarketOutcome) (favTeam string, favLine float64, ok bool) {
	if oc == nil || strings.TrimSpace(oc.YesTokenID) == "" || strings.TrimSpace(oc.NoTokenID) == "" || oc.YesTokenID == oc.NoTokenID {
		return "", 0, false
	}
	name := strings.TrimSpace(derefStr(oc.OutcomeName))
	if m := rePolySpread.FindStringSubmatch(name); len(m) == 3 {
		v, err := strconv.ParseFloat(m[2], 64)
		if err == nil && strings.TrimSpace(m[1]) != "" {
			return strings.TrimSpace(m[1]), v, true
		}
	}
	// 兜底：若 outcome_name 为 "TeamA (-1.5)" 无 "Spread:" 前缀
	if idx := strings.LastIndex(name, "("); idx > 0 && strings.HasSuffix(name, ")") {
		numStr := strings.TrimSpace(name[idx+1 : len(name)-1])
		if v, err := strconv.ParseFloat(numStr, 64); err == nil {
			t := strings.TrimSpace(strings.TrimPrefix(name[:idx], "Spread:"))
			if t != "" {
				return t, v, true
			}
		}
	}
	return "", 0, false
}

// parseSXTotal 解析 SX Bet 大小球盘口（如 "Over 2.5" vs "Under 2.5"）。
// flipped=false 表示 SX YES=Over, NO=Under；flipped=true 表示 SX YES=Under, NO=Over。
func parseSXTotal(oc *persistententity.MarketOutcome) (line float64, flipped bool, ok bool) {
	yesLbl, noLbl := readSXLabels(oc)
	if yesLbl == "" || noLbl == "" {
		return 0, false, false
	}
	ym := reSXTotalNum.FindStringSubmatch(yesLbl)
	nm := reSXTotalNum.FindStringSubmatch(noLbl)
	if len(ym) != 3 || len(nm) != 3 {
		return 0, false, false
	}
	yKind := strings.ToLower(ym[1])
	nKind := strings.ToLower(nm[1])
	if yKind == nKind {
		return 0, false, false
	}
	yv, err1 := strconv.ParseFloat(ym[2], 64)
	nv, err2 := strconv.ParseFloat(nm[2], 64)
	if err1 != nil || err2 != nil || math.Abs(yv-nv) > 1e-6 {
		return 0, false, false
	}
	return yv, yKind == "under", true
}

// parsePolyTotal 解析 Polymarket 大小球盘口（如 "Galatasaray SK vs. Çaykur Rizespor: O/U 2.5"）。
// Poly YES=Over, NO=Under。
func parsePolyTotal(oc *persistententity.MarketOutcome) (line float64, ok bool) {
	if oc == nil || strings.TrimSpace(oc.YesTokenID) == "" || strings.TrimSpace(oc.NoTokenID) == "" || oc.YesTokenID == oc.NoTokenID {
		return 0, false
	}
	name := strings.TrimSpace(derefStr(oc.OutcomeName))
	if m := rePolyTotalOU.FindStringSubmatch(name); len(m) == 2 {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			return v, true
		}
	}
	slug := strings.TrimSpace(derefStr(oc.Slug))
	if m := rePolySlugTotal.FindStringSubmatch(slug); len(m) >= 2 {
		raw := m[1]
		if len(m) >= 3 && m[2] != "" {
			raw += "." + m[2]
		}
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			return v, true
		}
	}
	return 0, false
}

// enrichAndAppendDeterministicArbPairs 在现有 moneyline 配对（BINARY_YES_NO）基础上，补充：
//  1. 1X2 三路 YES/NO 合成对冲路径（§5.1：ONE_X2_YES_TRIPLE / ONE_X2_NO_TRIPLE）
//  2. .5 半分让分互补套利（HANDICAP_HALF_YES_NO）
//  3. .5 半分大小球互补套利（TOTAL_HALF_YES_NO）
//  4. 足球 1X2 ↔ ±0.5 让分跨盘口 2 腿 / 3 腿 YES / 3 腿 NO 合成套利（§5.3 + 对偶）
func enrichAndAppendDeterministicArbPairs(
	pairs []QuotePair,
	selected map[string]selectedKeyMeta,
	fixtures map[uint]persistententity.Market,
	outcomes []persistententity.MarketOutcome,
	cfg Config,
) []QuotePair {
	if len(selected) == 0 || len(outcomes) == 0 {
		return pairs
	}

	// 按 map_key 索引已有的 SXMarketHash，避免重复生成相同 SX 挂单槽位
	existingByHash := make(map[string]int, len(pairs))
	for i := range pairs {
		existingByHash[pairs[i].SXMarketHash] = i
	}

	// 按 map_key 收集各类 outcome
	polyOneX2ByKey := make(map[string]*polyOneX2Set)
	sxHandicapByKey := make(map[string][]*persistententity.MarketOutcome)
	polyHandicapByKey := make(map[string][]*persistententity.MarketOutcome)
	sxTotalByKey := make(map[string][]*persistententity.MarketOutcome)
	polyTotalByKey := make(map[string][]*persistententity.MarketOutcome)

	for i := range outcomes {
		oc := &outcomes[i]
		fx, ok := fixtures[oc.MarketRowID]
		if !ok || fx.MapKey == nil {
			continue
		}
		mk := strings.TrimSpace(*fx.MapKey)
		km, ok := selected[mk]
		if !ok {
			continue
		}
		plat := strings.ToUpper(strings.TrimSpace(oc.Platform))
		oType := strings.ToLower(strings.TrimSpace(oc.OutcomeType))
		switch oType {
		case "moneyline":
			if plat == appcommon.PlatformPolymarket && isFootballSubCategory(km.subCategory) {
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
						// 避免重复添加同一支队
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
				sxHandicapByKey[mk] = append(sxHandicapByKey[mk], oc)
			} else if plat == appcommon.PlatformPolymarket && strings.TrimSpace(oc.YesTokenID) != "" && strings.TrimSpace(oc.NoTokenID) != "" {
				polyHandicapByKey[mk] = append(polyHandicapByKey[mk], oc)
			}
		case "total":
			if plat == appcommon.PlatformSxbet && strings.TrimSpace(oc.PlatformMarketOutcomeID) != "" {
				sxTotalByKey[mk] = append(sxTotalByKey[mk], oc)
			} else if plat == appcommon.PlatformPolymarket && strings.TrimSpace(oc.YesTokenID) != "" && strings.TrimSpace(oc.NoTokenID) != "" {
				polyTotalByKey[mk] = append(polyTotalByKey[mk], oc)
			}
		}
	}

	// 1. 为已有足球 1X2 BINARY_YES_NO 配对补充 §5.1 三路合成路径（ONE_X2_YES_TRIPLE + ONE_X2_NO_TRIPLE）
	if cfg.EnableCrossMarket {
		for i := range pairs {
			p := &pairs[i]
			if !isFootballSubCategory(p.SubCategory) {
				continue
			}
			set := polyOneX2ByKey[p.MapKey]
			if !set.complete() {
				continue
			}
			// 找出当前 pair 对应的那一条 Poly 1X2 leg，以及另外两条互补腿
			other1, other2, found := otherTwoPolyOneX2Legs(set, p.PolyYesTokenID)
			if !found {
				continue
			}
			// 初始化基础 2 腿路径（BINARY_YES_NO）
			yesBase := p.RoutesForSide(true)
			noBase := p.RoutesForSide(false)
			// 当 SX BuyYes 对应 Poly YES 赛果（!PolyFlipped）：
			//   - SX BuyYes 买中该赛果 -> 买另外两项的 YES 构成 ONE_X2_YES_TRIPLE（赔付 1.0）
			//   - SX BuyNo 买中"非该赛果" -> 买另外两项的 NO 构成 ONE_X2_NO_TRIPLE（赔付 2.0）
			yesTriple := HedgeRoute{
				StrategyType:     persistententity.StrategyTypeOneX2YesTriple,
				PayoutMultiplier: 1.0,
				Legs:             []PolyHedgeLeg{polyLegFromOneX2(other1, "YES"), polyLegFromOneX2(other2, "YES")},
			}
			noTriple := HedgeRoute{
				StrategyType:     persistententity.StrategyTypeOneX2NoTriple,
				PayoutMultiplier: 2.0,
				Legs:             []PolyHedgeLeg{polyLegFromOneX2(other1, "NO"), polyLegFromOneX2(other2, "NO")},
			}
			if !p.PolyFlipped {
				p.YesHedgeRoutes = append(yesBase, yesTriple)
				p.NoHedgeRoutes = append(noBase, noTriple)
			} else {
				p.YesHedgeRoutes = append(yesBase, noTriple)
				p.NoHedgeRoutes = append(noBase, yesTriple)
			}
		}
	}

	// 2. .5 半分让分互补套利（HANDICAP_HALF_YES_NO）
	if cfg.EnableHalfHandicap {
		for mk, km := range selected {
			sxList := sxHandicapByKey[mk]
			polyList := polyHandicapByKey[mk]
			if len(sxList) == 0 || len(polyList) == 0 {
				continue
			}
			for _, sxOC := range sxList {
				sxHash := strings.TrimSpace(sxOC.PlatformMarketOutcomeID)
				if _, exists := existingByHash[sxHash]; exists {
					continue
				}
				yt, yl, nt, nl, ok := parseSXHandicap(sxOC)
				if !ok || !isStrictHalfLine(yl) {
					continue
				}
				for _, polyOC := range polyList {
					favTeam, favLine, pok := parsePolyHandicap(polyOC)
					if !pok || !isStrictHalfLine(favLine) {
						continue
					}
					neg, delay := EffectivePolyDelaySec(polyOC.Config, km.subCategory)
					if cfg.MaxPolyDelaySec >= 0 && delay > cfg.MaxPolyDelaySec {
						continue
					}
					flipped, aligned := alignHalfHandicap(yt, yl, nt, nl, favTeam, favLine)
					if !aligned {
						continue
					}
					vol := km.volume
					if vol <= 0 && polyOC.VolumeTotal != nil && *polyOC.VolumeTotal > 0 {
						vol = *polyOC.VolumeTotal
					}
					pair := QuotePair{
						MapKey:          mk,
						Category:        km.category,
						SubCategory:     km.subCategory,
						EventStartTime:  km.startTime,
						HasEventStart:   km.hasStart,
						EventEndTime:    km.endTime,
						HasEventEnd:     km.hasEnd,
						Volume:          vol,
						GroupKey:        fmt.Sprintf("%s|handicap_%.1f", mk, favLine),
						SXMarketHash:    sxHash,
						SXOutcomeID:     sxOC.ID,
						SXMarketRowID:   sxOC.MarketRowID,
						PolyConditionID: strings.TrimSpace(polyOC.PlatformMarketOutcomeID),
						PolyOutcomeID:   polyOC.ID,
						PolyMarketRowID: polyOC.MarketRowID,
						PolyYesTokenID:  strings.TrimSpace(polyOC.YesTokenID),
						PolyNoTokenID:   strings.TrimSpace(polyOC.NoTokenID),
						PolyFlipped:     flipped,
						PolyNegRisk:     neg,
						PolyDelaySec:    delay,
						MarketName:      derefStr(polyOC.MarketName),
						OutcomeName:     derefStr(polyOC.OutcomeName),
						StrategyType:    persistententity.StrategyTypeHandicapHalfYesNo,
					}
					existingByHash[sxHash] = len(pairs)
					pairs = append(pairs, pair)
					break
				}
			}
		}
	}

	// 3. .5 半分大小球互补套利（TOTAL_HALF_YES_NO）
	if cfg.EnableHalfTotal {
		for mk, km := range selected {
			sxList := sxTotalByKey[mk]
			polyList := polyTotalByKey[mk]
			if len(sxList) == 0 || len(polyList) == 0 {
				continue
			}
			for _, sxOC := range sxList {
				sxHash := strings.TrimSpace(sxOC.PlatformMarketOutcomeID)
				if _, exists := existingByHash[sxHash]; exists {
					continue
				}
				sxLine, sxFlipped, ok := parseSXTotal(sxOC)
				if !ok || !isStrictHalfLine(sxLine) {
					continue
				}
				for _, polyOC := range polyList {
					polyLine, pok := parsePolyTotal(polyOC)
					if !pok || !isStrictHalfLine(polyLine) || math.Abs(sxLine-polyLine) > 1e-6 {
						continue
					}
					neg, delay := EffectivePolyDelaySec(polyOC.Config, km.subCategory)
					if cfg.MaxPolyDelaySec >= 0 && delay > cfg.MaxPolyDelaySec {
						continue
					}
					vol := km.volume
					if vol <= 0 && polyOC.VolumeTotal != nil && *polyOC.VolumeTotal > 0 {
						vol = *polyOC.VolumeTotal
					}
					pair := QuotePair{
						MapKey:          mk,
						Category:        km.category,
						SubCategory:     km.subCategory,
						EventStartTime:  km.startTime,
						HasEventStart:   km.hasStart,
						EventEndTime:    km.endTime,
						HasEventEnd:     km.hasEnd,
						Volume:          vol,
						GroupKey:        fmt.Sprintf("%s|total_%.1f", mk, polyLine),
						SXMarketHash:    sxHash,
						SXOutcomeID:     sxOC.ID,
						SXMarketRowID:   sxOC.MarketRowID,
						PolyConditionID: strings.TrimSpace(polyOC.PlatformMarketOutcomeID),
						PolyOutcomeID:   polyOC.ID,
						PolyMarketRowID: polyOC.MarketRowID,
						PolyYesTokenID:  strings.TrimSpace(polyOC.YesTokenID),
						PolyNoTokenID:   strings.TrimSpace(polyOC.NoTokenID),
						PolyFlipped:     sxFlipped,
						PolyNegRisk:     neg,
						PolyDelaySec:    delay,
						MarketName:      derefStr(polyOC.MarketName),
						OutcomeName:     derefStr(polyOC.OutcomeName),
						StrategyType:    persistententity.StrategyTypeTotalHalfYesNo,
					}
					existingByHash[sxHash] = len(pairs)
					pairs = append(pairs, pair)
					break
				}
			}
		}
	}

	// 4. 足球 1X2 ↔ ±0.5 让分跨盘口套利（§5.3 两腿 + 三腿 YES + 三腿 NO 对偶）
	if cfg.EnableCrossMarket {
		for mk, km := range selected {
			if !isFootballSubCategory(km.subCategory) {
				continue
			}
			set := polyOneX2ByKey[mk]
			if !set.complete() {
				continue
			}
			for _, sxOC := range sxHandicapByKey[mk] {
				yt, yl, nt, nl, ok := parseSXHandicap(sxOC)
				if !ok || math.Abs(math.Abs(yl)-0.5) > 1e-6 || math.Abs(math.Abs(nl)-0.5) > 1e-6 {
					continue
				}
				// 识别 -0.5 队（MinusTeam）与 +0.5 队（PlusTeam）
				yesIsMinus := yl < 0 // true: SX BuyYes = MinusTeam -0.5, BuyNo = PlusTeam +0.5
				minusTeam, plusTeam := yt, nt
				if !yesIsMinus {
					minusTeam, plusTeam = nt, yt
				}
				// 将 MinusTeam / PlusTeam 精确对齐到 Poly 1X2 的两支队
				minusLeg, otherLeg, matched := matchTwoPolyTeams(set, minusTeam, plusTeam)
				if !matched {
					continue
				}
				drawLeg := set.draw

				// 构造 -0.5 侧（等价于 MinusTeam 胜）的对冲路径：
				//   - 2 腿（§5.3）：Poly MinusTeam NO（赔付 1.0）
				//   - 3 腿 YES（§5.3）：Poly Draw YES + Poly OtherTeam YES（赔付 1.0）
				minusSideRoutes := []HedgeRoute{
					{
						StrategyType:     persistententity.StrategyTypeOneX2VsHalfSpread2Leg,
						PayoutMultiplier: 1.0,
						Legs:             []PolyHedgeLeg{polyLegFromOneX2(minusLeg, "NO")},
					},
					{
						StrategyType:     persistententity.StrategyTypeOneX2VsHalfSpread3Leg,
						PayoutMultiplier: 1.0,
						Legs:             []PolyHedgeLeg{polyLegFromOneX2(drawLeg, "YES"), polyLegFromOneX2(otherLeg, "YES")},
					},
				}
				// 构造 +0.5 侧（等价于 MinusTeam 不胜 = 平局或 OtherTeam 胜）的对冲路径：
				//   - 2 腿（§5.3）：Poly MinusTeam YES（赔付 1.0）
				//   - 3 腿 NO 对偶（§5.1×§5.3）：Poly Draw NO + Poly OtherTeam NO（赔付 2.0）
				plusSideRoutes := []HedgeRoute{
					{
						StrategyType:     persistententity.StrategyTypeOneX2VsHalfSpread2Leg,
						PayoutMultiplier: 1.0,
						Legs:             []PolyHedgeLeg{polyLegFromOneX2(minusLeg, "YES")},
					},
					{
						StrategyType:     persistententity.StrategyTypeOneX2NoVsHalfSpread3Leg,
						PayoutMultiplier: 2.0,
						Legs:             []PolyHedgeLeg{polyLegFromOneX2(drawLeg, "NO"), polyLegFromOneX2(otherLeg, "NO")},
					},
				}

				yesRoutes, noRoutes := minusSideRoutes, plusSideRoutes
				flipped := false
				if !yesIsMinus {
					yesRoutes, noRoutes = plusSideRoutes, minusSideRoutes
					flipped = true
				}

				sxHash := strings.TrimSpace(sxOC.PlatformMarketOutcomeID)
				if idx, exists := existingByHash[sxHash]; exists {
					// 若该 SX ±0.5 盘口已作为 HANDICAP_HALF_YES_NO 存在，直接把 1X2 跨盘口路径并入候选！
					p := &pairs[idx]
					p.YesHedgeRoutes = append(p.RoutesForSide(true), yesRoutes...)
					p.NoHedgeRoutes = append(p.RoutesForSide(false), noRoutes...)
					continue
				}

				vol := km.volume
				if vol <= 0 && minusLeg.oc.VolumeTotal != nil && *minusLeg.oc.VolumeTotal > 0 {
					vol = *minusLeg.oc.VolumeTotal
				}
				pair := QuotePair{
					MapKey:          mk,
					Category:        km.category,
					SubCategory:     km.subCategory,
					EventStartTime:  km.startTime,
					HasEventStart:   km.hasStart,
					EventEndTime:    km.endTime,
					HasEventEnd:     km.hasEnd,
					Volume:          vol,
					GroupKey:        fmt.Sprintf("%s|cross_1x2_spread_%s", mk, strings.ToLower(strings.Join(normalizeTeamTokens(minusTeam), "_"))),
					SXMarketHash:    sxHash,
					SXOutcomeID:     sxOC.ID,
					SXMarketRowID:   sxOC.MarketRowID,
					PolyConditionID: strings.TrimSpace(minusLeg.oc.PlatformMarketOutcomeID),
					PolyOutcomeID:   minusLeg.oc.ID,
					PolyMarketRowID: minusLeg.oc.MarketRowID,
					PolyYesTokenID:  strings.TrimSpace(minusLeg.oc.YesTokenID),
					PolyNoTokenID:   strings.TrimSpace(minusLeg.oc.NoTokenID),
					PolyFlipped:     flipped,
					PolyNegRisk:     minusLeg.negRisk,
					PolyDelaySec:    minusLeg.delaySec,
					MarketName:      derefStr(minusLeg.oc.MarketName),
					OutcomeName:     derefStr(sxOC.OutcomeName),
					StrategyType:    persistententity.StrategyTypeOneX2VsHalfSpread2Leg,
					YesHedgeRoutes:  yesRoutes,
					NoHedgeRoutes:   noRoutes,
				}
				existingByHash[sxHash] = len(pairs)
				pairs = append(pairs, pair)
			}
		}
	}

	return pairs
}

func alignHalfHandicap(sxYesTeam string, sxYesLine float64, sxNoTeam string, sxNoLine float64, polyFavTeam string, polyFavLine float64) (flipped bool, ok bool) {
	scoreYes := teamNameMatchScore(sxYesTeam, polyFavTeam)
	scoreNo := teamNameMatchScore(sxNoTeam, polyFavTeam)
	// Case 1: SX YES 队 == Poly favTeam 且让分线一致 -> 同向（flipped=false）
	if math.Abs(sxYesLine-polyFavLine) < 1e-6 && scoreYes > 0 && scoreYes > scoreNo {
		return false, true
	}
	// Case 2: SX NO 队 == Poly favTeam 且让分线一致 -> 反向（flipped=true）
	if math.Abs(sxNoLine-polyFavLine) < 1e-6 && scoreNo > 0 && scoreNo > scoreYes {
		return true, true
	}
	return false, false
}

func otherTwoPolyOneX2Legs(set *polyOneX2Set, targetYesToken string) (*polyOneX2Leg, *polyOneX2Leg, bool) {
	if !set.complete() {
		return nil, nil, false
	}
	all := []*polyOneX2Leg{set.teams[0], set.draw, set.teams[1]}
	others := make([]*polyOneX2Leg, 0, 2)
	matched := false
	for _, leg := range all {
		if strings.TrimSpace(leg.oc.YesTokenID) == strings.TrimSpace(targetYesToken) {
			matched = true
		} else {
			others = append(others, leg)
		}
	}
	if !matched || len(others) != 2 {
		return nil, nil, false
	}
	return others[0], others[1], true
}

func matchTwoPolyTeams(set *polyOneX2Set, minusTeam, plusTeam string) (minusLeg, otherLeg *polyOneX2Leg, ok bool) {
	if !set.complete() {
		return nil, nil, false
	}
	t0, t1 := set.teams[0], set.teams[1]
	s0m := teamNameMatchScore(minusTeam, t0.teamName)
	s1p := teamNameMatchScore(plusTeam, t1.teamName)
	s1m := teamNameMatchScore(minusTeam, t1.teamName)
	s0p := teamNameMatchScore(plusTeam, t0.teamName)

	dir0Valid := s0m > 0 && s1p > 0
	dir1Valid := s1m > 0 && s0p > 0
	dir0Score := s0m + s1p
	dir1Score := s1m + s0p

	if dir0Valid && (!dir1Valid || dir0Score > dir1Score) {
		return t0, t1, true
	}
	if dir1Valid && (!dir0Valid || dir1Score > dir0Score) {
		return t1, t0, true
	}
	return nil, nil, false
}
