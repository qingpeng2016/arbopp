package makerarb

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
)

// 与 strategy_entry/watch_ws_health.go 同口径：旁路心跳判定，不进热路径。
const (
	wsStaleAfter   = 4 * time.Minute
	wsConnectGrace = 90 * time.Second
	wsHeartbeatEvery = 2 * time.Minute
)

// wsLinkHealth 单路聚合 WS 的旁路健康快照（atomic 时间戳与计数，热路径只 Store/Add，无锁零分配）。
type wsLinkHealth struct {
	lastRxUnixNano atomic.Int64
	connAtUnixNano atomic.Int64
	rxCount        atomic.Int64
}

func (h *wsLinkHealth) markConn(now time.Time) {
	if h == nil {
		return
	}
	ns := now.UnixNano()
	h.connAtUnixNano.Store(ns)
}

func (h *wsLinkHealth) touch(now time.Time) {
	if h == nil {
		return
	}
	ns := now.UnixNano()
	h.lastRxUnixNano.Store(ns)
	h.connAtUnixNano.Store(ns)
	h.rxCount.Add(1)
}

func (h *wsLinkHealth) snapshot(now time.Time) WSStreamSnapshot {
	if h == nil {
		return WSStreamSnapshot{LastRxAgeMs: -1}
	}
	lastNs := h.lastRxUnixNano.Load()
	ageMs := int64(-1)
	if lastNs > 0 {
		ageMs = now.Sub(time.Unix(0, lastNs)).Milliseconds()
		if ageMs < 0 {
			ageMs = 0
		}
	}
	return WSStreamSnapshot{
		Healthy:     h.healthy(now),
		Connected:   h.connAtUnixNano.Load() > 0,
		RxCount:     h.rxCount.Load(),
		LastRxAgeMs: ageMs,
	}
}

func (h *wsLinkHealth) healthy(now time.Time) bool {
	if h == nil {
		return false
	}
	if last := h.lastRxUnixNano.Load(); last > 0 {
		return now.Sub(time.Unix(0, last)) <= wsStaleAfter
	}
	if conn := h.connAtUnixNano.Load(); conn > 0 {
		return now.Sub(time.Unix(0, conn)) <= wsConnectGrace
	}
	return false
}

type wsHeartbeatSnapshot struct {
	Pairs            int
	MapKeys          int
	PairStratDist    string
	MultiLegPairs    int
	ActiveQuotes     int
	ActivePre        int
	ActiveLive       int
	TotalSlots       int
	ActiveStratDist  string
	PolyTokens       int
	PolySubActive    bool
	PolyHealthy      bool
	SXMarkets        int
	SXPublicActive   bool
	SXPublicHealthy  bool
	SXPrivateWant    bool
	SXPrivateActive  bool
	SXPrivateHealthy bool
	SimMode          bool
}

func formatWSRatio(ok, want int) string {
	if want <= 0 {
		return "未配置"
	}
	state := "正常"
	if ok != want {
		state = "异常"
	}
	return fmt.Sprintf("%d/%d %s", ok, want, state)
}

// notifyWatchSummaryAsync 场次增减摘要；异步发 Lark，绝不阻塞 reconcile / 热路径。
func notifyWatchSummaryAsync(ctx context.Context, removed, added, running, mapKeys int, pairDist string, multiLegPairs int) {
	if removed == 0 && added == 0 {
		return
	}
	fields := []notification.FieldPair{
		{Key: "关闭配对", Value: strconv.Itoa(removed)},
		{Key: "新增配对", Value: strconv.Itoa(added)},
		{Key: "当前在跑盘口", Value: strconv.Itoa(running)},
		{Key: "比赛场次(map_key)", Value: strconv.Itoa(mapKeys)},
		{Key: "监控盘口分布", Value: formatPairStratDist(pairDist, multiLegPairs)},
	}
	go func() {
		_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "maker_arb 场次监控", fields)
	}()
}

// notifyWSHeartbeatAsync 定时 WS 心跳汇总；异步发 Lark。
func notifyWSHeartbeatAsync(ctx context.Context, snap wsHeartbeatSnapshot) {
	fields := buildWSHeartbeatFields(snap)
	go func() {
		_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "maker_arb WS 心跳", fields)
	}()
}

func buildWSHeartbeatFields(snap wsHeartbeatSnapshot) []notification.FieldPair {
	polyOK, polyWant := 0, 0
	if snap.PolySubActive {
		polyWant = snap.Pairs
		if snap.PolyHealthy {
			polyOK = polyWant
		}
	}
	sxPubOK, sxPubWant := 0, 0
	if snap.SXPublicActive {
		sxPubWant = snap.Pairs
		if snap.SXPublicHealthy {
			sxPubOK = sxPubWant
		}
	}
	sxPrivOK, sxPrivWant := 0, 0
	if snap.SXPrivateWant {
		sxPrivWant = 1
		if snap.SXPrivateActive && snap.SXPrivateHealthy {
			sxPrivOK = 1
		}
	}

	allOK := true
	if snap.Pairs == 0 {
		allOK = false
	}
	if snap.PolySubActive && polyOK != polyWant {
		allOK = false
	}
	if snap.SXPublicActive && sxPubOK != sxPubWant {
		allOK = false
	}
	if snap.SXPrivateWant && sxPrivOK != sxPrivWant {
		allOK = false
	}

	mode := "实盘"
	if snap.SimMode {
		mode = "模拟盘"
	}
	status := "心跳正常"
	if snap.Pairs == 0 {
		status = "无监控场次"
	} else if !allOK {
		status = "有差异或异常"
	}

	sumOK := polyOK + sxPubOK + sxPrivOK
	sumWant := polyWant + sxPubWant + sxPrivWant
	totalState := "正常"
	if sumOK != sumWant || snap.Pairs == 0 {
		totalState = "异常"
	}

	totalSlots := snap.TotalSlots
	if totalSlots <= 0 && snap.Pairs > 0 {
		totalSlots = snap.Pairs * 2
	}
	activeStrat := strings.TrimSpace(snap.ActiveStratDist)
	if activeStrat == "" {
		activeStrat = "无"
	}

	return []notification.FieldPair{
		{Key: "模式", Value: mode},
		{Key: "应对配对(盘口数)", Value: strconv.Itoa(snap.Pairs)},
		{Key: "map_key数(比赛数)", Value: strconv.Itoa(snap.MapKeys)},
		{Key: "监控盘口分布", Value: formatPairStratDist(snap.PairStratDist, snap.MultiLegPairs)},
		{Key: "在挂单槽位(YES+NO)", Value: fmt.Sprintf("%d/%d (赛前 %d / 滚球 %d)", snap.ActiveQuotes, totalSlots, snap.ActivePre, snap.ActiveLive)},
		{Key: "执行策略分布", Value: activeStrat},
		{Key: "场次差异", Value: "无"},
		{Key: appcommon.PlatformPolymarket + " WS", Value: formatWSRatio(polyOK, polyWant)},
		{Key: "Poly token订阅", Value: strconv.Itoa(snap.PolyTokens)},
		{Key: appcommon.PlatformSxbet + " 公共WS", Value: formatWSRatio(sxPubOK, sxPubWant)},
		{Key: "SX market订阅", Value: strconv.Itoa(snap.SXMarkets)},
		{Key: appcommon.PlatformSxbet + " 私有WS", Value: formatWSRatio(sxPrivOK, sxPrivWant)},
		{Key: "WS 合计", Value: fmt.Sprintf("%d/%d %s", sumOK, sumWant, totalState)},
		{Key: "状态", Value: status},
	}
}

func formatPairStratDist(dist string, multiLegPairs int) string {
	dist = strings.TrimSpace(dist)
	if dist == "" {
		return "无"
	}
	if multiLegPairs > 0 {
		return fmt.Sprintf("%s (含3腿路径盘口=%d)", dist, multiLegPairs)
	}
	return dist
}

func summarizePairStrategies(pairs []QuotePair) (dist string, multiLegPairs int) {
	if len(pairs) == 0 {
		return "", 0
	}
	counts := make(map[string]int)
	for _, p := range pairs {
		counts[p.EffectiveStrategyType()]++
		hasMulti := false
		for _, r := range p.YesHedgeRoutes {
			if len(r.Legs) >= 2 {
				hasMulti = true
				break
			}
		}
		if !hasMulti {
			for _, r := range p.NoHedgeRoutes {
				if len(r.Legs) >= 2 {
					hasMulti = true
					break
				}
			}
		}
		if hasMulti {
			multiLegPairs++
		}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+strconv.Itoa(counts[k]))
	}
	return strings.Join(parts, ", "), multiLegPairs
}

func countUniqueMapKeys(pairs []QuotePair) int {
	seen := make(map[string]struct{}, len(pairs))
	for _, p := range pairs {
		mk := strings.TrimSpace(p.MapKey)
		if mk == "" {
			continue
		}
		seen[mk] = struct{}{}
	}
	return len(seen)
}

func pairHashSet(pairs []QuotePair) map[string]struct{} {
	out := make(map[string]struct{}, len(pairs))
	for _, p := range pairs {
		h := strings.TrimSpace(p.SXMarketHash)
		if h == "" {
			continue
		}
		out[h] = struct{}{}
	}
	return out
}

func diffPairSets(prev, next map[string]struct{}) (removed, added int) {
	for h := range prev {
		if _, ok := next[h]; !ok {
			removed++
		}
	}
	for h := range next {
		if _, ok := prev[h]; !ok {
			added++
		}
	}
	return removed, added
}
