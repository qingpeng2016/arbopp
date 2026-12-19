package watchgroup

import (
	"context"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketmap"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

type LocalLegSender func(outcomeIndex int, platform string, buyYes bool, px, qty float64) (SendResult, error)
type LegSender func(outcomeIndex int, buyYes bool, px, qty float64, sideNo uint8) (SendResult, error)

func HasFB(platforms ...string) bool {
	for _, platform := range platforms {
		if platform == appcommon.PlatformFB {
			return true
		}
	}
	return false
}

// FBPolyOrderCheck 是已选定的两腿方向、下单限价和份额。
type FBPolyOrderCheck struct {
	FBIndex, PolyIndex      int
	PolyBuyYes              bool
	FBPrice, PolyPrice, Qty float64
	FBFee, PolyFee, MaxCost float64
}

type FireWindow func(arbID, strategyType string, triggerUnixMs int64, fn func())

type FireOpportunityResolver func(ctx context.Context, mapKey, arbOppNo, extData string, maxWait time.Duration) uint

// Ops 本组 watch 上由 strategy_entry 注入的行情以外能力（参数、发单、落库）。
// 约定：WS 热路径（盘口→选腿→发单）只读内存；机会/订单在 Fire 后异步落库。
type Ops struct {
	StrategyParams func() (maxCost, maxOrderQty float64)
	// FBMinStake config_strategy_threshold.fb_min_stake（Poly 最小 $1 为代码常量）。
	FBMinStake func() float64
	// MaxOrderAmount config_strategy_threshold.max_order_amount。0=不限制。
	MaxOrderAmount func() float64
	OneX2Limits    func() (yesTripleMax, noTripleMax float64)
	// FillShareMismatchPct 下单结果判定：各平台成交份额 (max-min)/max 上限。
	FillShareMismatchPct func() float64
	TradeFee             func(platform, category, sub string) float64
	CanTrade             func(platform string) bool
	// MapKeyHasOpenOrders 未终态订单阻塞（内存，reconcile 刷库）。
	MapKeyHasOpenOrders func(mapKey string) bool
	// TryAcquireMapKeyFire Fire 前占 map_key；false=仍有未终态或已被其它协程占用。
	TryAcquireMapKeyFire func(mapKey string) bool
	// ReleaseMapKeyFire 占 map_key 后未发单时释放。
	ReleaseMapKeyFire func(mapKey string)
	// GlobalFireLockEnabled 全进程仅一笔 Fire（config strategy_global_fire_lock_enabled）。
	GlobalFireLockEnabled func() bool
	TryAcquireGlobalFire  func() bool
	ReleaseGlobalFire     func()
	// TryReserveFireInterval 全进程两次 Fire 最小间隔（秒）；false=冷却中。
	TryReserveFireInterval func() bool
	// NoteOpenOrdersWritten 实盘落单后立刻记入内存。
	NoteOpenOrdersWritten func(mapKey string)
	AfterLivePair         func(orders []*persistententity.ArbBinaryOrder)
	// TryConsumeOrderSlot 实盘 Fire 前占坑（模拟盘 Entry 侧恒 true）；false=已达 max_order_count。
	TryConsumeOrderSlot func() bool
	// OrderCountSnapshot 当前已下单次数与内存上限（≤0 表示不限制）。
	OrderCountSnapshot func() (placed, max int64)
	SendOnOutcome      LegSender
	SendMockOnOutcome  LegSender
	// FBSaleOpen 下单前确认这个 FB outcome 仍开盘。false 或 error 时两边都不发。
	FBSaleOpen        func(outcomeIndex int, detail map[string]any) (open bool, err error)
	FBPolyJumpEnabled func() bool
	FBPolyJumpCheck   func(polyIndex int, buyYes bool, detail map[string]any) string
	// FBPolyCooldownProbe 仅采集冷却期间的 FB 行情证据，不改变拦截结果。
	FBPolyCooldownProbe func(FBPolyOrderCheck, map[string]any)
	// FBPolyCooldownRecheckAllowed 控制冷却期间完整双腿 REST 复核的开关和限频。
	FBPolyCooldownRecheckAllowed func(FBPolyOrderCheck, map[string]any) bool
	FBPolyRESTEnabled            func() bool
	FBPolyRESTCheck              func(FBPolyOrderCheck, map[string]any) string
	// FBPolyPlanSlippage 返回 REST 复核启用时，机会试算使用的实际发单滑点。
	FBPolyPlanSlippage func() (slippage float64, enabled bool)
	// NotifyPrefireBlocked 向 Lark 订单通知群发送已发现机会但被下单前风控拦截的通知。
	NotifyPrefireBlocked func(context.Context, string, []notification.FieldPair) error
	FlattenOnOutcome     func(outcomeIndex int, boughtYes bool, mine, other float64)
	// RecordDetectLatency WS收包→下单前 + 纯试算（kind=yesno|onextwo）；均不含发单。
	RecordDetectLatency func(kind, mapKey, platform string, wsElapsed, computeElapsed time.Duration)
	// RecordFireLatency 实盘 Fire 墙钟（kind=yesno|onextwo）；platforms=各腿平台。
	RecordFireLatency func(kind, mapKey string, platforms []string, elapsed time.Duration)
	// BookAgeMs 该平台最近一次盘口活动距今毫秒（官方 WS 或 TCP 镜像 touchWS）；无数据返回 -1。
	BookAgeMs              func(platform string) int64
	ResolveFireOpportunity FireOpportunityResolver
	// WithFireArbID 实盘 Fire 窗口内注入 arb_id + strategy_type；triggerUnixMs=本次 WS 触发毫秒时间戳。
	WithFireArbID FireWindow
	// FireTimeListJSON Fire 窗口结束后的 orders.time_list JSON（发起方多平台 key）。
	FireTimeListJSON func() string
	// SimOrdersEnabled 当前是否模拟下单（写 orders.is_sim）。
	SimOrdersEnabled func() bool
	OppRepo          func() persistentrepo.ArbBinaryOpportunityRepo
	OrderRepo        func() persistentrepo.ArbBinaryOrderRepo
	BookRepo         func() persistentrepo.OrderBookRepo
	BooksJSONForPair func(outcomeIndexA, outcomeIndexB int) string
	BookRowsForPair  func(view book.Snapshot, outcomeIndexA, outcomeIndexB int) []*persistententity.OrderBook

	BacktestMode      bool
	BacktestTaskID    uint
	BacktestOppRepo   func() persistentrepo.BacktestArbBinaryOpportunityRepo
	BacktestOrderRepo func() persistentrepo.BacktestOrderRepo
	SnapshotNow       func() time.Time
	SnapshotAtMs      func() int64
}

// Watch 一组 map_key 的内存盘口与 outcome 行（yesno 策略直接读写字段/方法）。
type Watch struct {
	Ctx      context.Context
	MapKey   string
	Outcomes []persistententity.MarketOutcome
	// MarketsByRowID 本组 outcome 关联的父场次，用于落库 competition_en 等。
	MarketsByRowID map[uint]persistententity.Market
	ByToken        map[string]int
	ByTicker       map[string]int
	ByPredict      map[string]int
	BySxbet        map[string]int
	OutcomeKeys    map[uint]string
	Books          *book.Store
	Ops            Ops
	bookEventMu    sync.Mutex
	mockFireMu     sync.Mutex
}

// TryAcquireMockFire serializes simulated orders without reserving a live map key.
func (w *Watch) TryAcquireMockFire() bool { return w.mockFireMu.TryLock() }

func (w *Watch) ReleaseMockFire() { w.mockFireMu.Unlock() }

// ApplyBookEvent publishes one feed event, including any derived NO books.
func (w *Watch) ApplyBookEvent(apply func() bool) bool {
	w.bookEventMu.Lock()
	defer w.bookEventMu.Unlock()
	return apply()
}

func (w *Watch) StrategySnapshot() (book.Snapshot, time.Time) {
	w.bookEventMu.Lock()
	view := w.Books.Snapshot()
	w.bookEventMu.Unlock()
	at := view.At
	if w.Ops.BacktestMode && w.Ops.SnapshotNow != nil {
		at = w.Ops.SnapshotNow()
	}
	return view, at
}

func (w *Watch) Context() context.Context { return w.Ctx }

func (w *Watch) Store() *book.Store { return w.Books }

func (w *Watch) OutcomeCount() int { return len(w.Outcomes) }

func (w *Watch) OutcomeAt(outcomeIndex int) *persistententity.MarketOutcome {
	if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) {
		return nil
	}
	return &w.Outcomes[outcomeIndex]
}

func (w *Watch) OutcomeGroupKeyAt(outcomeIndex int) string {
	if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) {
		return ""
	}
	oc := &w.Outcomes[outcomeIndex]
	if key, ok := w.OutcomeKeys[oc.ID]; ok {
		return key
	}
	return marketmap.OutcomeGroupKeyForWatch(oc, w.MapKey)
}

func (w *Watch) OutcomeIndex(outcomeID uint) (int, bool) {
	if outcomeID == 0 {
		return 0, false
	}
	for i := range w.Outcomes {
		if w.Outcomes[i].ID == outcomeID {
			return i, true
		}
	}
	return 0, false
}
