package noderisk

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderoute"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// Guard 节点 relay 风控：断链、内网 RTT、镜像 BOOK 活性。热路径 Allow 无锁读。
type Guard struct {
	ctx        context.Context
	cancel     context.CancelFunc
	nodeCode   string
	prof       *noderoute.Profile
	threshold  persistentrepo.ConfigStrategyThresholdRepo
	statRepo   persistentrepo.StatKVRepo
	cfg        atomic.Value // Config
	platforms  []string
	startedAt  time.Time
	hubPing    func() // 每轮评估前发 PING（由 Hub.PingPeers 注入）

	mu          sync.RWMutex
	plat        map[string]*platState
	lastAlertAt map[string]time.Time
}

type platState struct {
	platform      string
	tripped       bool
	reason        string
	connUp        bool
	peerLinks     int // 入站+出站 TCP 计数，避免单连接断开误熔断
	lastBookRx    time.Time
	gotBook       bool
	lastRTT       time.Duration
	lastRTTAt     time.Time
	rttStatsOn    bool
	rttMinMs      float64
	rttMaxMs      float64
	rttSumMs      float64
	rttCount      int64
	okStreak      int
	lastTripAt    time.Time
	tripExtra     map[string]string // 熔断时详情，重复 Lark 沿用
}

func NewGuard(parent context.Context, prof *noderoute.Profile, threshold persistentrepo.ConfigStrategyThresholdRepo, nodeCode string) *Guard {
	if prof == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	g := &Guard{
		ctx:         ctx,
		cancel:      cancel,
		nodeCode:    strings.TrimSpace(nodeCode),
		prof:        prof,
		threshold:   threshold,
		startedAt:   time.Now(),
		plat:        map[string]*platState{},
		lastAlertAt: map[string]time.Time{},
	}
	g.cfg.Store(LoadConfig(ctx, threshold))
	g.platforms = mirrorPlatforms(prof)
	for _, p := range g.platforms {
		g.plat[p] = &platState{platform: p}
	}
	return g
}

func mirrorPlatforms(prof *noderoute.Profile) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, e := range prof.Edges {
		p := strings.ToUpper(strings.TrimSpace(e.MirrorPlatform))
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// SetPeerPing 每 risk_relay_check_interval_sec 一轮评估前调用（不在此处占带宽推 BOOK）。
func (g *Guard) SetPeerPing(fn func()) {
	if g == nil {
		return
	}
	g.hubPing = fn
}

// Start 周期评估 + 配置刷新（周期 = risk_relay_check_interval_sec）。
func (g *Guard) Start() {
	if g == nil {
		return
	}
	go g.run()
}

func (g *Guard) Stop() {
	if g == nil || g.cancel == nil {
		return
	}
	g.cancel()
}

func (g *Guard) Config() Config {
	if g == nil {
		return defaultConfig()
	}
	v := g.cfg.Load()
	if v == nil {
		return defaultConfig()
	}
	return v.(Config)
}

func (g *Guard) Reload(ctx context.Context) {
	if g == nil || g.threshold == nil {
		return
	}
	g.cfg.Store(LoadConfig(ctx, g.threshold))
}

// Allow 镜像/对端平台是否允许参与策略（本机官方平台恒 true）。
func (g *Guard) Allow(platform string) bool {
	if g == nil || g.prof == nil {
		return true
	}
	platform = strings.ToUpper(strings.TrimSpace(platform))
	if g.prof.IsLocalPlatform(platform) {
		return true
	}
	if !g.Config().Enabled {
		return true
	}
	if g.prof.EdgeForPlatform(platform) == nil {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	st, ok := g.plat[platform]
	if !ok {
		return true
	}
	return !st.tripped
}

// Hub 回调 ------------------------------------------------------------------

func (g *Guard) OnPeerConnUp(remoteAddr string) {
	plat := g.prof.PlatformForPeerAddr(remoteAddr)
	if plat == "" {
		return
	}
	cfg := g.Config()
	g.mu.Lock()
	st := g.platState(plat)
	st.peerLinks++
	st.connUp = st.peerLinks > 0
	g.mu.Unlock()
	if cfg.Enabled {
		g.bumpOK(plat)
	}
}

func (g *Guard) OnPeerConnDown(remoteAddr string) {
	plat := g.prof.PlatformForPeerAddr(remoteAddr)
	if plat == "" {
		return
	}
	cfg := g.Config()
	g.mu.Lock()
	st := g.platState(plat)
	if st.peerLinks > 0 {
		st.peerLinks--
	}
	st.connUp = st.peerLinks > 0
	links := st.peerLinks
	g.mu.Unlock()
	if cfg.Enabled && links == 0 {
		g.trip(plat, "risk_peer_tcp_down", map[string]string{"peer": remoteAddr})
	}
}

func (g *Guard) OnPeerRTT(remoteAddr string, rtt time.Duration) {
	plat := g.prof.PlatformForPeerAddr(remoteAddr)
	if plat == "" {
		return
	}
	g.recordRTTSample(plat, rtt)
}

// RecordMirrorBook 对端推送的镜像簿到达（任意 TCP 方向）。
func (g *Guard) RecordMirrorBook(platform string) {
	if g == nil {
		return
	}
	platform = strings.ToUpper(strings.TrimSpace(platform))
	now := time.Now()
	g.mu.Lock()
	st := g.platState(platform)
	st.lastBookRx = now
	st.gotBook = true
	g.mu.Unlock()
}

func (g *Guard) platState(platform string) *platState {
	st, ok := g.plat[platform]
	if !ok {
		st = &platState{platform: platform}
		g.plat[platform] = st
	}
	return st
}

func (g *Guard) run() {
	var ticker *time.Ticker
	stopTick := func() {
		if ticker != nil {
			ticker.Stop()
			ticker = nil
		}
	}
	defer stopTick()
	resetTick := func() {
		stopTick()
		d := g.Config().CheckInterval
		if d <= 0 {
			d = 60 * time.Second
		}
		ticker = time.NewTicker(d)
	}
	g.Reload(g.ctx)
	resetTick()
	g.riskCycle()

	for {
		if ticker == nil {
			resetTick()
		}
		select {
		case <-g.ctx.Done():
			return
		case <-ticker.C:
			prev := g.Config().CheckInterval
			g.riskCycle()
			if d := g.Config().CheckInterval; d > 0 && d != prev {
				resetTick()
			}
		}
	}
}

// riskCycle 一轮风控：读 DB 阈值 → PING（测 RTT）→ evaluate（含 RTT/BOOK/连接）。
func (g *Guard) riskCycle() {
	g.Reload(g.ctx)
	pingAt := time.Now()
	if g.hubPing != nil {
		g.hubPing()
	}
	g.waitRTTAfterPing(pingAt, 3*time.Second)
	g.evaluate()
	g.flushRTTStatsAsync()
}

// waitRTTAfterPing 探活 PING 后等待 PONG，避免用上一轮 inflated RTT 评估。
func (g *Guard) waitRTTAfterPing(pingAt time.Time, maxWait time.Duration) {
	if maxWait <= 0 {
		return
	}
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		all := true
		for _, plat := range g.platforms {
			g.mu.RLock()
			st, ok := g.plat[plat]
			fresh := ok && st != nil && !st.lastRTTAt.IsZero() && st.lastRTTAt.After(pingAt)
			g.mu.RUnlock()
			if !fresh {
				all = false
				break
			}
		}
		if all && len(g.platforms) > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (g *Guard) evaluate() {
	cfg := g.Config()
	if !cfg.Enabled {
		return
	}
	now := time.Now()
	grace := cfg.BookStale
	if grace <= 0 {
		grace = 120 * time.Second
	}

	for _, plat := range g.platforms {
		g.mu.Lock()
		st := g.platState(plat)
		tripped := st.tripped
		gotBook := st.gotBook
		lastBook := st.lastBookRx
		connUp := st.connUp
		rtt := st.lastRTT
		g.mu.Unlock()

		stale := false
		if gotBook {
			stale = now.Sub(lastBook) > cfg.BookStale
		} else if now.Sub(g.startedAt) > grace {
			stale = true
		}
		if stale && !tripped {
			reason := "risk_book_push_stale"
			extra := map[string]string{
				"stale_sec": strconv.FormatInt(int64(cfg.BookStale.Seconds()), 10),
			}
			if !connUp && !gotBook {
				reason = "risk_peer_unreachable"
				extra["conn"] = "down"
			}
			g.trip(plat, reason, extra)
			continue
		}

		if !tripped && rtt > 0 && rtt > cfg.MaxRTT {
			g.trip(plat, "risk_rtt_high", map[string]string{
				"rtt_ms": formatMs(rtt),
				"max_ms": formatMs(cfg.MaxRTT),
			})
			continue
		}

		if tripped {
			g.repeatAlertWhileTripped(plat)
			ok := connUp && !stale && (rtt == 0 || rtt <= cfg.MaxRTT)
			if ok {
				g.bumpOK(plat)
			}
		}
	}
}

func (g *Guard) bumpOK(platform string) {
	cfg := g.Config()
	g.mu.Lock()
	st := g.platState(platform)
	if !st.tripped {
		st.okStreak = 0
		g.mu.Unlock()
		return
	}
	st.okStreak++
	need := cfg.RecoverOKSamples
	if need <= 0 {
		need = 3
	}
	if st.okStreak >= need && st.connUp {
		g.mu.Unlock()
		g.recover(platform)
		return
	}
	g.mu.Unlock()
}

func (g *Guard) trip(platform, reason string, extra map[string]string) {
	g.mu.Lock()
	st := g.platState(platform)
	if st.tripped && st.reason == reason {
		g.mu.Unlock()
		return
	}
	was := st.tripped
	st.tripped = true
	st.reason = reason
	st.okStreak = 0
	st.lastTripAt = time.Now()
	st.tripExtra = cloneStringMap(extra)
	g.mu.Unlock()

	if was {
		return
	}
	g.alert(platform, false, reason, extra)
}

func (g *Guard) recover(platform string) {
	g.mu.Lock()
	st := g.platState(platform)
	if !st.tripped {
		g.mu.Unlock()
		return
	}
	prevReason := st.reason
	st.tripped = false
	st.reason = ""
	st.okStreak = 0
	st.tripExtra = nil
	g.mu.Unlock()
	g.alert(platform, true, prevReason, nil)
}

// repeatAlertWhileTripped 熔断未恢复期间按 risk_relay_alert_repeat_sec 重复 Lark（首次仍由 trip 触发）。
func (g *Guard) repeatAlertWhileTripped(platform string) {
	g.mu.Lock()
	st := g.platState(platform)
	if !st.tripped || st.reason == "" {
		g.mu.Unlock()
		return
	}
	reason := st.reason
	extra := cloneStringMap(st.tripExtra)
	g.mu.Unlock()
	g.alert(platform, false, reason, extra)
}

func (g *Guard) alert(platform string, recovered bool, reason string, extra map[string]string) {
	cfg := g.Config()
	g.mu.Lock()
	last := g.lastAlertAt[platform]
	if !recovered && !last.IsZero() && time.Since(last) < cfg.AlertRepeat {
		g.mu.Unlock()
		return
	}
	if !recovered {
		g.lastAlertAt[platform] = time.Now()
	}
	g.mu.Unlock()

	title := relayAlertMessage(recovered, reason)
	fields := []notification.FieldPair{
		{Key: "node", Value: g.nodeCode},
		{Key: "platform", Value: platform},
		{Key: "reason", Value: reason},
	}
	for k, v := range extra {
		fields = append(fields, notification.FieldPair{Key: k, Value: v})
	}
	nm := notification.GetGlobalNotificationManager()
	if recovered {
		_ = nm.SendInfoAlert(g.ctx, title, fields)
		return
	}
	_ = nm.SendErrorAlertWithOrder(g.ctx, title, fields)
}

func relayAlertMessage(recovered bool, reason string) string {
	if recovered {
		if reason == "risk_peer_tcp_down" {
			return "TCP长链接恢复"
		}
		return "relay风控恢复"
	}
	if reason == "risk_peer_tcp_down" {
		return "TCP长链接断开"
	}
	return "relay风控触发"
}

func formatMs(d time.Duration) string {
	return strconv.FormatInt(d.Milliseconds(), 10)
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// HeartbeatLine 供 WS 心跳汇报：镜像平台 relay 状态（无 DB）。
func (g *Guard) HeartbeatLine(platform string) string {
	if g == nil || g.prof == nil {
		return ""
	}
	platform = strings.ToUpper(strings.TrimSpace(platform))
	if g.prof.IsLocalPlatform(platform) || g.prof.EdgeForPlatform(platform) == nil {
		return ""
	}
	cfg := g.Config()
	g.mu.RLock()
	st, ok := g.plat[platform]
	g.mu.RUnlock()
	if !ok || st == nil {
		return "无状态"
	}
	if !cfg.Enabled {
		return "风控未启用"
	}
	if st.tripped {
		return "熔断(" + st.reason + ")"
	}
	if !st.gotBook {
		return "未收到镜像BOOK"
	}
	age := time.Since(st.lastBookRx)
	if age > cfg.BookStale {
		return fmt.Sprintf("BOOK陈旧 %ds", int(age.Seconds()))
	}
	rtt := "RTT未测"
	if st.lastRTT > 0 {
		rtt = formatMs(st.lastRTT) + "ms"
	}
	conn := "TCP断"
	if st.connUp || st.peerLinks > 0 {
		conn = "TCP连"
	}
	return fmt.Sprintf("%s 末BOOK %ds前 %s", conn, int(age.Seconds()), rtt)
}