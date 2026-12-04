package makerarb

import (
	"context"
	"fmt"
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

// wsLinkHealth 单路聚合 WS 的旁路健康快照（atomic 时间戳，热路径只 Store）。
type wsLinkHealth struct {
	lastRxUnixNano atomic.Int64
	connAtUnixNano atomic.Int64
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
	Pairs           int
	MapKeys         int
	PolyTokens      int
	PolySubActive   bool
	PolyHealthy     bool
	SXMarkets       int
	SXPublicActive  bool
	SXPublicHealthy bool
	SXPrivateWant   bool
	SXPrivateActive bool
	SXPrivateHealthy bool
	SimMode         bool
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
func notifyWatchSummaryAsync(ctx context.Context, removed, added, running int) {
	if removed == 0 && added == 0 {
		return
	}
	fields := []notification.FieldPair{
		{Key: "关闭配对", Value: strconv.Itoa(removed)},
		{Key: "新增配对", Value: strconv.Itoa(added)},
		{Key: "当前在跑", Value: strconv.Itoa(running)},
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

	return []notification.FieldPair{
		{Key: "模式", Value: mode},
		{Key: "应对配对", Value: strconv.Itoa(snap.Pairs)},
		{Key: "map_key数", Value: strconv.Itoa(snap.MapKeys)},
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
