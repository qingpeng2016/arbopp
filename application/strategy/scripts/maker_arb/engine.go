package makerarb

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"go.uber.org/zap"
)

// SXQuoteClient SX Bet 挂/撤/心跳抽象接口（便于单测 mock）。
type SXQuoteClient interface {
	PlaceGTCOrder(ctx context.Context, acc httpentity.SxbetAccount, req httpentity.SxbetPlaceOrderReq) (*httprepo.SxbetPlaceOrderResult, error)
	CancelOrdersByID(ctx context.Context, acc httpentity.SxbetAccount, orderIDs []string) (*httpentity.SxbetCancelOrdersData, error)
	CancelAllOrders(ctx context.Context, acc httpentity.SxbetAccount) error
	GetActiveOrders(ctx context.Context, acc httpentity.SxbetAccount, marketHash string) ([]httpentity.SxbetOrderView, error)
	SendHeartbeat(ctx context.Context, acc httpentity.SxbetAccount, timeoutSeconds int) (*httpentity.SxbetHeartbeatData, error)
	GetUserFees(ctx context.Context, acc httpentity.SxbetAccount) (*httpentity.SxbetUserFees, error)
}

type quoteSlotKey struct {
	MarketHash string
	BuyYes     bool
}

// EngineStat 运行态关键指标快照（用于日志、监控与测试断言）。
type EngineStat struct {
	ActiveQuotes         int
	RealOrderCount       int64
	SimOrderCount        int64
	TotalExposureUSDC    float64
	ConsecutiveHedgeFail int
	GlobalTripped        bool
	GlobalTripReason     string
}

// sxTopBook SX 公共盘口顶层（实盘用于 PostOnly 交叉校验；模拟盘另含残余深度防连打）。
type sxTopBook struct {
	BestYesAsk   float64
	BestYesAskSz float64
	BestNoAsk    float64
	BestNoAskSz  float64
	// 模拟盘专用：同价位上已被虚拟吃掉后的残余深度；价位变化或深度增加时刷新。
	ResidualYes float64
	ResidualNo  float64
	UpdatedAt   time.Time
}

// Engine Maker 挂单套利核心状态机（完全独立于 strategy_entry）。
type Engine struct {
	sx      SXQuoteClient
	hedger  *Hedger
	metrics *MetricsRecorder

	mu                   sync.Mutex
	cfg                  Config
	creds                AccountCreds
	pairsByHash          map[string]QuotePair
	knownPairsByHash     map[string]QuotePair      // 历史配对缓存：防止移出监控瞬间收到成交时漏对冲
	tokenToSlots         map[string][]quoteSlotKey // Poly 对侧 token → 关联的 SX 摊位
	polyBooks            map[string]PolyBookSnapshot
	polyFeedAlive        map[string]time.Time // token → 该订阅连接最近一次消息（book / price_change / PONG）
	sxBooks              map[string]sxTopBook // SX 公共盘口顶层（按 marketHash）
	activeQuotes         map[quoteSlotKey]*ActiveQuote
	orderIDToSlot        map[string]quoteSlotKey
	inFlightSlots        map[quoteSlotKey]bool      // 单摊位并发网络 I/O 互斥占坑，杜绝重复挂单
	dirtySlots           map[quoteSlotKey]time.Time // I/O 期间合并的新行情时间戳
	cancelEpoch          uint64                     // 全局撤单版本号，防 in-flight 落簿变成孤儿单
	marketExposureUSDC   map[string]float64         // map_key → 累计已成交敞口
	totalExposureUSDC    float64
	marketCooldownUntil    map[string]time.Time // map_key → 冷却截止
	marketToxicRearmAfter  map[string]time.Time // map_key → 冷静期结束后再武装防毒流的最晚时刻（防止高频误触整场长期 0 挂单）
	consecutiveHedgeFail int
	globalTripped        bool
	globalTripReason     string

	realOrderCount    atomic.Int64 // 进程实盘成交对冲次数（对应 max_order_count）
	simOrderCount     atomic.Int64 // 进程模拟盘成交对冲次数
	livePolyJumpCount atomic.Int64 // 滚球 Poly 跳价触发冷静期次数（纯内存，热路径零日志）
	liveSXDropCount   atomic.Int64 // 滚球 SX 急跌触发急撤次数（纯内存，热路径零日志）
	seq               atomic.Int64
	simHedgeAsync  bool // 仅模拟盘使用：滚球延迟模拟对冲是否异步执行，避免阻塞 SX WS 读协程
	journal        *quoteJournal

	// dynamic_sizing 子模块运行态（支持模拟盘与实盘）
	dynLedger      *dynamicsizing.ReservationLedger
	dynOrders      map[string]*dynamicsizing.OrderStateMachine
	dynTracker     *dynamicsizing.HedgeTracker
	feeCache       *PolyFeeCache           // 按 token 缓存真实 Polymarket /fee-rate
	toxic          *liveToxicGuard         // 滚球短窗跳价/毒流监测器
	haltedTokens   map[string]bool         // 分支 3 高裸露停挂方向（按 polyTokenID）
	lastSlotReason map[quoteSlotKey]string // 诊断统计：每个未挂单槽位最近一次拒绝/撤单原因
	sxWalletUSDC   float64                 // 实盘周期刷新的 SX 钱包余额
	polyWalletUSD  float64                 // 实盘周期刷新的 Poly 钱包余额
}

// SetFeeCache 注入按 token 缓存的 Polymarket 真实 /fee-rate 费率表（同步绑定到 Hedger）。
func (e *Engine) SetFeeCache(cache *PolyFeeCache) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.feeCache = cache
	h := e.hedger
	e.mu.Unlock()
	if h != nil {
		h.SetFeeCache(cache)
	}
}

func (e *Engine) effectivePolyFeeCoefLocked(tokenID string, cfg Config, now time.Time) float64 {
	if e == nil || e.feeCache == nil {
		return cfg.PolyTakerFeeCoef
	}
	return e.feeCache.EffectiveCoef(tokenID, cfg.PolyTakerFeeCoef, now)
}

// SetSimHedgeAsync 仅模拟盘生效：设为 true 时，有滚球延迟的模拟对冲放到独立协程执行，确保 SX 公共 WS 零阻塞。
func (e *Engine) SetSimHedgeAsync(async bool) {
	e.mu.Lock()
	e.simHedgeAsync = async
	e.mu.Unlock()
}

func (e *Engine) SetQuoteJournal(j *quoteJournal) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.journal = j
	e.mu.Unlock()
}

// RememberPair 把重启前记下的配对放进历史缓存，场次已经不在监控窗口时仍能对冲。
func (e *Engine) RememberPair(p QuotePair) {
	if e == nil {
		return
	}
	h := strings.TrimSpace(p.SXMarketHash)
	if h == "" {
		return
	}
	p.SXMarketHash = h
	e.mu.Lock()
	e.knownPairsByHash[h] = p
	e.mu.Unlock()
}

func (e *Engine) hasKnownPair(marketHash string) bool {
	if e == nil {
		return false
	}
	h := strings.TrimSpace(marketHash)
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.pairsByHash[h]; ok {
		return true
	}
	_, ok := e.knownPairsByHash[h]
	return ok
}

func (e *Engine) noteLiveQuote(q *ActiveQuote, pair QuotePair) {
	if e == nil || q == nil || q.SimOrder || strings.TrimSpace(q.OrderID) == "" {
		return
	}
	e.mu.Lock()
	j := e.journal
	e.mu.Unlock()
	if j == nil {
		return
	}
	j.Upsert(journalQuote{
		OrderID:          q.OrderID,
		ClientOrderID:    q.ClientOrderID,
		MarketHash:       q.MarketHash,
		BuyYes:           q.BuyYes,
		Price:            q.Price,
		PolyMaxSignPrice: q.PolyMaxSignPrice,
		PlacedAt:         q.PlacedAt,
		Pair:             pair,
	})
}

func NewEngine(sx SXQuoteClient, hedger *Hedger, cfg Config) *Engine {
	e := &Engine{
		sx:                  sx,
		hedger:              hedger,
		cfg:                 cfg,
		pairsByHash:         make(map[string]QuotePair),
		knownPairsByHash:    make(map[string]QuotePair),
		tokenToSlots:        make(map[string][]quoteSlotKey),
		polyBooks:           make(map[string]PolyBookSnapshot),
		polyFeedAlive:       make(map[string]time.Time),
		sxBooks:             make(map[string]sxTopBook),
		activeQuotes:        make(map[quoteSlotKey]*ActiveQuote),
		orderIDToSlot:       make(map[string]quoteSlotKey),
		inFlightSlots:       make(map[quoteSlotKey]bool),
		dirtySlots:          make(map[quoteSlotKey]time.Time),
		marketExposureUSDC:  make(map[string]float64),
		marketCooldownUntil:   make(map[string]time.Time),
		marketToxicRearmAfter: make(map[string]time.Time),
		dynOrders:           make(map[string]*dynamicsizing.OrderStateMachine),
		toxic:               newLiveToxicGuard(),
		haltedTokens:        make(map[string]bool),
		lastSlotReason:      make(map[quoteSlotKey]string),
	}
	e.initDynamicLocked(cfg)
	if hedger != nil {
		hedger.SetLiveFillHook(e.onLiveFillCounted)
		e.bindHedgerDynamic(hedger)
	}
	return e
}

// onLiveFillCounted 每笔实盘 SX 成交对冲开始前加 1。达到 max_order_count 立刻锁死策略并撤掉全部 SX 挂单。
func (e *Engine) onLiveFillCounted(ctx context.Context) {
	cnt := e.realOrderCount.Add(1)
	e.mu.Lock()
	cfg := e.cfg
	if cfg.MaxOrderCount > 0 && cnt >= cfg.MaxOrderCount {
		e.globalTripped = true
		e.globalTripReason = "max_order_count_reached"
	}
	e.mu.Unlock()
	if cfg.MaxOrderCount > 0 && cnt >= cfg.MaxOrderCount {
		e.CancelAllActive(ctx, "max_order_count_reached")
	}
}

// SetMetrics 注入非阻塞耗时与事件统计器（nil 安全）。
func (e *Engine) SetMetrics(m *MetricsRecorder) {
	e.mu.Lock()
	e.metrics = m
	e.mu.Unlock()
}

// UpdateConfig 热更新来自 config_strategy_marker 的配置；若关闭 enabled 或切换模拟/实盘模式则立即撤光全部挂单。
func (e *Engine) UpdateConfig(ctx context.Context, cfg Config) {
	e.mu.Lock()
	old := e.cfg
	e.cfg = cfg
	e.syncDynamicLedgerConfigLocked(cfg)
	reason := ""
	switch {
	case !cfg.Enabled:
		reason = "config_disabled"
	case old.SimOrdersEnabled != cfg.SimOrdersEnabled:
		reason = "sim_mode_switched"
	case old.DynamicSizing.Enabled != cfg.DynamicSizing.Enabled:
		reason = "dynamic_sizing_toggled"
	case (old.AllowLiveEvent && !cfg.AllowLiveEvent) || (old.AllowPreEvent && !cfg.AllowPreEvent):
		reason = "event_phase_restricted"
	}
	e.mu.Unlock()
	if reason != "" {
		e.CancelAllActive(ctx, reason)
	}
}

// UpdateCreds 热更新账号凭据。
func (e *Engine) UpdateCreds(creds AccountCreds) {
	e.mu.Lock()
	e.creds = creds
	e.mu.Unlock()
}

// SetPairs 刷新当前监控配对表；已移出监控集合的场次自动撤掉对应挂单，但历史配对仍保留以便补对冲。
func (e *Engine) SetPairs(ctx context.Context, pairs []QuotePair) {
	newByHash := make(map[string]QuotePair, len(pairs))
	newTokenToSlots := make(map[string][]quoteSlotKey, len(pairs)*2)
	addSlot := func(tok string, slot quoteSlotKey) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return
		}
		for _, existing := range newTokenToSlots[tok] {
			if existing == slot {
				return
			}
		}
		newTokenToSlots[tok] = append(newTokenToSlots[tok], slot)
	}
	for _, p := range pairs {
		newByHash[p.SXMarketHash] = p
		// 每个 SX 方向盯的是该方向所有必然事件对冲路径涉及的全部 Poly token（含 2 腿及 3 腿合成路径）。
		for _, buyYes := range []bool{true, false} {
			slot := quoteSlotKey{MarketHash: p.SXMarketHash, BuyYes: buyYes}
			for _, route := range p.RoutesForSide(buyYes) {
				for _, leg := range route.Legs {
					addSlot(leg.TokenID, slot)
				}
			}
		}
	}

	e.mu.Lock()
	for h, p := range newByHash {
		e.knownPairsByHash[h] = p
	}
	var stale []*ActiveQuote
	for slot, q := range e.activeQuotes {
		if _, ok := newByHash[slot.MarketHash]; !ok {
			stale = append(stale, q)
			delete(e.activeQuotes, slot)
			delete(e.orderIDToSlot, q.OrderID)
			e.dynMarkCancelInFlightLocked(q.OrderID)
		}
	}
	for slot := range e.lastSlotReason {
		if _, ok := newByHash[slot.MarketHash]; !ok {
			delete(e.lastSlotReason, slot)
		}
	}
	e.pairsByHash = newByHash
	e.tokenToSlots = newTokenToSlots
	creds := e.creds
	e.mu.Unlock()

	for _, q := range stale {
		e.cancelTracked(ctx, creds, q, "pair_removed")
	}
}

// OnPolyBookUpdate 收到 Polymarket WS 盘口更新 → 立即评估关联的 SX 摊位并执行挂/撤/改。
func (e *Engine) OnPolyBookUpdate(ctx context.Context, snap PolyBookSnapshot, now time.Time) {
	tokenID := strings.TrimSpace(snap.TokenID)
	if tokenID == "" {
		return
	}
	e.mu.Lock()
	e.polyBooks[tokenID] = snap
	e.polyFeedAlive[tokenID] = now
	slots := append([]quoteSlotKey(nil), e.tokenToSlots[tokenID]...)
	cfg := e.cfg
	creds := e.creds
	var polyJumpCancels []*ActiveQuote
	// 滚球防毒流：5 秒内 Poly 卖一剧烈跳变 >= 3% -> 0 延迟急撤；实盘另加单场冷静期阻断重新挂单。
	if e.toxic != nil && cfg.LiveJumpWindowSec > 0 && cfg.LiveJumpThreshold > 0 && snap.BestAsk > 0 && snap.BestAsk < 1 {
		hasLiveSlot := false
		for _, slot := range slots {
			if pair, ok := e.pairsByHash[slot.MarketHash]; ok && pair.IsLive(now) {
				hasLiveSlot = true
				break
			}
		}
		if hasLiveSlot {
			if jumped, _ := e.toxic.recordPolyAsk(tokenID, snap.BestAsk, now, cfg.LiveJumpWindowSec, cfg.LiveJumpThreshold); jumped {
				cdSec := cfg.LiveJumpCooldownSec
				if cdSec <= 0 {
					cdSec = 30
				}
				until := now.Add(time.Duration(cdSec) * time.Second)
				jumpApplied := false
				for _, slot := range slots {
					pair, ok := e.pairsByHash[slot.MarketHash]
					if !ok || !pair.IsLive(now) {
						continue
					}
					if !cfg.SimOrdersEnabled {
						if e.trySetLiveToxicCooldownLocked(pair.MapKey, until, now) {
							jumpApplied = true
						}
					}
					if q := e.activeQuotes[slot]; q != nil {
						jumpApplied = true
						polyJumpCancels = append(polyJumpCancels, q)
						delete(e.activeQuotes, slot)
						delete(e.orderIDToSlot, q.OrderID)
						if cfg.DynamicSizing.Enabled {
							e.dynMarkCancelInFlightLocked(q.OrderID)
						}
						e.lastSlotReason[slot] = "live_poly_rapid_jump"
					}
				}
				if jumpApplied {
					e.livePolyJumpCount.Add(1)
				}
				e.toxic.resetPoly(tokenID, snap.BestAsk, now)
			}
		}
	}
	e.mu.Unlock()

	for _, q := range polyJumpCancels {
		e.cancelTracked(ctx, creds, q, "live_poly_rapid_jump")
	}
	for _, slot := range slots {
		e.evaluateSlot(ctx, slot, now)
	}
}

// evaluateSlot 对单个 SX 摊位串行化执行健康检查、定价、非对称改价与网络发单（杜绝并发双挂单）。
func (e *Engine) evaluateSlot(ctx context.Context, slot quoteSlotKey, now time.Time) {
	e.mu.Lock()
	if e.inFlightSlots[slot] {
		e.dirtySlots[slot] = now
		e.mu.Unlock()
		return
	}
	e.inFlightSlots[slot] = true
	e.mu.Unlock()

	curNow := now
	for {
		e.evaluateSlotOnce(ctx, slot, curNow)
		e.mu.Lock()
		nextNow, dirty := e.dirtySlots[slot]
		if !dirty {
			delete(e.inFlightSlots, slot)
			e.mu.Unlock()
			return
		}
		delete(e.dirtySlots, slot)
		e.mu.Unlock()
		curNow = nextNow
	}
}

func (e *Engine) evaluateSlotOnce(ctx context.Context, slot quoteSlotKey, now time.Time) {
	evalStart := time.Now()
	e.mu.Lock()
	cfg := e.cfg
	creds := e.creds
	epoch := e.cancelEpoch
	metrics := e.metrics
	pair, ok := e.pairsByHash[slot.MarketHash]
	if !ok {
		if active := e.activeQuotes[slot]; active != nil {
			delete(e.activeQuotes, slot)
			delete(e.orderIDToSlot, active.OrderID)
			e.dynMarkCancelInFlightLocked(active.OrderID)
			e.mu.Unlock()
			e.cancelTracked(ctx, creds, active, "pair_removed")
			return
		}
		e.mu.Unlock()
		return
	}
	active := e.activeQuotes[slot]
	hedgeToken, _ := pair.HedgeTokenForSide(slot.BuyYes)
	snap := e.polyBooks[hedgeToken]

	// 1. 前置全局/单场风控闸门检查
	blockReason := e.checkTradeGateLocked(pair, cfg, creds, now)
	if blockReason == "" && cfg.DynamicSizing.Enabled && hedgeToken != "" && e.haltedTokens[hedgeToken] {
		blockReason = "dyn_dust_exposure_halted"
	}
	if blockReason != "" {
		e.lastSlotReason[slot] = blockReason
		if active != nil {
			delete(e.activeQuotes, slot)
			delete(e.orderIDToSlot, active.OrderID)
			if cfg.DynamicSizing.Enabled {
				e.dynMarkCancelInFlightLocked(active.OrderID)
			}
			e.mu.Unlock()
			metrics.RecordEval(time.Since(evalStart))
			e.cancelTracked(ctx, creds, active, blockReason)
			return
		}
		e.mu.Unlock()
		metrics.RecordEval(time.Since(evalStart))
		return
	}

	// 2. 计算目标挂单与动作决策（开启 dynamic_sizing 时走多档逐桶 + 四态原子预留 + 分离迟滞）
	isLive := pair.IsLive(now)
	var desired DesiredQuote
	var decision QuoteDecision
	if cfg.DynamicSizing.Enabled {
		desired, decision = e.evalDynamicSlotLocked(slot, pair, active, hedgeToken, snap, isLive, now, cfg)
	} else {
		desired, decision = e.evalLegacySlotLocked(slot, pair, active, isLive, now, cfg)
	}
	evalDur := time.Since(evalStart)

	switch decision.Action {
	case ActionNoop:
		if active == nil && decision.Reason != "" {
			e.lastSlotReason[slot] = decision.Reason
		}
		e.mu.Unlock()
		metrics.RecordEval(evalDur)
		return
	case ActionCancel:
		if decision.Reason != "" {
			e.lastSlotReason[slot] = decision.Reason
		}
		if active != nil {
			delete(e.activeQuotes, slot)
			delete(e.orderIDToSlot, active.OrderID)
			if cfg.DynamicSizing.Enabled {
				e.dynMarkCancelInFlightLocked(active.OrderID)
			}
		}
		e.mu.Unlock()
		metrics.RecordEval(evalDur)
		if decision.Urgent {
			metrics.RecordUrgentCancel()
		}
		if active != nil {
			e.cancelTracked(ctx, creds, active, decision.Reason)
		}
		return
	case ActionReplace:
		old := active
		if old != nil {
			delete(e.activeQuotes, slot)
			delete(e.orderIDToSlot, old.OrderID)
			if cfg.DynamicSizing.Enabled {
				e.dynMarkCancelInFlightLocked(old.OrderID)
			}
		}
		e.mu.Unlock()
		metrics.RecordEval(evalDur)
		if decision.Urgent {
			metrics.RecordUrgentCancel()
		} else {
			metrics.RecordSafeReprice()
		}
		// 先撤旧单再挂新单（先保命撤走过时价，绝不双单叠加敞口）
		if old != nil {
			if err := e.cancelOneQuote(ctx, creds, old, decision.Reason); err != nil {
				e.restoreQuoteIfAbsent(old)
				return
			}
		}
		e.placeOneQuote(ctx, slot, pair, desired, cfg, creds, epoch, now)
		return
	case ActionPlace:
		e.mu.Unlock()
		metrics.RecordEval(evalDur)
		e.placeOneQuote(ctx, slot, pair, desired, cfg, creds, epoch, now)
		return
	default:
		e.mu.Unlock()
		metrics.RecordEval(evalDur)
	}
}

func (e *Engine) checkTradeGateLocked(pair QuotePair, cfg Config, creds AccountCreds, now time.Time) string {
	if !cfg.Enabled {
		return "strategy_disabled"
	}
	if e.globalTripped {
		return "global_circuit_breaker:" + e.globalTripReason
	}
	if !cfg.SimOrdersEnabled {
		if !creds.SXOK || !creds.PolyOK {
			return "missing_live_credentials"
		}
		if cfg.MaxOrderCount > 0 && e.realOrderCount.Load() >= cfg.MaxOrderCount {
			return "max_order_count_reached"
		}
	}
	isLive := pair.IsLive(now)
	if isLive && !cfg.AllowLiveEvent {
		return "live_event_disallowed"
	}
	if !isLive && !cfg.AllowPreEvent {
		return "pre_event_disallowed"
	}
	if reason := CheckLiveToxicGate(pair, now, cfg); reason != "" {
		return reason
	}
	if until, ok := e.marketCooldownUntil[pair.MapKey]; ok && now.Before(until) {
		// 模拟盘：仍会在毒流路径急撤在挂单，但不阻止冷静期后重新挂单（否则滚球高频 tick 易把全场打哑）。
		if !cfg.SimOrdersEnabled {
			return "market_in_cooldown"
		}
	}
	return ""
}

// trySetLiveToxicCooldownLocked 滚球防毒流冷静期：进行中不续期；结束后需过 rearm 窗口才可再次触发。
func (e *Engine) trySetLiveToxicCooldownLocked(mapKey string, until, now time.Time) bool {
	mapKey = strings.TrimSpace(mapKey)
	if mapKey == "" || !until.After(now) {
		return false
	}
	if cur, ok := e.marketCooldownUntil[mapKey]; ok && cur.After(now) {
		return false
	}
	if rearm, ok := e.marketToxicRearmAfter[mapKey]; ok && now.Before(rearm) {
		return false
	}
	e.marketCooldownUntil[mapKey] = until
	rearmGap := time.Duration(e.cfg.LiveJumpCooldownSec) * time.Second / 2
	if rearmGap < 5*time.Second {
		rearmGap = 5 * time.Second
	}
	e.marketToxicRearmAfter[mapKey] = until.Add(rearmGap)
	return true
}

func (e *Engine) remainingBudgetLocked(mapKey string, cfg Config) float64 {
	// 模拟盘不受 max_market_exposure_usdc / max_total_exposure_usdc 限制，仅限制实盘
	if cfg.SimOrdersEnabled {
		return math.MaxFloat64
	}
	remMarket := math.MaxFloat64
	if cfg.MaxMarketExposureUSDC > 0 {
		remMarket = cfg.MaxMarketExposureUSDC - e.marketExposureUSDC[mapKey]
	}
	remTotal := math.MaxFloat64
	if cfg.MaxTotalExposureUSDC > 0 {
		remTotal = cfg.MaxTotalExposureUSDC - e.totalExposureUSDC
	}
	rem := math.Min(remMarket, remTotal)
	if rem < 0 {
		return 0
	}
	return rem
}

func (e *Engine) placeOneQuote(
	ctx context.Context,
	slot quoteSlotKey,
	pair QuotePair,
	desired DesiredQuote,
	cfg Config,
	creds AccountCreds,
	epoch uint64,
	now time.Time,
) {
	if !desired.Valid || !(desired.Price > 0 && desired.Price < 1) {
		return
	}
	// 落单前再次 PostOnly 校验（evaluate → place 之间盘口可能已变）
	e.mu.Lock()
	desired = ApplyPostOnlyGuard(desired, e.sxBestAskLocked(slot.MarketHash, slot.BuyYes))
	if !desired.Valid {
		e.lastSlotReason[slot] = desired.Reason
	}
	e.mu.Unlock()
	if !desired.Valid {
		logger.DebugZ(ctx, "maker_arb-place-aborted-post-only",
			zap.String("map_key", pair.MapKey),
			zap.String("market_hash", slot.MarketHash),
			zap.Bool("buy_yes", slot.BuyYes),
			zap.String("reason", desired.Reason))
		return
	}

	e.mu.Lock()
	if _, exists := e.activeQuotes[slot]; exists {
		e.mu.Unlock()
		return
	}
	dynReserved := false
	slotID := slotKeyStr(slot)
	if cfg.DynamicSizing.Enabled && e.dynLedger != nil {
		polyReserve := desired.BoundWorstMakerAmount
		if polyReserve <= 0 {
			polyReserve = desired.Shares * dynamicsizing.AlignPolyBuyPrice(desired.PolyAsk+cfg.DynamicSizing.PolyFirstHedgeSlippage)
		}
		okRes, resReason := e.dynLedger.TryReservePlace(slotID, pair.MapKey, desired.StakeUSDC, polyReserve)
		if !okRes {
			e.lastSlotReason[slot] = "reserve:" + resReason
			e.mu.Unlock()
			logger.DebugZ(ctx, "maker_arb-dynamic-reserve-rejected",
				zap.String("map_key", pair.MapKey),
				zap.String("slot", slotID),
				zap.String("reason", resReason))
			return
		}
		dynReserved = true
	}
	e.mu.Unlock()

	cid := fmt.Sprintf("mk%d_%d", now.Unix(), e.seq.Add(1))
	if cfg.SimOrdersEnabled {
		oid := "sim_sx_" + strconv.FormatInt(e.seq.Add(1), 36)
		q := &ActiveQuote{
			OrderID:               oid,
			ClientOrderID:         cid,
			MarketHash:            slot.MarketHash,
			BuyYes:                slot.BuyYes,
			Price:                 desired.Price,
			Shares:                desired.Shares,
			StakeUSDC:             desired.StakeUSDC,
			InitialStakeUSDC:      desired.StakeUSDC,
			PolyRefAsk:            desired.PolyAsk,
			PolyMaxSignPrice:      desired.PolyMaxSignPrice,
			PolyMaxSignPrices:     append([]float64(nil), desired.PolyMaxSignPrices...),
			BoundWalkWorstAsk:     desired.BoundWalkWorstAsk,
			BoundWorstMakerAmount: desired.BoundWorstMakerAmount,
			BucketShares:          desired.BucketShares,
			UsedMultiLevel:        desired.UsedMultiLevel,
			PostOnlyClamped:       desired.PostOnlyClamped,
			BoundRoute:            desired.BoundRoute,
			PlacedAt:              now,
			LastRepricedAt:        now,
			SimOrder:              true,
		}
		placed := false
		e.mu.Lock()
		if e.cancelEpoch == epoch && e.cfg.Enabled && e.cfg.SimOrdersEnabled && !e.globalTripped {
			if _, ok := e.pairsByHash[slot.MarketHash]; ok {
				if _, exists := e.activeQuotes[slot]; !exists {
					e.activeQuotes[slot] = q
					e.orderIDToSlot[oid] = slot
					delete(e.lastSlotReason, slot)
					placed = true
					if dynReserved {
						e.dynOnOrderPlacedLocked(slotID, q, pair)
					}
				}
			}
		}
		if dynReserved && !placed && e.dynLedger != nil {
			e.dynLedger.AbortPendingPlace(slotID)
		}
		e.mu.Unlock()
		logger.DebugZ(ctx, "maker_arb-sim-quote-placed",
			zap.String("map_key", pair.MapKey),
			zap.String("market_hash", slot.MarketHash),
			zap.Bool("buy_yes", slot.BuyYes),
			zap.Float64("price", desired.Price),
			zap.Float64("stake_usdc", desired.StakeUSDC),
			zap.Float64("shares", desired.Shares),
			zap.Float64("poly_ask", desired.PolyAsk),
			zap.Float64("poly_max_sign", desired.PolyMaxSignPrice),
			zap.Float64("expected_edge", desired.ExpectedEdge))
		return
	}

	if e.sx == nil {
		if dynReserved && e.dynLedger != nil {
			e.dynLedger.AbortPendingPlace(slotID)
		}
		return
	}
	placeStart := time.Now()
	res, err := e.sx.PlaceGTCOrder(ctx, creds.SX, httpentity.SxbetPlaceOrderReq{
		MarketHash:    slot.MarketHash,
		BuyYes:        slot.BuyYes,
		Price:         desired.Price,
		Quantity:      desired.StakeUSDC,
		ClientOrderID: cid,
		PostOnly:      true,
		ExpirySec:     1800,
	})
	e.mu.Lock()
	m := e.metrics
	e.mu.Unlock()
	m.RecordSXPlace(time.Since(placeStart))
	if err != nil {
		if dynReserved && e.dynLedger != nil {
			e.dynLedger.AbortPendingPlace(slotID)
		}
		logger.WarnZ(ctx, "maker_arb-sx-place-gtc-err",
			zap.String("map_key", pair.MapKey),
			zap.Bool("buy_yes", slot.BuyYes),
			zap.Float64("price", desired.Price),
			zap.Error(err))
		return
	}
	if res == nil || strings.TrimSpace(res.OrderID) == "" {
		if dynReserved && e.dynLedger != nil {
			e.dynLedger.AbortPendingPlace(slotID)
		}
		return
	}
	// postOnly 撞盘直接被拒（POST_ONLY_WOULD_CROSS）时不记入活跃挂单
	if strings.EqualFold(res.RawError, "POST_ONLY_WOULD_CROSS") || strings.EqualFold(res.State, "INACTIVE") || strings.EqualFold(res.State, "CANCELLED") {
		if dynReserved && e.dynLedger != nil {
			e.dynLedger.AbortPendingPlace(slotID)
		}
		logger.InfoZ(ctx, "maker_arb-sx-post-only-rejected",
			zap.String("map_key", pair.MapKey),
			zap.String("order_id", res.OrderID),
			zap.String("state", res.State),
			zap.String("reason", res.RawError))
		return
	}

	q := &ActiveQuote{
		OrderID:               res.OrderID,
		ClientOrderID:         cid,
		MarketHash:            slot.MarketHash,
		BuyYes:                slot.BuyYes,
		Price:                 desired.Price,
		Shares:                desired.Shares,
		StakeUSDC:             desired.StakeUSDC,
		InitialStakeUSDC:      desired.StakeUSDC,
		PolyRefAsk:            desired.PolyAsk,
		PolyMaxSignPrice:      desired.PolyMaxSignPrice,
		PolyMaxSignPrices:     append([]float64(nil), desired.PolyMaxSignPrices...),
		BoundWalkWorstAsk:     desired.BoundWalkWorstAsk,
		BoundWorstMakerAmount: desired.BoundWorstMakerAmount,
		BucketShares:          desired.BucketShares,
		UsedMultiLevel:        desired.UsedMultiLevel,
		PostOnlyClamped:       desired.PostOnlyClamped,
		BoundRoute:            desired.BoundRoute,
		PlacedAt:              now,
		LastRepricedAt:        now,
		SimOrder:              false,
	}
	e.mu.Lock()
	_, pairStillActive := e.pairsByHash[slot.MarketHash]
	abortReason := ""
	switch {
	case e.cancelEpoch != epoch:
		abortReason = "cancelled_while_inflight"
	case !e.cfg.Enabled || e.cfg.SimOrdersEnabled || e.globalTripped:
		abortReason = "gate_closed_while_inflight"
	case !pairStillActive:
		abortReason = "pair_removed_while_inflight"
	}
	if abortReason != "" {
		curCreds := e.creds
		if dynReserved {
			e.dynOnOrderPlacedLocked(slotID, q, pair)
			e.dynMarkCancelInFlightLocked(q.OrderID)
		}
		e.mu.Unlock()
		e.cancelTracked(ctx, curCreds, q, abortReason)
		return
	}
	e.activeQuotes[slot] = q
	e.orderIDToSlot[res.OrderID] = slot
	delete(e.lastSlotReason, slot)
	if dynReserved {
		e.dynOnOrderPlacedLocked(slotID, q, pair)
	}
	e.mu.Unlock()
	e.noteLiveQuote(q, pair)
	logger.InfoZ(ctx, "maker_arb-sx-quote-placed",
		zap.String("map_key", pair.MapKey),
		zap.String("order_id", res.OrderID),
		zap.Bool("buy_yes", slot.BuyYes),
		zap.Float64("price", desired.Price),
		zap.Float64("stake_usdc", desired.StakeUSDC),
		zap.Float64("poly_ask", desired.PolyAsk))
}

func (e *Engine) cancelOneQuote(ctx context.Context, creds AccountCreds, q *ActiveQuote, reason string) error {
	if q == nil {
		return nil
	}
	if q.SimOrder {
		e.mu.Lock()
		e.dynOnCancelConfirmedLocked(q.OrderID, true)
		e.mu.Unlock()
		logger.DebugZ(ctx, "maker_arb-sim-quote-cancelled",
			zap.String("order_id", q.OrderID),
			zap.String("market_hash", q.MarketHash),
			zap.Bool("buy_yes", q.BuyYes),
			zap.String("reason", reason))
		return nil
	}
	if e.sx == nil || !creds.SXOK {
		return fmt.Errorf("sx cancel unavailable")
	}
	cancelStart := time.Now()
	data, err := e.sx.CancelOrdersByID(ctx, creds.SX, []string{q.OrderID})
	e.mu.Lock()
	m := e.metrics
	e.mu.Unlock()
	m.RecordSXCancel(time.Since(cancelStart))
	if err != nil {
		logger.WarnZ(ctx, "maker_arb-sx-cancel-err",
			zap.String("order_id", q.OrderID),
			zap.String("reason", reason),
			zap.Error(err))
		return err
	}
	if !cancelGone(data, q.OrderID) {
		err = fmt.Errorf("sx cancel not confirmed for %s", q.OrderID)
		logger.WarnZ(ctx, "maker_arb-sx-cancel-unconfirmed",
			zap.String("order_id", q.OrderID),
			zap.String("reason", reason),
			zap.Error(err))
		return err
	}
	logger.InfoZ(ctx, "maker_arb-sx-quote-cancelled",
		zap.String("order_id", q.OrderID),
		zap.String("market_hash", q.MarketHash),
		zap.Bool("buy_yes", q.BuyYes),
		zap.String("reason", reason))
	e.mu.Lock()
	e.dynOnCancelConfirmedLocked(q.OrderID, false)
	e.mu.Unlock()
	return nil
}

// cancelTracked 撤一张已经从本地表拿掉的单。交易所没确认撤掉时把本地记录放回去，避免旧单还挂着、程序再挂一张。
func (e *Engine) cancelTracked(ctx context.Context, creds AccountCreds, q *ActiveQuote, reason string) {
	if err := e.cancelOneQuote(ctx, creds, q, reason); err != nil {
		e.restoreQuoteIfAbsent(q)
	}
}

func (e *Engine) restoreQuoteIfAbsent(q *ActiveQuote) {
	if e == nil || q == nil || strings.TrimSpace(q.OrderID) == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	slot := quoteSlotKey{MarketHash: q.MarketHash, BuyYes: q.BuyYes}
	if cur := e.activeQuotes[slot]; cur != nil {
		return
	}
	e.activeQuotes[slot] = q
	e.orderIDToSlot[q.OrderID] = slot
	e.dynRestoreQuoteLocked(q.OrderID)
}

// cancelGone 只有回执明确把这张单放进 cancelled，或 notCancelled 的原因说明单子已经不在盘上，才算撤掉。
// HTTP 成功但落在 notCancelled / unconfirmed / 空回执里时，单还在，不能从本地忘掉。
func cancelGone(data *httpentity.SxbetCancelOrdersData, orderID string) bool {
	id := strings.TrimSpace(orderID)
	if data == nil || id == "" {
		return false
	}
	for _, c := range data.Cancelled {
		if strings.EqualFold(strings.TrimSpace(c.OrderID), id) {
			return true
		}
	}
	for _, n := range data.NotCancelled {
		if strings.EqualFold(strings.TrimSpace(n.OrderID), id) {
			return cancelReasonMeansGone(n.Reason)
		}
	}
	return false
}

func cancelReasonMeansGone(reason string) bool {
	r := strings.ToLower(strings.TrimSpace(reason))
	if r == "" {
		return false
	}
	for _, s := range []string{"not found", "unknown", "filled", "matched", "inactive", "no longer", "does not exist", "doesn't exist"} {
		if strings.Contains(r, s) {
			return true
		}
	}
	return false
}

// OnSXOrderUpdate 处理 account:orders_v3_#{address} 私有推送，保持本地挂单表与交易所完全同步。
func (e *Engine) OnSXOrderUpdate(ctx context.Context, ev SXOrderEvent, now time.Time) {
	if ev.OrderID == "" {
		return
	}
	if ev.Status == "ACTIVE" {
		// 部分成交后同步更新本地剩余挂单本金与份额（dynamic_sizing 开启时走单调四项守恒状态机，防乱序倒灌与双扣）
		if ev.RemainingUSDC > 0 {
			e.mu.Lock()
			if e.cfg.DynamicSizing.Enabled {
				e.dynOnOrderUpdateLocked(ev.OrderID, ev.RemainingUSDC)
			} else if slot, ok := e.orderIDToSlot[ev.OrderID]; ok {
				if cur := e.activeQuotes[slot]; cur != nil && cur.OrderID == ev.OrderID {
					cur.StakeUSDC = ev.RemainingUSDC
					if cur.Price > 0 && cur.Price < 1 {
						cur.Shares = stakeToExpectedNetShares(ev.RemainingUSDC, cur.Price, e.cfg.SxMakerFeeRate)
					}
				}
			}
			e.mu.Unlock()
		}
		return
	}
	if ev.Status != "INACTIVE" {
		return
	}
	e.mu.Lock()
	slot, ok := e.orderIDToSlot[ev.OrderID]
	if ok {
		if cur := e.activeQuotes[slot]; cur != nil && cur.OrderID == ev.OrderID {
			delete(e.activeQuotes, slot)
		}
		delete(e.orderIDToSlot, ev.OrderID)
	}
	if e.cfg.DynamicSizing.Enabled {
		reasonUp := strings.ToUpper(strings.TrimSpace(ev.InactiveReason))
		if strings.Contains(reasonUp, "CANCEL") || strings.Contains(reasonUp, "EXPIRE") {
			e.dynOnCancelConfirmedLocked(ev.OrderID, false)
		} else {
			// 非明确撤单（如 FILLED 引发 INACTIVE）：resting 归 0，未收齐成交额先冻结在 vanished，等待 fills_v3 或对账释放
			e.dynOnOrderUpdateLocked(ev.OrderID, 0)
		}
	}
	if ev.InactiveReason == "MARKET_HALTED" {
		pair, exists := e.pairsByHash[ev.MarketHash]
		if !exists {
			pair, exists = e.knownPairsByHash[ev.MarketHash]
		}
		if exists {
			// 封盘短暂冷却 15 秒，等盘口重开稳定后再挂
			until := now.Add(15 * time.Second)
			if cur := e.marketCooldownUntil[pair.MapKey]; until.After(cur) {
				e.marketCooldownUntil[pair.MapKey] = until
			}
		}
	}
	e.mu.Unlock()
	logger.InfoZ(ctx, "maker_arb-sx-order-inactive",
		zap.String("order_id", ev.OrderID),
		zap.String("market_hash", ev.MarketHash),
		zap.String("reason", ev.InactiveReason))
}

// OnSXFill 处理 account:fills_v3_#{address} 私有推送：一旦 Maker 挂单成交，毫秒级去 Polymarket 对冲。
func (e *Engine) OnSXFill(ctx context.Context, ev SXFillEvent) HedgeOutcome {
	if !ev.IsMaker {
		return HedgeOutcome{}
	}
	if ev.Status != "MATCHED" && ev.Status != "LOCKED" {
		if ev.Status == "FAILED" {
			notification.SendErrorLog(ctx, "maker_arb-sx-fill-lock-failed",
				zap.String("fill_id", ev.FillID),
				zap.String("order_id", ev.OrderID),
				zap.String("market_hash", ev.MarketHash))
		}
		return HedgeOutcome{}
	}

	e.mu.Lock()
	pair, ok := e.pairsByHash[ev.MarketHash]
	if !ok {
		// 若该场次刚被移出监控但旧单在撤单途中已被吃掉，仍必须从历史配对缓存取出并立刻对冲！
		pair, ok = e.knownPairsByHash[ev.MarketHash]
	}
	cfg := e.cfg
	creds := e.creds
	if top, okTop := e.sxBooks[ev.MarketHash]; okTop {
		if ev.IsBettingOutcomeOne {
			ev.SnapSXAsk = top.BestYesAsk
			ev.SnapSXAskSz = top.BestYesAskSz
			if top.ResidualYes > 0 {
				ev.SnapSXAskSz = top.ResidualYes
			}
		} else {
			ev.SnapSXAsk = top.BestNoAsk
			ev.SnapSXAskSz = top.BestNoAskSz
			if top.ResidualNo > 0 {
				ev.SnapSXAskSz = top.ResidualNo
			}
		}
	}
	if tok, _ := pair.HedgeTokenForSide(ev.IsBettingOutcomeOne); tok != "" {
		if s, okPoly := e.polyBooks[tok]; okPoly {
			ev.SnapPolyAsk = s.BestAsk
			ev.SnapPolyAskSz = s.BestAskSz
			ev.SnapPolyBid = s.BestBid
			ev.SnapPolyBidSz = s.BestBidSz
		}
	}
	if slot, okSlot := e.orderIDToSlot[ev.OrderID]; okSlot {
		if q := e.activeQuotes[slot]; q != nil && q.OrderID == ev.OrderID {
			if ev.BoundPolyMaxSignPrice <= 0 {
				ev.BoundPolyMaxSignPrice = q.PolyMaxSignPrice
			}
			if len(ev.BoundPolyMaxSignPrices) == 0 && len(q.PolyMaxSignPrices) > 0 {
				ev.BoundPolyMaxSignPrices = append([]float64(nil), q.PolyMaxSignPrices...)
			}
			if len(ev.BoundRoute.Legs) == 0 && len(q.BoundRoute.Legs) > 0 {
				ev.BoundRoute = q.BoundRoute
			}
		}
	}
	if cfg.DynamicSizing.Enabled {
		e.dynOnFillStartLocked(ev)
	}
	e.mu.Unlock()
	if !ok {
		return HedgeOutcome{FillID: ev.FillID, Failed: true, ErrMsg: "unknown_sx_market_hash"}
	}

	now := ev.ReceivedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}

	hedgeStart := time.Now()
	simMode := cfg.SimOrdersEnabled && !ev.ForceLive
	outcome := e.hedger.HedgeFill(
		ctx,
		pair,
		ev,
		creds.Poly,
		creds.PolyOK,
		func(tokenID string) (PolyBookSnapshot, bool) {
			e.mu.Lock()
			defer e.mu.Unlock()
			s, exists := e.polyBooks[tokenID]
			return s, exists
		},
		cfg,
		simMode,
		now,
	)
	if outcome.Duplicate {
		return outcome
	}
	e.mu.Lock()
	hm := e.metrics
	e.mu.Unlock()
	hm.RecordHedge(time.Since(hedgeStart))

	// 更新计数、敞口与熔断风控状态
	needCancelAll := false
	tripReason := ""

	e.mu.Lock()
	combinedCost := ev.StakeUSDC + outcome.PolyShares*outcome.PolyAvgPrice
	if combinedCost <= 0 {
		combinedCost = ev.StakeUSDC
	}
	if simMode {
		e.simOrderCount.Add(1)
	} else {
		// realOrderCount 已在对冲开始前加过。这里只累计敞口。
		e.marketExposureUSDC[pair.MapKey] += combinedCost
		e.totalExposureUSDC += combinedCost
	}
	if cfg.DynamicSizing.Enabled {
		e.dynOnHedgeSettledLocked(ev.OrderID, pair.MapKey, ev.StakeUSDC, combinedCost, outcome)
	}

	if outcome.FullyHedged {
		e.consecutiveHedgeFail = 0
		// 仅模拟盘：若因滚球延迟跳价导致追单止损亏损（LockedPnLUSDC < 0），按场景 5 触发单场冷却
		if outcome.SimOrder && outcome.LockedPnLUSDC < -1e-6 {
			e.marketCooldownUntil[pair.MapKey] = now.Add(cfg.HedgeFailCooldown())
		}
	} else if outcome.DustPooled {
		// 分支 2：极小本金受控碎单池，绝不误触全局熔断。
	} else {
		if outcome.HaltedDirection && outcome.PolyTokenID != "" {
			e.haltedTokens[outcome.PolyTokenID] = true
		} else {
			e.consecutiveHedgeFail++
			e.marketCooldownUntil[pair.MapKey] = now.Add(cfg.HedgeFailCooldown())
			if cfg.MaxConsecutiveHedgeFail > 0 && e.consecutiveHedgeFail >= cfg.MaxConsecutiveHedgeFail {
				needCancelAll = true
				if !e.globalTripped {
					e.globalTripped = true
					e.globalTripReason = fmt.Sprintf("consecutive_hedge_fail_%d", e.consecutiveHedgeFail)
				}
				if tripReason == "" {
					tripReason = e.globalTripReason
				}
			}
		}
	}
	e.mu.Unlock()

	if needCancelAll {
		e.CancelAllActive(ctx, tripReason)
	}

	logger.InfoZ(ctx, "maker_arb-fill-hedged",
		zap.String("map_key", pair.MapKey),
		zap.String("fill_id", ev.FillID),
		zap.Bool("sim", outcome.SimOrder),
		zap.Bool("fully_hedged", outcome.FullyHedged),
		zap.Float64("sx_shares", outcome.SXShares),
		zap.Float64("sx_avg_px", outcome.SXAvgPrice),
		zap.Float64("poly_shares", outcome.PolyShares),
		zap.Float64("poly_avg_px", outcome.PolyAvgPrice),
		zap.Float64("poly_fee", outcome.PolyFeeUSDC),
		zap.Float64("locked_pnl", outcome.LockedPnLUSDC),
		zap.String("err", outcome.ErrMsg))
	return outcome
}

// consumeSimQuoteLocked 仅模拟盘专用：在持锁状态下扣减/摘除虚拟挂单并构造 SXFillEvent。
// 调用方必须持有 e.mu。
func (e *Engine) consumeSimQuoteLocked(slot quoteSlotKey, q *ActiveQuote, fillShares float64, now time.Time) SXFillEvent {
	if fillShares <= 0 || fillShares > q.Shares {
		fillShares = q.Shares
	}
	stake := fillShares * q.Price
	fillID := fmt.Sprintf("sim_fill_%d_%d", now.UnixNano(), e.seq.Add(1))
	ev := SXFillEvent{
		FillID:              fillID,
		OrderID:             q.OrderID,
		MarketHash:          q.MarketHash,
		IsBettingOutcomeOne: q.BuyYes,
		IsMaker:             true,
		Status:              "MATCHED",
		StakeUSDC:           stake,
		FillOdds:            q.Price,
		ReturnUSDC:          fillShares,
		NetReturnUSDC:       fillShares,
		NetShares:           fillShares,
		AvgPrice:              q.Price,
		ClientOrderID:          q.ClientOrderID,
		ReceivedAt:             now,
		BoundPolyMaxSignPrice:  q.PolyMaxSignPrice,
		BoundPolyMaxSignPrices: append([]float64(nil), q.PolyMaxSignPrices...),
		BoundRoute:             q.BoundRoute,
	}
	// 全额模拟成交或残余不足最小门槛时移出模拟簿；否则按部分成交扣减剩余（场景 4）
	remShares := q.Shares - fillShares
	remStake := remShares * q.Price
	removedFromBook := fillShares >= q.Shares*0.999 || remShares < 1.0 || remStake < 1.0
	if removedFromBook {
		delete(e.activeQuotes, slot)
		delete(e.orderIDToSlot, q.OrderID)
	} else {
		q.Shares = remShares
		q.StakeUSDC = remStake
		q.LastSimPartialAt = now
	}
	if e.cfg.DynamicSizing.Enabled {
		// dynamic_sizing 下统一走 OrderStateMachine（按 fillID 幂等，后续 OnSXFill 不双扣）
		e.dynOnFillStartLocked(ev)
		if removedFromBook {
			// 若模拟盘因剩余不足 $1 直接摘除虚拟挂单，同步确认剩余残渣已撤，防止僵尸 RestingSX 永久锁住槽位。
			e.dynOnCancelConfirmedLocked(q.OrderID, true)
		}
	}
	return ev
}

// SimulateFill 模拟盘专用：按指定摊位当前虚拟挂单构造 SXFillEvent，完整跑通对冲与落库闭环。
func (e *Engine) SimulateFill(ctx context.Context, marketHash string, buyYes bool, fillShares float64, now time.Time) (HedgeOutcome, error) {
	slot := quoteSlotKey{MarketHash: marketHash, BuyYes: buyYes}
	e.mu.Lock()
	q := e.activeQuotes[slot]
	if q == nil {
		e.mu.Unlock()
		return HedgeOutcome{}, fmt.Errorf("no active quote for %s buyYes=%v", marketHash, buyYes)
	}
	if !q.SimOrder {
		e.mu.Unlock()
		return HedgeOutcome{}, fmt.Errorf("quote %s is not a sim order", q.OrderID)
	}
	ev := e.consumeSimQuoteLocked(slot, q, fillShares, now)
	e.mu.Unlock()

	return e.OnSXFill(ctx, ev), nil
}

// TouchPolyFeed 记下这条订阅连接还活着。book、price_change、PONG 都算。
// 同一条连接上的 token 一起刷新：某个盘口没变化时，靠别的消息或 PONG 保持挂单。
func (e *Engine) TouchPolyFeed(tokenIDs []string, now time.Time) {
	if e == nil || len(tokenIDs) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, id := range tokenIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		e.polyFeedAlive[id] = now
	}
}

// quoteHealthLocked 盘口质量仍走 CheckPolyHealth；断流只看连接最近一次消息，不看盘口是否改价。
func (e *Engine) quoteHealthLocked(token string, snap PolyBookSnapshot, quoteShares float64, now time.Time, cfg Config) HealthCheckResult {
	health := CheckPolyHealth(snap, quoteShares, now, cfg)
	if !health.Healthy {
		return health
	}
	alive := e.polyFeedAlive[token]
	if alive.IsZero() {
		alive = snap.UpdatedAt
	}
	if gap := now.Sub(alive); gap > cfg.PolyFeedDownAfter() {
		return HealthCheckResult{
			Healthy: false,
			Reason:  fmt.Sprintf("poly_feed_down_%dms", gap.Milliseconds()),
		}
	}
	return health
}

// TickWatchdog 定时风控巡检：检测断流超时、开关关闭、达单量上限、赛前/滚球切换，立刻急撤不合规挂单。
func (e *Engine) TickWatchdog(ctx context.Context, now time.Time) {
	e.mu.Lock()
	cfg := e.cfg
	creds := e.creds
	type cancelItem struct {
		q      *ActiveQuote
		reason string
	}
	var toCancel []cancelItem
	for slot, q := range e.activeQuotes {
		pair, ok := e.pairsByHash[slot.MarketHash]
		if !ok {
			toCancel = append(toCancel, cancelItem{q: q, reason: "pair_missing"})
			delete(e.activeQuotes, slot)
			delete(e.orderIDToSlot, q.OrderID)
			e.dynMarkCancelInFlightLocked(q.OrderID)
			continue
		}
		if reason := e.checkTradeGateLocked(pair, cfg, creds, now); reason != "" {
			toCancel = append(toCancel, cancelItem{q: q, reason: reason})
			delete(e.activeQuotes, slot)
			delete(e.orderIDToSlot, q.OrderID)
			e.dynMarkCancelInFlightLocked(q.OrderID)
			continue
		}
		legs := q.BoundRoute.Legs
		if len(legs) == 0 {
			if tok, side := pair.HedgeTokenForSide(slot.BuyYes); tok != "" {
				legs = []PolyHedgeLeg{{TokenID: tok, Side: side, DelaySec: pair.PolyDelaySec}}
			}
		}
		cancelReason := ""
		isLive := pair.IsLive(now)
		for _, leg := range legs {
			if cfg.DynamicSizing.Enabled && leg.TokenID != "" && e.haltedTokens[leg.TokenID] {
				cancelReason = "dyn_dust_exposure_halted"
				break
			}
			if isLive && cfg.LiveMaxPolyDelaySec >= 0 && leg.DelaySec > cfg.LiveMaxPolyDelaySec {
				cancelReason = fmt.Sprintf("live_poly_delay_%ds>%ds", leg.DelaySec, cfg.LiveMaxPolyDelaySec)
				break
			}
			snap := e.polyBooks[leg.TokenID]
			var health HealthCheckResult
			if cfg.DynamicSizing.Enabled {
				feedOK, feedReason := e.polyFeedAliveLocked(leg.TokenID, snap, now, cfg)
				okBasic, basicReason := dynamicsizing.CheckBasicBookHealth(snap.ToDynamicBook(), feedOK, feedReason, cfg.EffectiveDynamicSizing())
				health = HealthCheckResult{Healthy: okBasic, Reason: basicReason}
			} else {
				health = e.quoteHealthLocked(leg.TokenID, snap, q.Shares, now, cfg)
			}
			if !health.Healthy {
				cancelReason = health.Reason
				break
			}
			if extReason := CheckLiveExtremePrice(isLive, snap.BestAsk, q.Price, cfg); extReason != "" {
				cancelReason = extReason
				break
			}
		}
		if cancelReason != "" {
			toCancel = append(toCancel, cancelItem{q: q, reason: cancelReason})
			delete(e.activeQuotes, slot)
			delete(e.orderIDToSlot, q.OrderID)
			e.dynMarkCancelInFlightLocked(q.OrderID)
		}
	}
	e.mu.Unlock()

	for _, item := range toCancel {
		e.cancelTracked(ctx, creds, item.q, item.reason)
	}
}

// OnSXPublicBookUpdate 更新 SX 公共盘口顶层（实盘/模拟均写入，供 PostOnly 交叉校验）。
// 仅模拟盘额外：若对手卖价 <= 我方虚拟 Maker 挂单价，按残余深度触发全额/部分成交（场景 4），
// 滚球盘按 PolyDelaySec 延迟后重读 Poly 模拟滑点与追单强平（场景 5）。
func (e *Engine) OnSXPublicBookUpdate(ctx context.Context, marketHash string, bestYesAsk, bestYesAskSz, bestNoAsk, bestNoAskSz float64, now time.Time) {
	marketHash = strings.TrimSpace(marketHash)
	if marketHash == "" {
		return
	}
	e.mu.Lock()
	e.updateSXTopLocked(marketHash, bestYesAsk, bestYesAskSz, bestNoAsk, bestNoAskSz, now)
	pair, hasPair := e.pairsByHash[marketHash]
	creds := e.creds
	// 滚球防毒流：SX 卖一 5 秒内急跌 >= 3%（聪明钱猛砸 SX）-> 无论实盘还是模拟盘，立刻 0 延迟急撤该场挂单并冷静期！
	// 热路径严格纯内存零日志；触发后重置采样基准，且已处于冷静期时不无限续期。
	var toxicCancels []*ActiveQuote
	if hasPair && pair.IsLive(now) && e.toxic != nil && e.cfg.LiveJumpWindowSec > 0 && e.cfg.LiveJumpThreshold > 0 {
		dropYes, _ := e.toxic.recordSXAsk(marketHash+":YES", bestYesAsk, now, e.cfg.LiveJumpWindowSec, e.cfg.LiveJumpThreshold)
		dropNo, _ := e.toxic.recordSXAsk(marketHash+":NO", bestNoAsk, now, e.cfg.LiveJumpWindowSec, e.cfg.LiveJumpThreshold)
		if dropYes || dropNo {
			cdSec := e.cfg.LiveJumpCooldownSec
			if cdSec <= 0 {
				cdSec = 30
			}
			until := now.Add(time.Duration(cdSec) * time.Second)
			if !e.cfg.SimOrdersEnabled {
				if e.trySetLiveToxicCooldownLocked(pair.MapKey, until, now) {
					e.liveSXDropCount.Add(1)
				}
			} else {
				e.liveSXDropCount.Add(1)
			}
			if dropYes {
				e.toxic.resetSX(marketHash+":YES", bestYesAsk, now)
			}
			if dropNo {
				e.toxic.resetSX(marketHash+":NO", bestNoAsk, now)
			}
			for _, buyYes := range []bool{true, false} {
				sl := quoteSlotKey{MarketHash: marketHash, BuyYes: buyYes}
				if q := e.activeQuotes[sl]; q != nil {
					toxicCancels = append(toxicCancels, q)
					delete(e.activeQuotes, sl)
					delete(e.orderIDToSlot, q.OrderID)
					if e.cfg.DynamicSizing.Enabled {
						e.dynMarkCancelInFlightLocked(q.OrderID)
					}
					e.lastSlotReason[sl] = "live_sx_rapid_drop"
				}
			}
		}
	}
	if len(toxicCancels) > 0 {
		e.mu.Unlock()
		for _, q := range toxicCancels {
			e.cancelTracked(ctx, creds, q, "live_sx_rapid_drop")
		}
		return
	}
	if !e.cfg.SimOrdersEnabled || !e.cfg.Enabled || e.globalTripped {
		e.mu.Unlock()
		return
	}
	type simTrigger struct {
		ev         SXFillEvent
		asyncDelay bool
	}
	hasLiveDelay := pair.IsLive(now) && pair.PolyDelaySec > 0
	var triggers []simTrigger

	checkSide := func(buyYes bool, bestAsk float64) {
		if !(bestAsk > 0 && bestAsk < 1) {
			return
		}
		slot := quoteSlotKey{MarketHash: marketHash, BuyYes: buyYes}
		q := e.activeQuotes[slot]
		if q == nil || !q.SimOrder || bestAsk > q.Price+1e-9 {
			return
		}
		top := e.sxBooks[marketHash]
		avail := top.ResidualYes
		if !buyYes {
			avail = top.ResidualNo
		}
		if avail < 0.5 {
			return // 同价位残余深度已耗尽，等新流动性再成交
		}
		fillShares := q.Shares
		if avail < fillShares {
			// 场景 4：部分成交防抖，避免同一条盘口快照 1 秒内反复切单
			if !q.LastSimPartialAt.IsZero() && now.Sub(q.LastSimPartialAt) < time.Second {
				return
			}
			fillShares = avail
		}
		ev := e.consumeSimQuoteLocked(slot, q, fillShares, now)
		// 消耗虚拟对手深度，防止同秒重挂后对同一档位连打
		top = e.sxBooks[marketHash]
		if buyYes {
			top.ResidualYes = math.Max(0, top.ResidualYes-fillShares)
		} else {
			top.ResidualNo = math.Max(0, top.ResidualNo-fillShares)
		}
		e.sxBooks[marketHash] = top
		triggers = append(triggers, simTrigger{
			ev:         ev,
			asyncDelay: e.simHedgeAsync && hasLiveDelay,
		})
	}

	checkSide(true, bestYesAsk)
	checkSide(false, bestNoAsk)
	e.mu.Unlock()

	for _, tr := range triggers {
		if tr.asyncDelay {
			ev := tr.ev
			go e.OnSXFill(ctx, ev)
		} else {
			e.OnSXFill(ctx, tr.ev)
		}
	}
}

func (e *Engine) sxBestAskLocked(marketHash string, buyYes bool) float64 {
	top, ok := e.sxBooks[marketHash]
	if !ok {
		return 0
	}
	if buyYes {
		return top.BestYesAsk
	}
	return top.BestNoAsk
}

// updateSXTopLocked 刷新 SX 顶层盘口；模拟残余深度仅在价位变化或深度增加时回补，避免重复快照把已吃深度灌回。
func (e *Engine) updateSXTopLocked(marketHash string, bestYesAsk, bestYesAskSz, bestNoAsk, bestNoAskSz float64, now time.Time) {
	prev, had := e.sxBooks[marketHash]
	next := sxTopBook{
		BestYesAsk:   bestYesAsk,
		BestYesAskSz: bestYesAskSz,
		BestNoAsk:    bestNoAsk,
		BestNoAskSz:  bestNoAskSz,
		ResidualYes:  bestYesAskSz,
		ResidualNo:   bestNoAskSz,
		UpdatedAt:    now,
	}
	if had {
		next.ResidualYes = refreshSimResidual(prev.BestYesAsk, prev.BestYesAskSz, prev.ResidualYes, bestYesAsk, bestYesAskSz)
		next.ResidualNo = refreshSimResidual(prev.BestNoAsk, prev.BestNoAskSz, prev.ResidualNo, bestNoAsk, bestNoAskSz)
	}
	e.sxBooks[marketHash] = next
}

func refreshSimResidual(prevAsk, prevAskSz, prevResidual, ask, askSz float64) float64 {
	if !(ask > 0 && ask < 1) {
		return 0
	}
	if !(prevAsk > 0) || math.Abs(ask-prevAsk) > 1e-9 {
		return math.Max(0, askSz) // 新价位：用交易所深度重置
	}
	residual := prevResidual
	if askSz > prevAskSz+1e-9 {
		// 同价位新增挂单：只回补增量
		residual += askSz - prevAskSz
	}
	if askSz >= 0 && residual > askSz {
		residual = askSz // 不超过当前可见深度
	}
	if residual < 0 {
		return 0
	}
	return residual
}

// ReconcileExchangeOrders 实盘定时对账：
//  1. 清理交易所存在、但本地不在账上的孤儿挂单（防止网络超时残留）；
//  2. 对本地存在、但交易所已消失的订单（可能漏收 WS 推送）移出本地，并回调 fetchMissingFills 补查漏对冲成交。
func (e *Engine) ReconcileExchangeOrders(
	ctx context.Context,
	exchangeOrders []httpentity.SxbetOrderView,
	fetchMissingFills func(ctx context.Context, q *ActiveQuote) []SXFillEvent,
) (orphanCancelled int, missingReconciled int) {
	exMap := make(map[string]httpentity.SxbetOrderView, len(exchangeOrders))
	for _, o := range exchangeOrders {
		if id := o.EffectiveOrderID(); id != "" {
			exMap[id] = o
		}
	}

	e.mu.Lock()
	if e.cfg.SimOrdersEnabled {
		e.mu.Unlock()
		return 0, 0
	}
	creds := e.creds
	localIDs := make(map[string]*ActiveQuote, len(e.activeQuotes))
	var missing []*ActiveQuote
	var missingIDs []string
	for slot, q := range e.activeQuotes {
		if q.SimOrder || e.inFlightSlots[slot] {
			continue
		}
		localIDs[q.OrderID] = q
		if _, exists := exMap[q.OrderID]; !exists {
			// 名单里没有，不代表交易所上没有。先按单号撤掉，撤成了再从本地忘掉。
			// 否则下一笔行情会再挂一张，旧单留在盘上，一次成交吃掉好几张。
			missing = append(missing, q)
			missingIDs = append(missingIDs, q.OrderID)
		}
	}
	// 检查是否有正在 in-flight 的 marketHash，避免误撤刚发出但尚未落入 activeQuotes 的合法挂单
	inFlightHashes := make(map[string]bool, len(e.inFlightSlots))
	for slot, busy := range e.inFlightSlots {
		if busy {
			inFlightHashes[slot.MarketHash] = true
		}
	}
	var orphanIDs []string
	for id, o := range exMap {
		if _, known := localIDs[id]; known {
			continue
		}
		if inFlightHashes[strings.TrimSpace(o.MarketHash)] {
			continue
		}
		orphanIDs = append(orphanIDs, id)
	}
	e.mu.Unlock()

	cancelIDs := make([]string, 0, len(orphanIDs)+len(missingIDs))
	cancelIDs = append(cancelIDs, orphanIDs...)
	cancelIDs = append(cancelIDs, missingIDs...)
	var cancelData *httpentity.SxbetCancelOrdersData
	cancelOK := true
	if len(cancelIDs) > 0 && (e.sx == nil || !creds.SXOK) {
		cancelOK = false
	}
	if len(cancelIDs) > 0 && e.sx != nil && creds.SXOK {
		data, err := e.sx.CancelOrdersByID(ctx, creds.SX, cancelIDs)
		if err != nil {
			cancelOK = false
			logger.WarnZ(ctx, "maker_arb-reconcile-cancel-orphans-err",
				zap.Int("count", len(cancelIDs)),
				zap.Error(err))
		} else {
			cancelData = data
		}
	}
	if !cancelOK {
		return 0, 0
	}
	var goneMissing []*ActiveQuote
	var goneOrphans []string
	for _, id := range orphanIDs {
		if cancelGone(cancelData, id) {
			goneOrphans = append(goneOrphans, id)
		} else {
			logger.WarnZ(ctx, "maker_arb-reconcile-orphan-still-live", zap.String("order_id", id))
		}
	}
	for _, q := range missing {
		if cancelGone(cancelData, q.OrderID) {
			goneMissing = append(goneMissing, q)
			continue
		}
		logger.WarnZ(ctx, "maker_arb-reconcile-missing-still-live", zap.String("order_id", q.OrderID))
	}
	if len(goneOrphans) > 0 {
		orphanCancelled = len(goneOrphans)
		logger.InfoZ(ctx, "maker_arb-reconcile-orphans-cancelled", zap.Strings("order_ids", goneOrphans))
	}
	e.mu.Lock()
	for _, q := range goneMissing {
		slot := quoteSlotKey{MarketHash: q.MarketHash, BuyYes: q.BuyYes}
		if cur := e.activeQuotes[slot]; cur != nil && cur.OrderID == q.OrderID {
			delete(e.activeQuotes, slot)
		}
		delete(e.orderIDToSlot, q.OrderID)
	}
	e.mu.Unlock()

	for _, q := range goneMissing {
		missingReconciled++
		if fetchMissingFills != nil {
			for _, ev := range fetchMissingFills(ctx, q) {
				e.OnSXFill(ctx, ev)
			}
		}
		// 对账补齐全部缺失成交后，确认该失踪单余量已撤销，释放冻结的 Vanished 额度。
		e.mu.Lock()
		e.dynOnCancelConfirmedLocked(q.OrderID, true)
		e.mu.Unlock()
	}
	return orphanCancelled, missingReconciled
}

// CancelAllActive 紧急清空所有挂单（实盘额外调 DELETE /orders-v3/all 兜底）。
// 全撤接口返回成功后仍可能有单留在盘上，所以再按活跃列表核对，没确认撤掉的继续留在本地。
func (e *Engine) CancelAllActive(ctx context.Context, reason string) {
	e.mu.Lock()
	e.cancelEpoch++
	creds := e.creds
	sim := e.cfg.SimOrdersEnabled
	snapshot := make([]*ActiveQuote, 0, len(e.activeQuotes))
	hasReal := false
	for _, q := range e.activeQuotes {
		snapshot = append(snapshot, q)
		if !q.SimOrder {
			hasReal = true
		}
		e.dynMarkCancelInFlightLocked(q.OrderID)
	}
	e.mu.Unlock()

	logger.InfoZ(ctx, "maker_arb-cancel-all-active", zap.String("reason", reason), zap.Bool("sim", sim))
	stillLive := map[string]bool{}
	if (!sim || hasReal) && e.sx != nil && creds.SXOK {
		if err := e.sx.CancelAllOrders(ctx, creds.SX); err != nil {
			logger.WarnZ(ctx, "maker_arb-sx-cancel-all-err", zap.String("reason", reason), zap.Error(err))
			for _, q := range snapshot {
				if !q.SimOrder {
					stillLive[q.OrderID] = true
				}
			}
		} else if leftover, err := e.sx.GetActiveOrders(ctx, creds.SX, ""); err != nil {
			logger.WarnZ(ctx, "maker_arb-sx-cancel-all-verify-err", zap.String("reason", reason), zap.Error(err))
			for _, q := range snapshot {
				if !q.SimOrder {
					stillLive[q.OrderID] = true
				}
			}
		} else {
			want := make(map[string]bool, len(snapshot))
			for _, q := range snapshot {
				if !q.SimOrder && q.OrderID != "" {
					want[q.OrderID] = true
				}
			}
			var remainIDs []string
			for _, o := range leftover {
				id := o.EffectiveOrderID()
				if want[id] {
					remainIDs = append(remainIDs, id)
				}
			}
			if len(remainIDs) > 0 {
				data, cerr := e.sx.CancelOrdersByID(ctx, creds.SX, remainIDs)
				if cerr != nil {
					logger.WarnZ(ctx, "maker_arb-sx-cancel-all-retry-err", zap.Strings("order_ids", remainIDs), zap.Error(cerr))
					for _, id := range remainIDs {
						stillLive[id] = true
					}
				} else {
					for _, id := range remainIDs {
						if !cancelGone(data, id) {
							stillLive[id] = true
						}
					}
				}
			}
		}
	}
	e.mu.Lock()
	for slot, q := range e.activeQuotes {
		if stillLive[q.OrderID] {
			continue
		}
		delete(e.activeQuotes, slot)
		delete(e.orderIDToSlot, q.OrderID)
		e.dynOnCancelConfirmedLocked(q.OrderID, q.SimOrder)
	}
	e.mu.Unlock()
	if len(stillLive) > 0 {
		ids := make([]string, 0, len(stillLive))
		for id := range stillLive {
			ids = append(ids, id)
		}
		logger.WarnZ(ctx, "maker_arb-sx-cancel-all-still-live", zap.String("reason", reason), zap.Strings("order_ids", ids))
	}
}

// Shutdown 优雅停机：先撤光所有挂单，再关闭 Heartbeat 定时器。
func (e *Engine) Shutdown(ctx context.Context) {
	e.CancelAllActive(ctx, "shutdown")
	e.mu.Lock()
	creds := e.creds
	sim := e.cfg.SimOrdersEnabled
	e.mu.Unlock()
	if !sim && e.sx != nil && creds.SXOK {
		_, _ = e.sx.SendHeartbeat(ctx, creds.SX, 0)
	}
}

// ResetCircuitBreaker 手动复位全局熔断（便于运维/测试）。
func (e *Engine) ResetCircuitBreaker() {
	e.mu.Lock()
	e.globalTripped = false
	e.globalTripReason = ""
	e.consecutiveHedgeFail = 0
	e.mu.Unlock()
}

// Stat 读取当前引擎运行指标快照。
func (e *Engine) Stat() EngineStat {
	e.mu.Lock()
	defer e.mu.Unlock()
	return EngineStat{
		ActiveQuotes:         len(e.activeQuotes),
		RealOrderCount:       e.realOrderCount.Load(),
		SimOrderCount:        e.simOrderCount.Load(),
		TotalExposureUSDC:    e.totalExposureUSDC,
		ConsecutiveHedgeFail: e.consecutiveHedgeFail,
		GlobalTripped:        e.globalTripped,
		GlobalTripReason:     e.globalTripReason,
	}
}

// ActiveQuoteFor 查询指定摊位当前挂单副本（供日志/测试检查）。
func (e *Engine) ActiveQuoteFor(marketHash string, buyYes bool) (*ActiveQuote, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.activeQuotes[quoteSlotKey{MarketHash: marketHash, BuyYes: buyYes}]
	if !ok || q == nil {
		return nil, false
	}
	cp := *q
	return &cp, true
}
