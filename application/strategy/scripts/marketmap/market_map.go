package marketmap

import (
	"context"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	cryptoPredictionEnum "github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
)

type mapMember struct {
	id       uint
	platform string
}

// crossPlatformGroupStats 跨平台对齐成功的场次组，按组内不同平台数量分桶。
type crossPlatformGroupStats struct {
	byPlatformCount map[int]int
}

func (s *crossPlatformGroupStats) add(platformCount int) {
	if platformCount < 2 {
		return
	}
	if s.byPlatformCount == nil {
		s.byPlatformCount = make(map[int]int)
	}
	s.byPlatformCount[platformCount]++
}

func (s crossPlatformGroupStats) total() int {
	n := 0
	for _, c := range s.byPlatformCount {
		n += c
	}
	return n
}

func (s crossPlatformGroupStats) countFor(platformCount int) int {
	if s.byPlatformCount == nil {
		return 0
	}
	return s.byPlatformCount[platformCount]
}

func (s crossPlatformGroupStats) notificationFields() []notification.FieldPair {
	out := []notification.FieldPair{
		{Key: "2平台组", Value: strconv.Itoa(s.countFor(2))},
		{Key: "3平台组", Value: strconv.Itoa(s.countFor(3))},
		{Key: "4平台组", Value: strconv.Itoa(s.countFor(4))},
	}
	var extra []int
	for n := range s.byPlatformCount {
		if n >= 5 {
			extra = append(extra, n)
		}
	}
	sort.Ints(extra)
	for _, n := range extra {
		out = append(out, notification.FieldPair{
			Key:   strconv.Itoa(n) + "平台组",
			Value: strconv.Itoa(s.countFor(n)),
		})
	}
	out = append(out, notification.FieldPair{Key: "跨平台组合计", Value: strconv.Itoa(s.total())})
	return out
}

// MarketMap 按 category+sub_category+competition_en 归桶，在同桶内跨 Poly / Kalshi / Predict / SXBET 对齐场次。
// FB 在相同运动、联赛内按开赛时间和队名接入；写 map_key 并置 map_verified=1。
type MarketMap struct {
	marketRepo persistentrepo.MarketRepo
	fbRepo     persistentrepo.FBMarketSnapshotRepo
}

func NewMarketMap(marketRepo persistentrepo.MarketRepo, _ persistentrepo.MarketOutcomeRepo, fbRepo persistentrepo.FBMarketSnapshotRepo) *MarketMap {
	return &MarketMap{marketRepo: marketRepo, fbRepo: fbRepo}
}

// Run 每轮重新核对全部 ACTIVE 场次，检查已映射场次和新盘口，避免已核对联赛永久跳过。
func (j *MarketMap) Run(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			notification.SendErrorLog(ctx, "market_map-Panic",
				zap.Any("panic", r),
				zap.String("stack", string(debug.Stack())))
		}
	}()
	if j.marketRepo == nil {
		notification.SendErrorLog(ctx, "market_map-no-repo")
		return
	}

	_, rows, err := j.marketRepo.List(ctx, nil, map[string]interface{}{
		"status = ?": string(cryptoPredictionEnum.MarketStatusActive),
	}, "competition asc, id asc", "")
	if err != nil {
		notification.SendErrorLog(ctx, "market_map-ListFailed", zap.Error(err))
		return
	}
	pending := 0
	for i := range rows {
		if rows[i].MapVerified == 0 {
			pending++
		}
	}

	leagues := groupMarketsByLeague(rows)
	allGrouped := make(map[fixtureGroupKey][]mapMember)
	var fbIdxs []int
	for _, lg := range leagues {
		for gk, members := range leagueFixtureGroups(rows, lg) {
			allGrouped[gk] = members
		}
		fbIdxs = append(fbIdxs, lg.fbIdxs...)
	}
	var fbMatches map[fixtureGroupKey]mapMember
	if j.fbRepo != nil {
		fbMatches = matchFBFixtures(rows, fbIdxs, allGrouped)
	}
	desired, groupStats := planMapAssignments(rows, allGrouped, fbMatches)
	updated, skippedVerified, updatedByID := j.applyMapAssignments(ctx, rows, desired)
	for _, lg := range leagues {
		groupSizes := make(map[string]int)
		leagueUpdated := 0
		for _, idx := range append(append([]int(nil), lg.idxs...), lg.fbIdxs...) {
			id := rows[idx].ID
			if key := desired[id]; key != "" {
				groupSizes[key]++
			}
			leagueUpdated += updatedByID[id]
		}
		var leagueStats crossPlatformGroupStats
		for _, size := range groupSizes {
			leagueStats.add(size)
		}
		notifyMarketMapLeagueDone(ctx, lg, leagueStats, leagueUpdated)
	}

	logger.InfoZ(ctx, "market_map-Completed",
		zap.Int("pending", pending),
		zap.Int("league_rows", len(rows)),
		zap.Int("groups_2_platform", groupStats.countFor(2)),
		zap.Int("groups_3_platform", groupStats.countFor(3)),
		zap.Int("groups_4_platform", groupStats.countFor(4)),
		zap.Int("cross_platform_groups", groupStats.total()),
		zap.Int("updated", updated),
		zap.Int("skipped_verified", skippedVerified))

	alertFields := []notification.FieldPair{
		{Key: "待核对", Value: strconv.Itoa(pending)},
		{Key: "联赛行数", Value: strconv.Itoa(len(rows))},
	}
	alertFields = append(alertFields, groupStats.notificationFields()...)
	alertFields = append(alertFields, notification.FieldPair{Key: "更新 map_key", Value: strconv.Itoa(updated)})
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "market_map 完成", alertFields)
}

type leagueMarkets struct {
	category      string
	subCategory   string
	competition   string
	competitionEn string
	scopeKey      string
	idxs          []int
	keys          map[string]struct{}
	poly          int
	kalshi        int
	predict       int
	fbIdxs        []int
}

func groupMarketsByLeague(rows []persistententity.Market) []leagueMarkets {
	byKey := make(map[string]*leagueMarkets)
	var order []string
	for i := range rows {
		comp, compEn, key, ok := platformFixtureKeyFromMarket(&rows[i])
		if !ok {
			continue
		}
		cat, sub := marketCategorySub(&rows[i])
		bucket := leagueBucketKey(cat, sub, compEn)
		if bucket == "" {
			continue
		}
		lg := byKey[bucket]
		if lg == nil {
			lg = &leagueMarkets{
				category:      cat,
				subCategory:   sub,
				competitionEn: compEn,
				scopeKey:      bucket,
				keys:          make(map[string]struct{}),
			}
			byKey[bucket] = lg
			order = append(order, bucket)
		}
		plat := strings.ToUpper(strings.TrimSpace(rows[i].Platform))
		if plat == appcommon.PlatformFB {
			lg.fbIdxs = append(lg.fbIdxs, i)
			continue
		}
		lg.idxs = append(lg.idxs, i)
		lg.keys[key] = struct{}{}
		switch plat {
		case appcommon.PlatformPolymarket:
			lg.poly++
			lg.competition = comp
		case appcommon.PlatformPredict:
			lg.predict++
			if lg.competition == "" {
				lg.competition = comp
			}
		case appcommon.PlatformKalshi:
			lg.kalshi++
			if lg.competition == "" {
				lg.competition = comp
			}
		default:
			if lg.competition == "" {
				lg.competition = comp
			}
		}
	}
	sort.Slice(order, func(i, j int) bool {
		return byKey[order[i]].competitionEn < byKey[order[j]].competitionEn
	})
	out := make([]leagueMarkets, 0, len(order))
	for _, bucket := range order {
		out = append(out, *byKey[bucket])
	}
	return out
}

func leagueFixtureGroups(rows []persistententity.Market, lg leagueMarkets) map[fixtureGroupKey][]mapMember {
	names := make(map[string]string, len(lg.idxs))
	starts := make(map[string]string, len(lg.idxs))
	for _, idx := range lg.idxs {
		m := &rows[idx]
		_, _, key, ok := platformFixtureKeyFromMarket(m)
		if !ok {
			continue
		}
		if m.Name != nil {
			names[key] = strings.TrimSpace(*m.Name)
		}
		if m.EventStartTime != nil {
			if s := strings.TrimSpace(*m.EventStartTime); s != "" {
				starts[key] = s
			}
		}
	}
	linked := linkPlatformFixtures(lg.keys, names, starts)
	grouped := make(map[fixtureGroupKey][]mapMember)
	for _, idx := range lg.idxs {
		m := &rows[idx]
		_, _, pfKey, ok := platformFixtureKeyFromMarket(m)
		if !ok {
			continue
		}
		cf := linked[pfKey]
		if cf == "" {
			cf = canonicalFixtureID(pfKey)
		}
		comp := lg.competition
		if comp == "" && m.Competition != nil {
			comp = strings.TrimSpace(*m.Competition)
		}
		gk := fixtureGroupKey{scope: lg.scopeKey, competition: comp, competitionEn: lg.competitionEn, fixtureID: cf}
		grouped[gk] = append(grouped[gk], mapMember{
			id:       m.ID,
			platform: strings.ToUpper(strings.TrimSpace(m.Platform)),
		})
	}
	return grouped
}

// planMapAssignments 统一计算候选组，再检查最终 map_key 冲突。
// 同一个 key 只能对应一个场次组，每个平台只能有一条场次。
func planMapAssignments(rows []persistententity.Market, grouped map[fixtureGroupKey][]mapMember, fbMatches map[fixtureGroupKey]mapMember) (map[uint]string, crossPlatformGroupStats) {
	byKey := make(map[string][][]mapMember)
	for gk, members := range grouped {
		if len(distinctPlatforms(members)) != len(members) {
			continue
		}
		key := buildFixtureMapKey(gk.competition, gk.fixtureID)
		if fb, ok := fbMatches[gk]; ok {
			if len(members) == 1 {
				legacy := findMarket(rows, members[0].id)
				if legacy != nil && legacy.MapVerified != 0 && legacy.MapKey != nil && strings.TrimSpace(*legacy.MapKey) != "" {
					key = *legacy.MapKey
				}
			}
			members = append(append([]mapMember(nil), members...), fb)
		}
		if len(members) < 2 || key == "" {
			continue
		}
		byKey[key] = append(byKey[key], members)
	}
	desired := make(map[uint]string)
	var stats crossPlatformGroupStats
	for key, groups := range byKey {
		if len(groups) != 1 {
			continue
		}
		for _, member := range groups[0] {
			desired[member.id] = key
		}
		stats.add(len(groups[0]))
	}
	return desired, stats
}

// applyMapAssignments 先清理失效的活跃映射，再写入本轮通过核验的映射。
// 单个活跃场次的历史 key 保留（另一平台可能已经结束）；有其他活跃场次
// 共用 key 或 key 已被有效场次占用时，失效行必须先解除映射。
func (j *MarketMap) applyMapAssignments(ctx context.Context, rows []persistententity.Market, desired map[uint]string) (updated, skippedVerified int, updatedByID map[uint]int) {
	updatedByID = make(map[uint]int)
	activeCounts := make(map[string]int)
	claimed := make(map[string]bool)
	for _, key := range desired {
		claimed[key] = true
	}
	for i := range rows {
		if key := rows[i].MapKey; key != nil {
			activeCounts[*key]++
		}
	}
	for i := range rows {
		row := &rows[i]
		if row.MapKey == nil || desired[row.ID] == *row.MapKey {
			continue
		}
		if desired[row.ID] == "" && activeCounts[*row.MapKey] < 2 && !claimed[*row.MapKey] {
			continue
		}
		applied, err := j.assignFixtureMap(ctx, row, nil)
		if err != nil || !applied {
			notification.SendErrorLog(ctx, "market_map-ClearAssignmentFailed", zap.Uint("id", row.ID), zap.Error(err))
			return
		}
		row.MapKey = nil
		row.MapVerified = 0
		updated++
		updatedByID[row.ID]++
	}
	for i := range rows {
		row := &rows[i]
		key := desired[row.ID]
		if key == "" {
			continue
		}
		needsKey, needsVerify := marketRowNeedsUpdate(row, key)
		// 已核对的场次也修复后续新增的子盘口，数据库只更新 key 不一致的行。
		applied, err := j.assignFixtureMap(ctx, row, &key)
		if err != nil {
			notification.SendErrorLog(ctx, "market_map-UpdateFailed", zap.Uint("id", row.ID), zap.String("map_key", key), zap.Error(err))
			continue
		}
		if applied {
			if needsKey || needsVerify {
				updated++
				updatedByID[row.ID]++
			} else {
				skippedVerified++
			}
		}
	}
	return
}

func (j *MarketMap) assignFixtureMap(ctx context.Context, row *persistententity.Market, key *string) (bool, error) {
	if row.Platform == appcommon.PlatformFB && j.fbRepo != nil {
		return j.fbRepo.AssignFixtureMap(ctx, row, key)
	}
	return j.marketRepo.AssignFixtureMap(ctx, row, key)
}

// marketRowNeedsUpdate 返回 (需改 map_key, 需置 map_verified)。
func marketRowNeedsUpdate(row *persistententity.Market, mapKey string) (needsKey, needsVerify bool) {
	if row == nil {
		return false, false
	}
	keyOK := row.MapKey != nil && strings.TrimSpace(*row.MapKey) == mapKey
	if !keyOK {
		needsKey = true
	}
	if row.MapVerified == 0 {
		needsVerify = true
	}
	return needsKey, needsVerify
}

func marketCategorySub(m *persistententity.Market) (category, subCategory string) {
	if m == nil {
		return "", ""
	}
	if m.Category != nil {
		category = strings.TrimSpace(*m.Category)
	}
	if m.SubCategory != nil {
		subCategory = strings.TrimSpace(*m.SubCategory)
	}
	return category, subCategory
}

func findMarket(rows []persistententity.Market, id uint) *persistententity.Market {
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i]
		}
	}
	return nil
}

func distinctPlatforms(members []mapMember) map[string]struct{} {
	out := make(map[string]struct{})
	for _, m := range members {
		if m.platform == "" {
			continue
		}
		out[m.platform] = struct{}{}
	}
	return out
}
