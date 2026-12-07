package makerarb

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketmap"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// QuotePair 一组已对齐的「SX Bet 挂单腿 ↔ Polymarket 对冲腿」同赛果配对。
// 约定：
//   - 当 PolyFlipped=false（如足球 1X2、同向 2-Way）：SX BuyYes ↔ Poly NO；SX BuyNo ↔ Poly YES
//   - 当 PolyFlipped=true（如 NBA：Poly=Away vs Home，SX=Home vs Away）：SX BuyYes ↔ Poly YES；SX BuyNo ↔ Poly NO
type QuotePair struct {
	MapKey         string
	Category       string
	SubCategory    string
	EventStartTime time.Time
	HasEventStart  bool
	EventEndTime   time.Time
	HasEventEnd    bool
	Volume         float64
	GroupKey       string

	SXMarketHash  string
	SXOutcomeID   uint
	SXMarketRowID uint

	PolyConditionID string
	PolyOutcomeID   uint
	PolyMarketRowID uint
	PolyYesTokenID  string
	PolyNoTokenID   string
	PolyFlipped     bool // true 表示 Poly YES 队 == SX NO 队（如 NBA 客vs主 vs SX 主vs客），对冲侧自动翻转
	PolyNegRisk     bool
	PolyDelaySec    int // 0=无滚球延迟（如NBA），1=1秒，3=3秒
	MarketName      string
	OutcomeName     string

	// StrategyType 主套利策略常量（BINARY_YES_NO / HANDICAP_HALF_YES_NO / TOTAL_HALF_YES_NO / ONE_X2_VS_HALF_SPREAD_2LEG 等）。
	StrategyType string
	// YesHedgeRoutes / NoHedgeRoutes 绑定到 SX BuyYes / BuyNo 的全部可选必然事件对冲路径（含 2 腿及 3 腿合成路径）。
	YesHedgeRoutes []HedgeRoute
	NoHedgeRoutes  []HedgeRoute
}

// IsLive 判断给定时刻该比赛是否已进入滚球阶段。
func (p QuotePair) IsLive(now time.Time) bool {
	if !p.HasEventStart {
		return false
	}
	return !now.UTC().Before(p.EventStartTime.UTC())
}

// HedgeTokenForSide 返回 SX 某方向成交后，需要去 Polymarket 买入的对冲 token 及 Poly 真实方向（YES/NO）。
func (p QuotePair) HedgeTokenForSide(sxBuyYes bool) (tokenID string, polySide string) {
	buyPolyNo := sxBuyYes
	if p.PolyFlipped {
		buyPolyNo = !buyPolyNo
	}
	if buyPolyNo {
		return p.PolyNoTokenID, "NO"
	}
	return p.PolyYesTokenID, "YES"
}

// AccountCreds SX Bet 与 Polymarket 实盘发单账号凭据。
type AccountCreds struct {
	SX     httpentity.SxbetAccount
	SXOK   bool
	Poly   httpentity.PolymarketAccount
	PolyOK bool
}

var blockedSubCategories = map[string]bool{
	"tennis": true, // 网球退赛规则各交易所口径差异极大，Maker 套利黑名单
}

// IsBlockedSubCategory 检查是否命中结算规则黑名单。
func IsBlockedSubCategory(sub string) bool {
	return blockedSubCategories[strings.ToLower(strings.TrimSpace(sub))]
}

// ReadPolyConfigMeta 从 Polymarket market_outcome.config JSON 提取 negRisk 与滚球延迟秒数。
func ReadPolyConfigMeta(cfg *string) (negRisk bool, delaySec int) {
	neg, delay, _ := parsePolyConfigMeta(cfg)
	return neg, delay
}

// EffectivePolyDelaySec 提取 Polymarket negRisk 与生效滚球延迟秒数：
// 若 config 中未显式记录 secondsDelay/takerDelayMs，则按品类给保守默认延迟，防止延迟过滤与模拟盘失效。
func EffectivePolyDelaySec(cfg *string, subCategory string) (negRisk bool, delaySec int) {
	neg, delay, explicit := parsePolyConfigMeta(cfg)
	if explicit {
		return neg, delay
	}
	return neg, defaultPolyDelayBySubCategory(subCategory)
}

func defaultPolyDelayBySubCategory(subCategory string) int {
	switch strings.ToLower(strings.TrimSpace(subCategory)) {
	case "basketball", "nba":
		return 0
	case "esports", "cricket":
		return 3
	default:
		// 足球、NFL、NHL、MMA 等保守默认 1 秒滚球延迟
		return 1
	}
}

func parsePolyConfigMeta(cfg *string) (negRisk bool, delaySec int, hasExplicitDelay bool) {
	if cfg == nil || strings.TrimSpace(*cfg) == "" {
		return false, 0, false
	}
	var body struct {
		NegRisk      bool  `json:"negRisk"`
		IsNegRisk    *bool `json:"isNegRisk"`
		SecondsDelay *int  `json:"secondsDelay"`
		TakerDelayMs *int  `json:"takerDelayMs"`
		Trading      *struct {
			SecondsDelay *int `json:"secondsDelay"`
			TakerDelayMs *int `json:"takerDelayMs"`
		} `json:"trading"`
	}
	if err := json.Unmarshal([]byte(*cfg), &body); err != nil {
		return false, 0, false
	}
	negRisk = body.NegRisk
	if body.IsNegRisk != nil {
		negRisk = *body.IsNegRisk
	}
	if body.TakerDelayMs != nil {
		hasExplicitDelay = true
		if *body.TakerDelayMs > 0 {
			delaySec = int(math.Ceil(float64(*body.TakerDelayMs) / 1000.0))
		}
	} else if body.Trading != nil && body.Trading.TakerDelayMs != nil {
		hasExplicitDelay = true
		if *body.Trading.TakerDelayMs > 0 {
			delaySec = int(math.Ceil(float64(*body.Trading.TakerDelayMs) / 1000.0))
		}
	} else if body.SecondsDelay != nil {
		hasExplicitDelay = true
		if *body.SecondsDelay > 0 {
			delaySec = *body.SecondsDelay
		}
	} else if body.Trading != nil && body.Trading.SecondsDelay != nil {
		hasExplicitDelay = true
		if *body.Trading.SecondsDelay > 0 {
			delaySec = *body.Trading.SecondsDelay
		}
	}
	return negRisk, delaySec, hasExplicitDelay
}

var eventTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05Z",
}

func parseEventTimeUTC(raw *string) (time.Time, bool) {
	if raw == nil {
		return time.Time{}, false
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range eventTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	// 只写了日期时，结算取当天最后一秒，避免当天晚场成交被记成“开赛前已结束”。
	if len(s) == 10 {
		if t, err := time.Parse("2006-01-02", s); err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

type selectedKeyMeta struct {
	mapKey      string
	category    string
	subCategory string
	startTime   time.Time
	hasStart    bool
	endTime     time.Time
	hasEnd      bool
	volume      float64
	rowIDs      []uint
}

func selectEligibleKeys(fixtures map[uint]persistententity.Market, cfg Config, now time.Time) map[string]selectedKeyMeta {
	nowU := now.UTC()
	byKey := map[string][]persistententity.Market{}
	for _, fx := range fixtures {
		if fx.MapVerified != 1 || fx.MapKey == nil {
			continue
		}
		mk := strings.TrimSpace(*fx.MapKey)
		if mk == "" {
			continue
		}
		if !cfg.WatchCategories.Allows(derefStr(fx.Category), derefStr(fx.SubCategory)) {
			continue
		}
		if IsBlockedSubCategory(derefStr(fx.SubCategory)) {
			continue
		}
		plat := strings.ToUpper(strings.TrimSpace(fx.Platform))
		if plat != appcommon.PlatformSxbet && plat != appcommon.PlatformPolymarket {
			continue
		}
		byKey[mk] = append(byKey[mk], fx)
	}

	metas := make([]selectedKeyMeta, 0, len(byKey))
	for mk, rows := range byKey {
		hasSX, hasPoly := false, false
		var start time.Time
		hasStart := false
		var end time.Time
		hasEnd := false
		outOfEnd := false
		var vol float64
		var cat, sub string
		rowIDs := make([]uint, 0, len(rows))
		for _, r := range rows {
			p := strings.ToUpper(strings.TrimSpace(r.Platform))
			if p == appcommon.PlatformSxbet {
				hasSX = true
			}
			if p == appcommon.PlatformPolymarket {
				hasPoly = true
			}
			rowIDs = append(rowIDs, r.ID)
			if cat == "" {
				cat = derefStr(r.Category)
			}
			if sub == "" {
				sub = derefStr(r.SubCategory)
			}
			if r.VolumeTotal != nil && *r.VolumeTotal > 0 {
				vol += *r.VolumeTotal
			} else if r.Volume24hr != nil && *r.Volume24hr > 0 {
				vol += *r.Volume24hr
			}
			if t, ok := parseEventTimeUTC(r.EventStartTime); ok {
				if !hasStart || t.Before(start) {
					start, hasStart = t, true
				}
			}
			if endAt, ok := parseEventTimeUTC(r.EventEndTime); ok {
				if !hasEnd || endAt.After(end) {
					end, hasEnd = endAt, true
				}
				if cfg.EndEventScanMinutes > 0 && !endAt.Add(time.Duration(cfg.EndEventScanMinutes)*time.Minute).After(nowU) {
					outOfEnd = true
				}
			}
		}
		if !hasSX || !hasPoly || outOfEnd {
			continue
		}
		if !cfg.AllowPreEvent && !cfg.AllowLiveEvent {
			continue
		}
		if hasStart {
			isLive := !nowU.Before(start)
			if !isLive && !cfg.AllowPreEvent {
				continue
			}
			if isLive && !cfg.AllowLiveEvent {
				continue
			}
			// 若未填 EventEndTime，以开赛时间 + EndEventScanMinutes 作为赛后退出兜底
			if cfg.EndEventScanMinutes > 0 && !start.Add(time.Duration(cfg.EndEventScanMinutes)*time.Minute).After(nowU) {
				continue
			}
		}
		if cfg.PreEventScanMinutes > 0 {
			if !hasStart {
				continue
			}
			if start.After(nowU.Add(time.Duration(cfg.PreEventScanMinutes) * time.Minute)) {
				continue
			}
		}
		metas = append(metas, selectedKeyMeta{
			mapKey:      mk,
			category:    cat,
			subCategory: sub,
			startTime:   start,
			hasStart:    hasStart,
			endTime:     end,
			hasEnd:      hasEnd,
			volume:      vol,
			rowIDs:      rowIDs,
		})
	}

	sort.Slice(metas, func(i, j int) bool {
		if metas[i].volume != metas[j].volume {
			return metas[i].volume > metas[j].volume
		}
		// 成交额均为空时按开赛时间临近度排序（正在滚球/即将开赛优先），避免按 map_key 字母序随意截断
		if metas[i].hasStart != metas[j].hasStart {
			return metas[i].hasStart
		}
		if metas[i].hasStart && !metas[i].startTime.Equal(metas[j].startTime) {
			return metas[i].startTime.Before(metas[j].startTime)
		}
		return metas[i].mapKey < metas[j].mapKey
	})
	if cfg.MaxGroups > 0 && len(metas) > cfg.MaxGroups {
		metas = metas[:cfg.MaxGroups]
	}
	selected := make(map[string]selectedKeyMeta, len(metas))
	for _, m := range metas {
		selected[m.mapKey] = m
	}
	return selected
}

// readSXLabels 读取 SX Bet outcome 的 yes_label / no_label（优先 config JSON，兜底解析 outcome_name）。
func readSXLabels(oc *persistententity.MarketOutcome) (yesLabel, noLabel string) {
	if oc == nil {
		return "", ""
	}
	if oc.Config != nil && strings.TrimSpace(*oc.Config) != "" {
		var body struct {
			YesLabel string `json:"yes_label"`
			NoLabel  string `json:"no_label"`
		}
		if json.Unmarshal([]byte(*oc.Config), &body) == nil {
			yesLabel = strings.TrimSpace(body.YesLabel)
			noLabel = strings.TrimSpace(body.NoLabel)
		}
	}
	if yesLabel != "" && noLabel != "" {
		return yesLabel, noLabel
	}
	name := stripBracketTag(derefStr(oc.OutcomeName))
	if a, b, ok := splitVersus(name); ok {
		if yesLabel == "" {
			yesLabel = a
		}
		if noLabel == "" {
			noLabel = b
		}
	}
	return yesLabel, noLabel
}

// isSXThreeWay1X2 判断 SX Bet 盘口是否为三项胜平负（[1X2] / "Not ..." 互补盘），而非平局退款 2-Way [Moneyline]。
func isSXThreeWay1X2(oc *persistententity.MarketOutcome) bool {
	if oc == nil {
		return false
	}
	lowName := strings.ToLower(derefStr(oc.OutcomeName))
	if strings.Contains(lowName, "[1x2]") {
		return true
	}
	_, noLbl := readSXLabels(oc)
	lowNo := strings.ToLower(strings.TrimSpace(noLbl))
	if strings.HasPrefix(lowNo, "not ") {
		return true
	}
	return strings.Contains(lowName, " vs not ") || strings.Contains(lowName, " vs. not ")
}

// isPolyThreeWayMarket 判断 Polymarket 盘口是否为三项胜平负（Will X win / end in a draw / negRisk=true）。
func isPolyThreeWayMarket(oc *persistententity.MarketOutcome, negRisk bool, subCategory string) bool {
	if negRisk {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(subCategory), "football") || strings.EqualFold(strings.TrimSpace(subCategory), "soccer") {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(derefStr(oc.OutcomeName)))
	return strings.HasPrefix(low, "will ") || strings.Contains(low, "end in a draw") || strings.Contains(low, " win on ")
}

// readPolyTwoWayLabels 读取 Polymarket 2-Way 盘口的 YES / NO 队名（如 "Nets vs. Bulls" -> Nets, Bulls）。
func readPolyTwoWayLabels(oc *persistententity.MarketOutcome) (yesLabel, noLabel string) {
	if oc == nil {
		return "", ""
	}
	if oc.Config != nil && strings.TrimSpace(*oc.Config) != "" {
		var body struct {
			YesLabel string   `json:"yes_label"`
			NoLabel  string   `json:"no_label"`
			Outcomes []string `json:"outcomes"`
		}
		if json.Unmarshal([]byte(*oc.Config), &body) == nil {
			if strings.TrimSpace(body.YesLabel) != "" && strings.TrimSpace(body.NoLabel) != "" {
				return strings.TrimSpace(body.YesLabel), strings.TrimSpace(body.NoLabel)
			}
			if len(body.Outcomes) == 2 && strings.TrimSpace(body.Outcomes[0]) != "" && strings.TrimSpace(body.Outcomes[1]) != "" {
				o0 := strings.TrimSpace(body.Outcomes[0])
				o1 := strings.TrimSpace(body.Outcomes[1])
				if !strings.EqualFold(o0, "yes") && !strings.EqualFold(o1, "no") {
					return o0, o1
				}
			}
		}
	}
	if a, b, ok := splitVersus(stripBracketTag(derefStr(oc.OutcomeName))); ok {
		return a, b
	}
	if a, b, ok := splitVersus(stripBracketTag(derefStr(oc.MarketName))); ok {
		return a, b
	}
	return "", ""
}

func stripBracketTag(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, "["); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

func splitVersus(s string) (string, string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false
	}
	low := strings.ToLower(s)
	for _, sep := range []string{" vs. ", " vs ", " v ", " @ "} {
		if idx := strings.Index(low, sep); idx > 0 {
			left := strings.TrimSpace(s[:idx])
			right := strings.TrimSpace(s[idx+len(sep):])
			if left != "" && right != "" {
				return left, right, true
			}
		}
	}
	return "", "", false
}

func normalizeTeamTokens(s string) []string {
	s = strings.ToLower(strings.TrimSpace(s))
	var buf strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			buf.WriteRune(r)
		} else {
			buf.WriteByte(' ')
		}
	}
	raw := strings.Fields(buf.String())
	stop := map[string]bool{"fc": true, "cf": true, "sc": true, "ac": true, "sk": true, "fk": true, "afc": true, "the": true}
	out := make([]string, 0, len(raw))
	for _, w := range raw {
		if len(w) <= 1 || stop[w] {
			continue
		}
		out = append(out, w)
	}
	if len(out) == 0 {
		return raw
	}
	return out
}

// teamNameMatchScore 返回两个队名之间的匹配程度（0=不匹配，越大越确定）。
// 能准确对齐如 "Nets" ↔ "Brooklyn Nets"、"76ers" ↔ "Philadelphia 76ers"、"Trail Blazers" ↔ "Portland Trail Blazers"。
func teamNameMatchScore(a, b string) int {
	ta := normalizeTeamTokens(a)
	tb := normalizeTeamTokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	sa := strings.Join(ta, " ")
	sb := strings.Join(tb, " ")
	if sa == sb {
		return 100
	}
	if strings.Contains(sa, sb) || strings.Contains(sb, sa) {
		return 80
	}
	setB := make(map[string]bool, len(tb))
	for _, w := range tb {
		setB[w] = true
	}
	common := 0
	for _, w := range ta {
		if setB[w] {
			common++
		}
	}
	if common == 0 {
		return 0
	}
	minLen := len(ta)
	if len(tb) < minLen {
		minLen = len(tb)
	}
	// 所有短名 token 均命中（如 "Trail Blazers" ⊂ "Portland Trail Blazers"）
	if common == minLen {
		return 60 + common*5
	}
	return common * 10
}

// alignPairDirection 严格校验 SX Bet 与 Polymarket 的规则一致性与 YES/NO 方向对齐。
// 返回 (polyFlipped, ok)：
//   - 若规则不一致（如足球 SX 2-Way [Moneyline] vs Poly 3-Way [1X2]）或 2-Way 队名无法明确判定方向，返回 ok=false 拒配！
func alignPairDirection(sx, poly *persistententity.MarketOutcome, polyNegRisk bool, subCategory string) (polyFlipped bool, ok bool) {
	isThreeWay := isPolyThreeWayMarket(poly, polyNegRisk, subCategory)
	sx1x2 := isSXThreeWay1X2(sx)

	if isThreeWay {
		// 足球/3-Way 盘口：SX 必须严格是 [1X2]（禁止 2-Way 平局退款 [Moneyline] 混入！）
		if !sx1x2 {
			return false, false
		}
		yesLbl, noLbl := readSXLabels(sx)
		lowYes := strings.ToLower(strings.TrimSpace(yesLbl))
		lowNo := strings.ToLower(strings.TrimSpace(noLbl))
		if strings.HasPrefix(lowYes, "not ") && !strings.HasPrefix(lowNo, "not ") {
			return true, true
		}
		return false, true
	}

	// 2-Way 独赢盘（如 NBA/NFL/NHL）：SX 不能是 1X2，且必须通过队名明确判定 YES/NO 同向或反向
	if sx1x2 {
		return false, false
	}
	sxYes, sxNo := readSXLabels(sx)
	polyYes, polyNo := readPolyTwoWayLabels(poly)
	if sxYes == "" || sxNo == "" || polyYes == "" || polyNo == "" {
		return false, false
	}
	sameA := teamNameMatchScore(sxYes, polyYes)
	sameB := teamNameMatchScore(sxNo, polyNo)
	flipA := teamNameMatchScore(sxYes, polyNo)
	flipB := teamNameMatchScore(sxNo, polyYes)

	sameValid := sameA > 0 && sameB > 0
	flipValid := flipA > 0 && flipB > 0
	sameTotal := sameA + sameB
	flipTotal := flipA + flipB

	if sameValid && (!flipValid || sameTotal > flipTotal) {
		return false, true
	}
	if flipValid && (!sameValid || flipTotal > sameTotal) {
		return true, true
	}
	// 方向存在歧义，宁可不挂单，绝不盲猜造成同向双倍裸奔！
	return false, false
}

// BuildQuotePairs 从已加载的 market 与 market_outcome 构建过滤后的 SXBET↔POLYMARKET 配对列表。
// 纯内存逻辑，便于单元测试直接验证全部过滤与配对边界。
func BuildQuotePairs(
	fixtures map[uint]persistententity.Market,
	outcomes []persistententity.MarketOutcome,
	cfg Config,
	now time.Time,
) []QuotePair {
	selected := selectEligibleKeys(fixtures, cfg, now)
	if len(selected) == 0 {
		return nil
	}

	// 按 map_key + OutcomeGroupKeyForWatch 收集候选（每桶保留所有 SX 候选，防止足球 2-Way [Moneyline] 挤占 [1X2]！）
	type bucket struct {
		meta     selectedKeyMeta
		sxList   []*persistententity.MarketOutcome
		poly     *persistententity.MarketOutcome
		gkey     string
		extraVol float64
	}
	buckets := map[string]*bucket{}
	for i := range outcomes {
		oc := &outcomes[i]
		// 仅配对 moneyline（胜平负/独赢）盘口，防止 handicap/total 等不同规则盘口混入
		if !strings.EqualFold(strings.TrimSpace(oc.OutcomeType), "moneyline") {
			continue
		}
		fx, ok := fixtures[oc.MarketRowID]
		if !ok || fx.MapKey == nil {
			continue
		}
		mk := strings.TrimSpace(*fx.MapKey)
		km, ok := selected[mk]
		if !ok {
			continue
		}
		isThreeWaySide := false
		switch strings.ToUpper(strings.TrimSpace(oc.Platform)) {
		case appcommon.PlatformSxbet:
			isThreeWaySide = isSXThreeWay1X2(oc)
			// 足球/3-Way 赛事中，SX 的 2-Way [Moneyline]（平局退款 DNB）直接丢弃，绝不允许混入！
			if !isThreeWaySide && (strings.EqualFold(strings.TrimSpace(km.subCategory), "football") || strings.EqualFold(strings.TrimSpace(km.subCategory), "soccer")) {
				continue
			}
		case appcommon.PlatformPolymarket:
			neg, _ := ReadPolyConfigMeta(oc.Config)
			isThreeWaySide = isPolyThreeWayMarket(oc, neg, km.subCategory)
		default:
			continue
		}

		var gkey string
		if isThreeWaySide {
			gkey = marketmap.OutcomeGroupKeyForWatch(oc, mk)
			if gkey == "" {
				continue
			}
		} else {
			// 2-Way 独赢盘（如 NBA/NFL/NHL）：一场比赛每所仅有一条 moneyline，
			// 不能用左队名分桶（Poly 是客 vs 主、SX 是主 vs 客，左队名相反会导致全部漏配），
			// 统一归入 2way_moneyline 桶后再由 alignPairDirection 严格按双队名对齐方向！
			gkey = mk + "|2way_moneyline"
		}
		bkKey := mk + "|" + gkey
		b := buckets[bkKey]
		if b == nil {
			b = &bucket{meta: km, gkey: gkey}
			buckets[bkKey] = b
		}
		if oc.VolumeTotal != nil && *oc.VolumeTotal > 0 {
			b.extraVol += *oc.VolumeTotal
		} else if oc.Volume24hr != nil && *oc.Volume24hr > 0 {
			b.extraVol += *oc.Volume24hr
		}
		switch strings.ToUpper(strings.TrimSpace(oc.Platform)) {
		case appcommon.PlatformSxbet:
			if strings.TrimSpace(oc.PlatformMarketOutcomeID) != "" {
				b.sxList = append(b.sxList, oc)
			}
		case appcommon.PlatformPolymarket:
			if b.poly == nil && strings.TrimSpace(oc.YesTokenID) != "" && strings.TrimSpace(oc.NoTokenID) != "" && oc.YesTokenID != oc.NoTokenID {
				b.poly = oc
			}
		}
	}

	pairs := make([]QuotePair, 0, len(buckets))
	for _, b := range buckets {
		if b.poly == nil || len(b.sxList) == 0 {
			continue
		}
		negRisk, delaySec := EffectivePolyDelaySec(b.poly.Config, b.meta.subCategory)
		// 仅在已配置 max_poly_delay_sec >= 0 时过滤超限市场
		if cfg.MaxPolyDelaySec >= 0 && delaySec > cfg.MaxPolyDelaySec {
			continue
		}
		var matchedSX *persistententity.MarketOutcome
		var polyFlipped bool
		for _, cand := range b.sxList {
			if flipped, ok := alignPairDirection(cand, b.poly, negRisk, b.meta.subCategory); ok {
				matchedSX = cand
				polyFlipped = flipped
				break
			}
		}
		if matchedSX == nil {
			continue
		}
		vol := b.meta.volume
		if vol <= 0 && b.extraVol > 0 {
			vol = b.extraVol
		}
		pairs = append(pairs, QuotePair{
			MapKey:          b.meta.mapKey,
			Category:        b.meta.category,
			SubCategory:     b.meta.subCategory,
			EventStartTime:  b.meta.startTime,
			HasEventStart:   b.meta.hasStart,
			EventEndTime:    b.meta.endTime,
			HasEventEnd:     b.meta.hasEnd,
			Volume:          vol,
			GroupKey:        b.gkey,
			SXMarketHash:    strings.TrimSpace(matchedSX.PlatformMarketOutcomeID),
			SXOutcomeID:     matchedSX.ID,
			SXMarketRowID:   matchedSX.MarketRowID,
			PolyConditionID: strings.TrimSpace(b.poly.PlatformMarketOutcomeID),
			PolyOutcomeID:   b.poly.ID,
			PolyMarketRowID: b.poly.MarketRowID,
			PolyYesTokenID:  strings.TrimSpace(b.poly.YesTokenID),
			PolyNoTokenID:   strings.TrimSpace(b.poly.NoTokenID),
			PolyFlipped:     polyFlipped,
			PolyNegRisk:     negRisk,
			PolyDelaySec:    delaySec,
			MarketName:      derefStr(b.poly.MarketName),
			OutcomeName:     derefStr(b.poly.OutcomeName),
			StrategyType:    persistententity.StrategyTypeBinaryYesNo,
		})
	}
	// 追加 .5 半分让分、.5 半分大小球、1X2 三路合成（§5.1）与 1X2↔±0.5 让分跨盘口套利（§5.3 + 对偶）
	pairs = enrichAndAppendDeterministicArbPairs(pairs, selected, fixtures, outcomes, cfg)
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].Volume != pairs[j].Volume {
			return pairs[i].Volume > pairs[j].Volume
		}
		if pairs[i].HasEventStart != pairs[j].HasEventStart {
			return pairs[i].HasEventStart
		}
		if pairs[i].HasEventStart && !pairs[i].EventStartTime.Equal(pairs[j].EventStartTime) {
			return pairs[i].EventStartTime.Before(pairs[j].EventStartTime)
		}
		if pairs[i].MapKey != pairs[j].MapKey {
			return pairs[i].MapKey < pairs[j].MapKey
		}
		return pairs[i].SXMarketHash < pairs[j].SXMarketHash
	})
	return pairs
}

// quotePairsBundle 与 LoadQuotePairsFromDB 同源加载结果，供 FootballPipeline 审计复用。
type quotePairsBundle struct {
	Pairs    []QuotePair
	Selected map[string]selectedKeyMeta
	Fixtures map[uint]persistententity.Market
	Outcomes []persistententity.MarketOutcome
}

func loadQuotePairsBundle(
	ctx context.Context,
	marketRepo persistentrepo.MarketRepo,
	outcomeRepo persistentrepo.MarketOutcomeRepo,
	platformRepo persistentrepo.PlatformRepo,
	cfg Config,
	now time.Time,
) (quotePairsBundle, error) {
	var empty quotePairsBundle
	if marketRepo == nil || outcomeRepo == nil {
		return empty, nil
	}
	if platformRepo != nil {
		_, plats, err := platformRepo.List(ctx, nil, map[string]interface{}{
			"status = ?": "ACTIVE",
			"slug IN ?":  []string{appcommon.PlatformSxbet, appcommon.PlatformPolymarket},
		}, "id asc", "")
		if err != nil {
			return empty, err
		}
		hasSX, hasPoly := false, false
		for _, p := range plats {
			switch strings.ToUpper(strings.TrimSpace(p.Slug)) {
			case appcommon.PlatformSxbet:
				hasSX = true
			case appcommon.PlatformPolymarket:
				hasPoly = true
			}
		}
		if !hasSX || !hasPoly {
			return empty, nil
		}
	}
	_, marketRows, err := marketRepo.List(ctx, nil, map[string]interface{}{
		"status = ?":       "ACTIVE",
		"map_verified = ?": 1,
		"map_key <> ?":     "",
		"platform IN ?":    []string{appcommon.PlatformSxbet, appcommon.PlatformPolymarket},
	}, "map_key asc, platform asc, id asc", "")
	if err != nil {
		return empty, err
	}
	fixtures := make(map[uint]persistententity.Market, len(marketRows))
	for i := range marketRows {
		if marketRows[i].MapKey == nil || strings.TrimSpace(*marketRows[i].MapKey) == "" {
			continue
		}
		fixtures[marketRows[i].ID] = marketRows[i]
	}
	selected := selectEligibleKeys(fixtures, cfg, now)
	if len(selected) == 0 {
		return empty, nil
	}
	rowIDs := make([]uint, 0, len(selected)*2)
	for _, m := range selected {
		rowIDs = append(rowIDs, m.rowIDs...)
	}
	const chunkSize = 200
	var allOutcomes []persistententity.MarketOutcome
	outcomeTypes := []string{"moneyline"}
	if cfg.EnableHalfHandicap || cfg.EnableCrossMarket {
		outcomeTypes = append(outcomeTypes, "handicap")
	}
	if cfg.EnableHalfTotal {
		outcomeTypes = append(outcomeTypes, "total")
	}
	for i := 0; i < len(rowIDs); i += chunkSize {
		end := i + chunkSize
		if end > len(rowIDs) {
			end = len(rowIDs)
		}
		_, list, err := outcomeRepo.List(ctx, nil, map[string]interface{}{
			"market_row_id IN ?": rowIDs[i:end],
			"outcome_type IN ?":  outcomeTypes,
		}, "id asc", "")
		if err != nil {
			return empty, err
		}
		allOutcomes = append(allOutcomes, list...)
	}
	return quotePairsBundle{
		Pairs:    BuildQuotePairs(fixtures, allOutcomes, cfg, now),
		Selected: selected,
		Fixtures: fixtures,
		Outcomes: allOutcomes,
	}, nil
}

// LoadQuotePairsFromDB 从数据库加载已核对的 SXBET↔POLYMARKET 配对列表（仅拉 SXBET+POLYMARKET，低延迟）。
func LoadQuotePairsFromDB(
	ctx context.Context,
	marketRepo persistentrepo.MarketRepo,
	outcomeRepo persistentrepo.MarketOutcomeRepo,
	platformRepo persistentrepo.PlatformRepo,
	cfg Config,
	now time.Time,
) ([]QuotePair, error) {
	bundle, err := loadQuotePairsBundle(ctx, marketRepo, outcomeRepo, platformRepo, cfg, now)
	if err != nil {
		return nil, err
	}
	return bundle.Pairs, nil
}

// LoadAccountCreds 加载 ACTIVE 的 SX Bet 与 Polymarket 账号凭据（与 strategy_entry 字段口径一致）。
func LoadAccountCreds(ctx context.Context, accountRepo persistentrepo.AccountRepo) (AccountCreds, error) {
	var out AccountCreds
	if accountRepo == nil {
		return out, nil
	}
	_, list, err := accountRepo.List(ctx, nil, map[string]interface{}{"status = ?": "ACTIVE"}, "id asc", "")
	if err != nil {
		return out, err
	}
	for _, a := range list {
		switch strings.ToUpper(strings.TrimSpace(a.Platform)) {
		case appcommon.PlatformSxbet:
			if out.SXOK {
				continue
			}
			acc := httpentity.SxbetAccount{
				APIKey:       derefStr(a.APIKey),
				PrivateKey:   derefStr(a.PrivateKeyEnc),
				EOAAddress:   derefStr(a.EoaAddress),
				ProxyAddress: derefStr(a.ProxyAddress),
			}
			if acc.APIKey != "" && acc.PrivateKey != "" && acc.ProxyAddress != "" {
				out.SX = acc
				out.SXOK = true
			}
		case appcommon.PlatformPolymarket:
			if out.PolyOK {
				continue
			}
			sig := 0
			if a.SignatureType != nil {
				sig = *a.SignatureType
			}
			acc := httpentity.PolymarketAccount{
				APIKey:        derefStr(a.APIKey),
				APISecret:     derefStr(a.APISecretEnc),
				APIPassphrase: derefStr(a.APIPassphraseEnc),
				EOAAddress:    derefStr(a.EoaAddress),
				ProxyAddress:  derefStr(a.ProxyAddress),
				PrivateKey:    derefStr(a.PrivateKeyEnc),
				SignatureType: sig,
			}
			if acc.APIKey != "" && acc.APISecret != "" && acc.APIPassphrase != "" && acc.PrivateKey != "" && (acc.ProxyAddress != "" || acc.EOAAddress != "") {
				out.Poly = acc
				out.PolyOK = true
			}
		}
	}
	return out, nil
}
