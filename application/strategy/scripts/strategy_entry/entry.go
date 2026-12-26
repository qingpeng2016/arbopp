package strategyentry

import (
	"context"
	"fmt"
	"go.uber.org/zap"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/appendopp"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketmap"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/distributed"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/persist"
	entrystat "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/stat"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/wsbookqueue"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// Entry 常驻监控已核对场次。调度每次调用 Run 只负责把循环拉起来。
// 行情回调里直接比较卖一并发两笔 FAK。落库在别的协程。
type Entry struct {
	marketRepo         persistentrepo.MarketRepo
	outcomeRepo        persistentrepo.MarketOutcomeRepo
	bookRepo           persistentrepo.OrderBookRepo
	wsBookQueue        *wsbookqueue.Queue
	thresholdRepo      persistentrepo.ConfigStrategyThresholdRepo
	feeRepo            persistentrepo.ConfigStrategyFeeRepo
	oppRepo            persistentrepo.ArbBinaryOpportunityRepo
	orderRepo          persistentrepo.ArbBinaryOrderRepo
	monitorOrderRepo   persistentrepo.MonitorOrderRepo
	configStrategyRepo persistentrepo.ConfigStrategyRepo
	statRepo           persistentrepo.StatKVRepo
	platformRepo       persistentrepo.PlatformRepo
	accountRepo        persistentrepo.AccountRepo
	poly               httprepo.PolymarketRepo
	kalshi             httprepo.KalshiRepo
	predict            httprepo.PredictRepo
	sxbet              httprepo.SxbetRepo
	fb                 httprepo.FBRepo
	fbExecutor         httprepo.FBExecutorRepo
	appendRunner       *appendopp.Runner
	distributed        *distributed.Runtime

	mu      sync.Mutex
	run     bool               // 为真表示监控循环已启动
	stop    context.CancelFunc // 调用它才会停掉循环
	done    chan struct{}
	watches map[string]*running
	flush   *persist.Flush

	httpFeed     atomic.Bool
	paramBox     atomic.Value
	credBox      atomic.Value
	wsStaggerBox atomic.Value
	// openOrderKeysBox：仍有未终态订单的 比赛+策略锁键集合（reconcile 刷库；WS 热路径只读内存）。
	openOrderKeysBox atomic.Value
	// warnKalshiKey 没有 Kalshi 签名账户时只打一次日志。
	warnKalshiKey atomic.Bool
	// orderCount 本进程 Fire 占坑次数（与 max_order_count 共用）。
	orderCount       atomic.Int64
	fireCooldownMu   sync.Mutex
	fireCooldown     map[string]time.Time // 比赛+策略锁键 → 冷却截止
	mapKeyPinsMu     sync.Mutex
	mapKeyPins       map[string]time.Time // 比赛+策略锁键，Fire 后 pinned 到首 sync / 非终态清除
	detectLatYesno   *DetectLatency
	detectLatOnextwo *DetectLatency
	fireLatYesno     *DetectLatency
	fireLatOnextwo   *DetectLatency
	fbPrewarmMu      sync.Mutex
	// fbSubmitMu serializes account-level FB submissions and spaces them to avoid
	// the exchange burst limit shared by all watched map keys.
	fbSubmitMu   sync.Mutex
	fbLastSubmit time.Time
	fbPrewarmAt  map[int64]time.Time // match_id → last prewarm
	endedMapKeys map[string]struct{} // FB ms=0，已结束，不再纳入策略
	// fbUserBox 登录 user-token + api_base。只在 reconcile 从 platform.user_token 刷新，下单热路径只读这里。
	fbUserBox atomic.Value
	// fbSaleGate 封盘状态。正在盯的场在 20s reconcile 里后台复检，发单路径不查开盘状态。
	fbSaleGate *fbSaleGate
}

type running struct {
	cancel   context.CancelFunc
	done     chan struct{}
	sig      string
	mapKey   string
	group    group
	httpFeed bool
	ws       *watch
}

// NewEntry 装上仓库和两家交易所客户端。阈值、账号先放默认空值。
func NewEntry(
	marketRepo persistentrepo.MarketRepo,
	outcomeRepo persistentrepo.MarketOutcomeRepo,
	bookRepo persistentrepo.OrderBookRepo,
	wsBookQueue *wsbookqueue.Queue,
	thresholdRepo persistentrepo.ConfigStrategyThresholdRepo,
	feeRepo persistentrepo.ConfigStrategyFeeRepo,
	oppRepo persistentrepo.ArbBinaryOpportunityRepo,
	orderRepo persistentrepo.ArbBinaryOrderRepo,
	configStrategyRepo persistentrepo.ConfigStrategyRepo,
	statRepo persistentrepo.StatKVRepo,
	platformRepo persistentrepo.PlatformRepo,
	accountRepo persistentrepo.AccountRepo,
	poly httprepo.PolymarketRepo,
	kalshi httprepo.KalshiRepo,
	predict httprepo.PredictRepo,
	sxbet httprepo.SxbetRepo,
	nodeCfgRepo persistentrepo.NodeConfigRepo,
	nodeRouteRepo persistentrepo.NodeRouteRepo,
	fb httprepo.FBRepo,
	fbExecutor httprepo.FBExecutorRepo,
	monitorOrderRepo persistentrepo.MonitorOrderRepo,
) *Entry {
	e := &Entry{
		marketRepo:         marketRepo,
		outcomeRepo:        outcomeRepo,
		bookRepo:           bookRepo,
		wsBookQueue:        wsBookQueue,
		thresholdRepo:      thresholdRepo,
		feeRepo:            feeRepo,
		oppRepo:            oppRepo,
		orderRepo:          orderRepo,
		monitorOrderRepo:   monitorOrderRepo,
		configStrategyRepo: configStrategyRepo,
		statRepo:           statRepo,
		platformRepo:       platformRepo,
		accountRepo:        accountRepo,
		poly:               poly,
		kalshi:             kalshi,
		predict:            predict,
		sxbet:              sxbet,
		fb:                 fb,
		fbExecutor:         fbExecutor,
		appendRunner:       appendopp.New(nil),
		watches:            map[string]*running{},
		endedMapKeys:       map[string]struct{}{},
		fbSaleGate:         &fbSaleGate{closed: map[string]bool{}, sminAlert: map[string]float64{}},
		detectLatYesno:     NewDetectLatency(),
		detectLatOnextwo:   NewDetectLatency(),
		fireLatYesno:       NewDetectLatency(),
		fireLatOnextwo:     NewDetectLatency(),
	}
	node := conf.GetRunNode()
	if node != "" && node != "ALL" {
		e.distributed = distributed.New(distributed.Config{
			Node: node, NodeConfig: nodeCfgRepo, NodeRoute: nodeRouteRepo,
			Threshold: thresholdRepo, Stat: statRepo,
		})
	}
	e.paramBox.Store(defaultParams())
	e.credBox.Store(creds{})
	e.wsStaggerBox.Store(marketmap.WsStaggerMs{MinMs: marketmap.DefaultWsStaggerMinMs, MaxMs: marketmap.DefaultWsStaggerMaxMs})
	e.fbUserBox.Store(FBUserSession{})
	if e.appendRunner != nil {
		e.appendRunner.SetOnSuccess(e.markAppendArbOppNo)
	}
	return e
}

// AppendRunner is exposed to the scheduler as a separate script task. The
// worker itself remains owned by strategy_entry so callbacks can use the live
// watch and its in-memory credentials without crossing package boundaries.
func (e *Entry) AppendRunner() *appendopp.Runner {
	if e == nil {
		return nil
	}
	return e.appendRunner
}

func (e *Entry) markAppendArbOppNo(sourceArbOppNo, appendArbOppNo string) {
	if e == nil || e.orderRepo == nil || strings.TrimSpace(sourceArbOppNo) == "" || strings.TrimSpace(appendArbOppNo) == "" {
		return
	}
	// The original SaveGrabHit is asynchronous. Retry briefly so the linkage is
	// applied whether append wins the race with the original order insert or not.
	go func() {
		for _, delay := range []time.Duration{0, 50 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second} {
			if delay > 0 {
				time.Sleep(delay)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := e.orderRepo.UpdateAppendArbOppNo(ctx, sourceArbOppNo, appendArbOppNo)
			cancel()
			if err != nil {
				continue
			}
		}
	}()
}

func (e *Entry) wsStaggerBounds() marketmap.WsStaggerMs {
	if e == nil {
		return marketmap.WsStaggerMs{MinMs: marketmap.DefaultWsStaggerMinMs, MaxMs: marketmap.DefaultWsStaggerMaxMs}
	}
	v := e.wsStaggerBox.Load()
	if v == nil {
		return marketmap.WsStaggerMs{MinMs: marketmap.DefaultWsStaggerMinMs, MaxMs: marketmap.DefaultWsStaggerMaxMs}
	}
	return v.(marketmap.WsStaggerMs)
}

func (e *Entry) predictAPIKey() string {
	c := e.credsNow()
	if c.predictKeyOK {
		return strings.TrimSpace(c.predictAPIKey)
	}
	return ""
}

func (e *Entry) sxbetAPIKey() string {
	if e == nil || e.sxbet == nil {
		return ""
	}
	return strings.TrimSpace(e.sxbet.APIKey())
}

// Params 读当前门槛。比较卖一时直接拿这份，不再查库。
func (e *Entry) Params() Params {
	v := e.paramBox.Load()
	if v == nil {
		return defaultParams()
	}
	return v.(Params)
}

// OrderCount 本进程已占坑的实盘下单次数（只读内存）。
func (e *Entry) OrderCount() int64 {
	if e == nil {
		return 0
	}
	return e.orderCount.Load()
}

// mapKeyFireCooldown 同一 map_key 成功 Fire 后的短冷却（sim/实盘一致，防 WS 连打）。
const mapKeyFireCooldown = 3 * time.Second

// openOrderPersistGrace 异步落库 + 对端 RELAY_IN 写入前，内存先挡一段时间。
const openOrderPersistGrace = 5 * time.Second

type strategyLockOrderRepo interface {
	ListNonTerminalStrategyKeys(context.Context) ([]string, error)
	HasNonTerminalByStrategyKey(context.Context, string, string) (bool, error)
}

// MapKeyInFireCooldown 冷却期内视为「有未完成单」，阻塞新开仓。
func (e *Entry) MapKeyInFireCooldown(mapKey string) bool {
	if e == nil {
		return false
	}
	mapKey = strings.TrimSpace(mapKey)
	if mapKey == "" {
		return false
	}
	now := time.Now()
	e.fireCooldownMu.Lock()
	defer e.fireCooldownMu.Unlock()
	if e.fireCooldown == nil {
		return false
	}
	until, ok := e.fireCooldown[mapKey]
	return ok && now.Before(until)
}

// MarkMapKeyFireCooldown Fire 成功后调用。
func (e *Entry) MarkMapKeyFireCooldown(mapKey string) {
	if e == nil {
		return
	}
	mapKey = strings.TrimSpace(mapKey)
	if mapKey == "" {
		return
	}
	e.fireCooldownMu.Lock()
	defer e.fireCooldownMu.Unlock()
	if e.fireCooldown == nil {
		e.fireCooldown = make(map[string]time.Time)
	}
	e.fireCooldown[mapKey] = time.Now().Add(mapKeyFireCooldown)
}

// TryConsumeOrderSlot 下单前占一次名额：已达 MaxOrderCount 则 false（只写机会表）。
// MaxOrderCount≤0 表示不限制，仍递增计数。热路径不读库。
func (e *Entry) TryConsumeOrderSlot() bool {
	if e == nil {
		return false
	}
	max := e.Params().MaxOrderCount
	if max <= 0 {
		e.orderCount.Add(1)
		return true
	}
	for {
		cur := e.orderCount.Load()
		if cur >= max {
			return false
		}
		if e.orderCount.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// refreshOpenOrderKeys reconcile 刷未终态 map_key 到内存（WS 热路径禁止查 orders 表）。
func (e *Entry) refreshOpenOrderKeys(ctx context.Context) {
	out := map[string]struct{}{}
	if e.orderRepo != nil {
		// Live execution uses one match-wide lock for every strategy.  Reconcile
		// raw map keys so a non-terminal order from any strategy blocks the whole
		// match after restart.
		keys, err := e.orderRepo.ListNonTerminalMapKeys(ctx)
		if err != nil {
			notification.SendErrorLog(ctx, "strategy_entry-ListNonTerminalMapKeysFailed", zap.Error(err))
			if v := e.openOrderKeysBox.Load(); v != nil {
				return
			}
		} else {
			for _, k := range keys {
				k = strings.TrimSpace(k)
				if k != "" {
					out[k] = struct{}{}
				}
			}
		}
	}
	now := time.Now()
	e.mapKeyPinsMu.Lock()
	defer e.mapKeyPinsMu.Unlock()
	for k, since := range e.mapKeyPins {
		if since.IsZero() || now.Sub(since) < openOrderPersistGrace || e.orderRepo == nil {
			continue
		}
		var nt bool
		var err error
		if scoped, ok := e.orderRepo.(strategyLockOrderRepo); ok {
			if rawMapKey, strategyType, valid := watchgroup.SplitStrategyLockKey(k); valid {
				nt, err = scoped.HasNonTerminalByStrategyKey(ctx, rawMapKey, strategyType)
			} else {
				nt, err = e.orderRepo.HasNonTerminalByMapKey(ctx, k)
			}
		} else {
			nt, err = e.orderRepo.HasNonTerminalByMapKey(ctx, k)
		}
		if err != nil {
			continue
		}
		if nt {
			out[k] = struct{}{}
		} else {
			delete(e.mapKeyPins, k)
			delete(out, k)
		}
	}
	e.openOrderKeysBox.Store(out)
}

// MapKeyHasOpenOrders 判断该场是否有在途订单或数据库订单保护。
func (e *Entry) MapKeyHasOpenOrders(mapKey string) bool {
	mapKey = strings.TrimSpace(mapKey)
	if e == nil || mapKey == "" {
		return false
	}
	e.mapKeyPinsMu.Lock()
	_, pinned := e.mapKeyPins[mapKey]
	e.mapKeyPinsMu.Unlock()
	return pinned || e.hasCachedOpenOrderKey(mapKey)
}

// MapKeyOrderBlockSource 返回同场开仓保护的来源，热路径只读内存。
func (e *Entry) MapKeyOrderBlockSource(mapKey string) string {
	mapKey = strings.TrimSpace(mapKey)
	if e == nil || mapKey == "" {
		return ""
	}
	e.mapKeyPinsMu.Lock()
	defer e.mapKeyPinsMu.Unlock()
	if e.hasCachedOpenOrderKey(mapKey) {
		return "database_order_protection"
	}
	if since, pinned := e.mapKeyPins[mapKey]; pinned && since.IsZero() {
		return "in_flight_order"
	}
	if e.MapKeyInFireCooldown(mapKey) {
		return "fire_cooldown"
	}
	if _, pinned := e.mapKeyPins[mapKey]; pinned {
		return "awaiting_order_sync"
	}
	return ""
}

func (e *Entry) hasCachedOpenOrderKey(mapKey string) bool {
	v := e.openOrderKeysBox.Load()
	if v == nil {
		return false
	}
	_, ok := v.(map[string]struct{})[mapKey]
	return ok
}

// TryAcquireMapKeyFire Fire 前原子占住 map_key（防并发 WS 在落库前连打）。
func (e *Entry) TryAcquireMapKeyFire(mapKey string) bool {
	mapKey = strings.TrimSpace(mapKey)
	if e == nil || mapKey == "" {
		return false
	}
	e.mapKeyPinsMu.Lock()
	defer e.mapKeyPinsMu.Unlock()
	if _, pinned := e.mapKeyPins[mapKey]; pinned || e.hasCachedOpenOrderKey(mapKey) || e.MapKeyInFireCooldown(mapKey) {
		return false
	}
	if e.mapKeyPins == nil {
		e.mapKeyPins = make(map[string]time.Time)
	}
	// 发单中不能因 5s 落库宽限期已过而解锁；写入回调才开始计时。
	e.mapKeyPins[mapKey] = time.Time{}
	go e.scheduleMapKeyOpenRefresh(mapKey)
	return true
}

// ReleaseMapKeyFire 释放当前发单占位。数据库订单保护独立保留。
func (e *Entry) ReleaseMapKeyFire(mapKey string) {
	mapKey = strings.TrimSpace(mapKey)
	if e == nil || mapKey == "" {
		return
	}
	e.mapKeyPinsMu.Lock()
	if since, ok := e.mapKeyPins[mapKey]; ok && since.IsZero() {
		delete(e.mapKeyPins, mapKey)
	}
	e.mapKeyPinsMu.Unlock()
}

// removeOpenOrderKey 在持有 mapKeyPinsMu 时更新数据库订单快照。
func (e *Entry) removeOpenOrderKey(mapKey string) {
	cur := map[string]struct{}{}
	if v := e.openOrderKeysBox.Load(); v != nil {
		for k := range v.(map[string]struct{}) {
			if k != mapKey {
				cur[k] = struct{}{}
			}
		}
	}
	e.openOrderKeysBox.Store(cur)
}

// MarkMapKeyOpenOrders 落库/异步写单后刷新 pin（Fire 前已 TryAcquire 时主要为延长保护窗）。
func (e *Entry) MarkMapKeyOpenOrders(mapKey string) {
	mapKey = strings.TrimSpace(mapKey)
	if e == nil || mapKey == "" {
		return
	}
	e.mapKeyPinsMu.Lock()
	if e.mapKeyPins == nil {
		e.mapKeyPins = make(map[string]time.Time)
	}
	e.mapKeyPins[mapKey] = time.Now()
	e.mapKeyPinsMu.Unlock()
}

// scheduleMapKeyOpenRefresh 落库/对端写单后提前刷新内存终态（不等 20s reconcile）。
func (e *Entry) scheduleMapKeyOpenRefresh(mapKey string) {
	if e == nil {
		return
	}
	mapKey = strings.TrimSpace(mapKey)
	if mapKey == "" {
		return
	}
	for _, d := range []time.Duration{400 * time.Millisecond, 2 * time.Second, 6 * time.Second} {
		time.Sleep(d)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		e.refreshMapKeyOpenState(ctx, mapKey)
		cancel()
	}
}

func (e *Entry) refreshMapKeyOpenState(ctx context.Context, mapKey string) {
	if e == nil || e.orderRepo == nil {
		return
	}
	mapKey = strings.TrimSpace(mapKey)
	if mapKey == "" {
		return
	}
	e.mapKeyPinsMu.Lock()
	since, pinned := e.mapKeyPins[mapKey]
	e.mapKeyPinsMu.Unlock()
	if !pinned {
		return
	}
	if since.IsZero() || time.Since(since) < openOrderPersistGrace {
		return
	}
	var nt bool
	var err error
	if scoped, ok := e.orderRepo.(strategyLockOrderRepo); ok {
		if rawMapKey, strategyType, valid := watchgroup.SplitStrategyLockKey(mapKey); valid {
			nt, err = scoped.HasNonTerminalByStrategyKey(ctx, rawMapKey, strategyType)
		} else {
			nt, err = e.orderRepo.HasNonTerminalByMapKey(ctx, mapKey)
		}
	} else {
		nt, err = e.orderRepo.HasNonTerminalByMapKey(ctx, mapKey)
	}
	if err != nil || nt {
		return
	}
	e.mapKeyPinsMu.Lock()
	if current, ok := e.mapKeyPins[mapKey]; !ok || !current.Equal(since) {
		e.mapKeyPinsMu.Unlock()
		return
	}
	delete(e.mapKeyPins, mapKey)
	e.removeOpenOrderKey(mapKey)
	e.mapKeyPinsMu.Unlock()
}

// Run 启动监控循环。已经在跑时直接返回。
func (e *Entry) Run(context.Context) {
	if e == nil {
		return
	}

	// 卡住只在程序启动的第一次启动
	e.mu.Lock()
	if e.run {
		e.mu.Unlock()
		return
	}

	// 进入循环后，程序不退出的情况下，动态的WS新增和删除，就由下面loop来处理了
	ctx, stop := context.WithCancel(context.Background())
	e.run = true
	e.stop = stop
	e.done = make(chan struct{})
	e.watches = map[string]*running{}
	e.mu.Unlock()
	go e.loop(ctx)
}

// 整个程序停止的时候，需要调用这个来停止全部WS是
func (e *Entry) Stop() {
	if e == nil {
		return
	}
	if e.appendRunner != nil {
		e.appendRunner.Stop()
	}
	e.mu.Lock()
	stop := e.stop
	done := e.done
	e.run = false
	e.stop = nil
	e.mu.Unlock()
	if stop != nil {
		stop()
	}
	e.stopNodeMode()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		notification.SendErrorLog(context.Background(), "strategy_entry-stop-timeout")
	}
}

// loop 先对一次账，之后每 20 秒再对一次。行情不走这里。1
func (e *Entry) loop(ctx context.Context) {
	defer close(e.done)
	if err := e.initNodeMode(ctx); err != nil {
		notification.SendErrorLog(ctx, "strategy_entry-node-mode-fatal", zap.Error(err),
			zap.String("node", conf.GetRunNode()))
		_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "strategy_entry 未启动(节点配置失败)", []notification.FieldPair{
			{Key: "node", Value: conf.GetRunNode()},
			{Key: "error", Value: err.Error()},
		})
		return
	}
	defer e.stopNodeMode()
	e.flush = persist.Start(e.bookRepo, e.oppRepo)
	defer e.flush.Stop()
	defer e.stopWatches()
	if e.fb != nil {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		var fbPollers sync.WaitGroup
		fbPollers.Go(func() { e.pollFB(pollCtx) })
		if e.fb.HasQuoteCurrency() {
			fbPollers.Go(func() { e.pollEndedFBMatches(pollCtx) })
		}
		defer func() {
			cancelPoll()
			fbPollers.Wait()
		}()
	}
	httpCtx, cancelHTTP := context.WithCancel(ctx)
	httpDone := make(chan struct{})
	go func() {
		defer close(httpDone)
		e.pollStrategyHTTP(httpCtx)
	}()
	defer func() {
		cancelHTTP()
		<-httpDone
	}()
	var wallet predictWalletWatch
	defer wallet.stop()
	e.reconcile(ctx, &wallet)
	tick := time.NewTicker(20 * time.Second)
	hb := time.NewTicker(2 * time.Minute)
	defer tick.Stop()
	defer hb.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.reconcile(ctx, &wallet)
		case <-hb.C:
			e.notifyWSHeartbeat(ctx)
		}
	}
}

// reconcile 刷新阈值和账号。场次没变就接着盯，变了就换掉那一组。
func (e *Entry) reconcile(ctx context.Context, wallet *predictWalletWatch) {
	if ctx.Err() != nil {
		return
	}
	prevAmount := e.Params().MaxOrderAmount
	params := e.loadParams(ctx)
	e.paramBox.Store(params)
	if params.MaxOrderAmount != prevAmount {
		logger.InfoZ(ctx, "strategy_entry-max-order-amount",
			zap.Float64("max_order_amount", params.MaxOrderAmount))
	}
	e.wsStaggerBox.Store(e.loadWsStagger(ctx))
	e.refreshCreds(ctx)
	e.refreshFBUserToken(ctx)
	e.refreshOpenOrderKeys(ctx)

	// 取比赛信息（同一个比赛多平台分为一组）
	groups, _, err := e.loadGroups(ctx)
	if err != nil {
		notification.SendErrorLog(ctx, "strategy_entry-LoadGroupsFailed", zap.Error(err))
		e.refreshPredictWallet(ctx, wallet, params.SimOrdersEnabled || e.httpFeed.Load())
		return
	}
	want := make(map[string]group, len(groups))
	for _, g := range groups {
		want[g.MapKey] = g
	}
	httpFeed, err := loadMarketFeedMode(ctx, e.thresholdRepo)
	if err != nil {
		notification.SendErrorLog(ctx, "strategy_entry-feed-mode-invalid", zap.Error(err))
		httpFeed = e.httpFeed.Load()
	}
	e.refreshPredictWallet(ctx, wallet, params.SimOrdersEnabled || httpFeed)
	e.mu.Lock()
	for k := range e.endedMapKeys {
		delete(want, k)
	}
	e.httpFeed.Store(httpFeed)
	removed := 0
	for k, rw := range e.watches {
		g, ok := want[k]
		// 如果比赛全局watches（也就是比赛没结束），且签名OK，就不管继续它跑。
		// 否则就delete(e.watches, k)
		if ok && signature(g) == rw.sig && rw.httpFeed == httpFeed {
			rw.group = g
			observed := time.Now()
			closed, quotes := e.probeFBSale(ctx, g)
			if rw.ws != nil && len(quotes) > 0 {
				rw.ws.applyFBLiveQuotes(quotes, observed)
			}
			e.alertFBMinStake(ctx, k, quotes)
			if closed {
				e.noteFBSaleGate(ctx, k, true)
				rw.cancel()
				delete(e.watches, k)
				removed++
			} else {
				e.noteFBSaleGate(ctx, k, false)
			}
			continue
		}
		// 关闭ws
		rw.cancel()
		// 全局watches中删除
		delete(e.watches, k)
		removed++
	}

	// 新增比赛：进行可能的开启。
	added := 0
	for k, g := range want {
		if _, ok := e.watches[k]; ok {
			continue
		}
		if e.fbGroupMarketClosed(ctx, g) {
			e.noteFBSaleGate(ctx, k, true)
			continue
		}
		e.noteFBSaleGate(ctx, k, false)
		// 新增不在全局watches中的比赛，进行开启监控
		wctx, cancel := context.WithCancel(ctx)
		rw := &running{cancel: cancel, done: make(chan struct{}), sig: signature(g), mapKey: k, group: g, httpFeed: httpFeed}
		e.watches[k] = rw
		go e.runWatch(wctx, rw, g)
		added++
	}

	// 消息通知
	running := len(e.watches)
	e.mu.Unlock()
	notifyWatchSummary(ctx, removed, added, running)
}

// notifyWSHeartbeat 每 5 分钟对比库内应对场次与各平台应连 WS，汇报实际心跳正常数及差异。
func (e *Entry) notifyWSHeartbeat(ctx context.Context) {
	if e == nil {
		return
	}
	feed := marketFeedWS
	if e.httpFeed.Load() {
		feed = marketFeedHTTP
	}
	platforms := WSHeartbeatPlatforms()
	shouldGroups, matched, loadErr := e.loadGroups(ctx)
	beforeEnded := len(shouldGroups)
	shouldGroups = e.omitEndedGroups(shouldGroups)
	matched -= beforeEnded - len(shouldGroups)
	if matched < 0 {
		matched = 0
	}
	beforeFBSaleClosed := len(shouldGroups)
	shouldGroups = e.omitFBSaleClosedGroups(shouldGroups)
	matched -= beforeFBSaleClosed - len(shouldGroups)
	if matched < 0 {
		matched = 0
	}
	shouldN := len(shouldGroups)
	shouldWS := expectedWSCounts(e, shouldGroups)
	shouldMirror := expectedMirrorRelayCounts(e, shouldGroups)

	type tally struct {
		inRun, ok int
	}
	byPlat := map[string]tally{}
	for _, p := range platforms {
		byPlat[p] = tally{}
	}
	wantByKey := make(map[string]group, len(shouldGroups))
	for _, g := range shouldGroups {
		wantByKey[g.MapKey] = g
	}
	runningN := 0
	fbListening := make(map[string]*fbHTTPStatus)
	e.mu.Lock()
	for key, rw := range e.watches {
		if e.fbSaleClosedMapKey(rw.mapKey, wantByKey) {
			continue
		}
		runningN++
		if rw.ws != nil {
			if status := rw.ws.fbHTTP.Load(); status != nil {
				fbListening[key] = status
			}
		}
		for _, p := range platforms {
			exp := false
			healthy := false
			if rw.ws != nil {
				exp, healthy = rw.ws.wsLinkOK(p)
			} else if g, ok := wantByKey[rw.mapKey]; ok {
				exp = groupHasPlatformMarket(g.MarketsByRowID, p)
			}
			if !exp {
				continue
			}
			t := byPlat[p]
			t.inRun++
			if healthy {
				t.ok++
			}
			byPlat[p] = t
		}
	}
	e.mu.Unlock()

	allOK := true
	fields := []notification.FieldPair{
		{Key: "应对场次(库)", Value: strconv.Itoa(shouldN)},
		{Key: "在跑场次", Value: strconv.Itoa(runningN)},
	}
	if loadErr != nil {
		fields = append(fields, notification.FieldPair{Key: "加载场次", Value: "失败"})
		allOK = false
	} else if shouldN != runningN {
		fields = append(fields, notification.FieldPair{
			Key:   "场次差异",
			Value: fmt.Sprintf("在跑%d 应对%d (差%d)", runningN, shouldN, runningN-shouldN),
		})
		allOK = false
	} else {
		fields = append(fields, notification.FieldPair{Key: "场次差异", Value: "无"})
	}
	if matched > shouldN {
		fields = append(fields, notification.FieldPair{
			Key:   "库内匹配",
			Value: fmt.Sprintf("共%d组(仅跑前%d)", matched, shouldN),
		})
	}

	sumShould, sumOK := 0, 0
	for _, p := range platforms {
		want := shouldWS[p]
		mirrorWant := shouldMirror[p]
		t := byPlat[p]
		if want > 0 {
			sumShould += want
			sumOK += t.ok
		}
		val := "未配置"
		if strings.EqualFold(p, appcommon.PlatformSxbet) && want > 0 && strings.TrimSpace(e.sxbetAPIKey()) == "" {
			val = fmt.Sprintf("0/%d 未配置api_key", want)
			allOK = false
		} else if want > 0 {
			if want != t.inRun || t.ok != want {
				allOK = false
			}
			state := "正常"
			if t.ok != want || t.inRun != want {
				state = "异常"
			}
			val = fmt.Sprintf("%d/%d %s", t.ok, want, state)
			if t.inRun != want {
				val += fmt.Sprintf(" (在连%d)", t.inRun)
			}
			fields = append(fields, notification.FieldPair{Key: p + " " + feed, Value: val})
		} else if mirrorWant > 0 {
			state := "正常"
			if t.ok != mirrorWant || t.inRun != mirrorWant {
				state = "异常"
				allOK = false
			}
			val = fmt.Sprintf("%d/%d %s", t.ok, mirrorWant, state)
			if e.distributed != nil {
				if guard := e.distributed.Guard(); guard != nil {
					if line := guard.HeartbeatLine(p); line != "" {
						val += " | " + line
					}
				}
			}
			label := p + " 镜像(TCP)"
			if feed == marketFeedHTTP {
				label = p + " HTTP 镜像(TCP)"
			}
			fields = append(fields, notification.FieldPair{Key: label, Value: val})
		} else if want == 0 && mirrorWant == 0 {
			fields = append(fields, notification.FieldPair{Key: p + " " + feed, Value: val})
		}
	}
	totalState := "正常"
	if sumOK != sumShould {
		totalState = "异常"
		allOK = false
	}
	if sumShould != sumOK {
		allOK = false
	}

	fbLine, fbOK := fbHTTPHeartbeat(wantByKey, fbListening, time.Now())
	if e.distributed != nil && !e.distributed.MayInitiate("") {
		fbLine, fbOK = "由策略发起节点监听", true
	}
	fields = append(fields, notification.FieldPair{Key: "FB HTTP", Value: fbLine})
	allOK = allOK && fbOK

	fields = append(fields, notification.FieldPair{
		Key:   feed + " 合计",
		Value: fmt.Sprintf("%d/%d %s", sumOK, sumShould, totalState),
	})

	status := "心跳正常"
	if shouldN == 0 && runningN == 0 {
		status = "无监控场次"
		allOK = false
	} else if !allOK {
		status = "有差异或异常"
	}
	fields = append(fields, notification.FieldPair{Key: "状态", Value: status})

	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "strategy_entry "+feed+" 心跳", fields)
	e.flushMarketRunningCountStrategy(ctx, wantByKey)
	e.flushDetectLatencyStat(ctx)
}

func (e *Entry) flushMarketRunningCountStrategy(ctx context.Context, wantByKey map[string]group) {
	if e == nil {
		return
	}
	entrystat.FlushMarketRunningCountStrategy(ctx, entrystat.MarketRunningOpts{
		StatRepo:            e.statRepo,
		PreEventScanMinutes: LoadPreEventScanMinutes(ctx, e.thresholdRepo),
		EndEventScanMinutes: LoadEndEventScanMinutes(ctx, e.thresholdRepo),
		Groups:              e.runningMarketGroupsForStat(wantByKey),
	})
}

func (e *Entry) runningMarketGroupsForStat(wantByKey map[string]group) []entrystat.Group {
	e.mu.Lock()
	keys := make([]string, 0, len(e.watches))
	for k := range e.watches {
		keys = append(keys, k)
	}
	e.mu.Unlock()
	sort.Strings(keys)
	out := make([]entrystat.Group, 0, len(keys))
	for _, k := range keys {
		g, ok := wantByKey[k]
		if !ok {
			out = append(out, entrystat.Group{MapKey: k})
			continue
		}
		out = append(out, entrystat.Group{MapKey: k, Markets: entrystat.MarketsByPlatform(g.MarketsByRowID)})
	}
	return out
}

func notifyWatchSummary(ctx context.Context, removed, added, running int) {
	if removed == 0 && added == 0 {
		return
	}
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "strategy_entry 场次监控", []notification.FieldPair{
		{Key: "关闭WS", Value: strconv.Itoa(removed)},
		{Key: "新增场次", Value: strconv.Itoa(added)},
		{Key: "当前在跑", Value: strconv.Itoa(running)},
	})
}

// stopWatches 取消全部组协程，并等到它们退出。
func (e *Entry) stopWatches() {
	e.mu.Lock()
	watches := e.watches
	e.watches = map[string]*running{}
	e.mu.Unlock()
	for _, rw := range watches {
		rw.cancel()
	}
	for _, rw := range watches {
		<-rw.done
	}
}

// fbStatusEnded FB 赛事状态 0 表示已结束。未开赛和进行中继续做策略。
func fbStatusEnded(status *int) bool {
	return status != nil && *status == 0
}

func (e *Entry) omitEndedGroups(groups []group) []group {
	if e == nil || len(groups) == 0 {
		return groups
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.endedMapKeys) == 0 {
		return groups
	}
	out := make([]group, 0, len(groups))
	for _, g := range groups {
		if _, ended := e.endedMapKeys[g.MapKey]; ended {
			continue
		}
		out = append(out, g)
	}
	return out
}

// omitFBSaleClosedGroups removes groups whose FB market is currently known to
// be closed. Reconcile intentionally stops their watches, so they must not be
// counted as expected live sessions in the heartbeat.
func (e *Entry) omitFBSaleClosedGroups(groups []group) []group {
	if e == nil || len(groups) == 0 || e.fbSaleGate == nil {
		return groups
	}
	e.fbSaleGate.mu.Lock()
	closed := make(map[string]struct{}, len(e.fbSaleGate.closed))
	for mapKey, isClosed := range e.fbSaleGate.closed {
		if isClosed {
			closed[mapKey] = struct{}{}
		}
	}
	e.fbSaleGate.mu.Unlock()
	if len(closed) == 0 {
		return groups
	}
	out := make([]group, 0, len(groups))
	for _, g := range groups {
		if _, isClosed := closed[g.MapKey]; isClosed && len(fbSelectionsForGroup(g)) > 0 {
			continue
		}
		out = append(out, g)
	}
	return out
}

func (e *Entry) fbSaleClosedMapKey(mapKey string, wantByKey map[string]group) bool {
	if e == nil || e.fbSaleGate == nil {
		return false
	}
	g, ok := wantByKey[mapKey]
	if !ok || len(fbSelectionsForGroup(g)) == 0 {
		return false
	}
	e.fbSaleGate.mu.Lock()
	closed := e.fbSaleGate.closed[mapKey]
	e.fbSaleGate.mu.Unlock()
	if !closed {
		return false
	}
	return true
}

func (e *Entry) dropEndedFBMatch(w *watch, matchID int64) {
	if e == nil || w == nil || strings.TrimSpace(w.MapKey) == "" {
		return
	}
	mapKey := w.MapKey
	e.mu.Lock()
	rw := e.watches[mapKey]
	if rw == nil || rw.ws != w {
		e.mu.Unlock()
		return
	}
	if e.endedMapKeys == nil {
		e.endedMapKeys = map[string]struct{}{}
	}
	e.endedMapKeys[mapKey] = struct{}{}
	delete(e.watches, mapKey)
	e.mu.Unlock()
	if rw.cancel != nil {
		rw.cancel()
	}
	logger.InfoZ(context.Background(), "strategy_entry-fb-match-ended",
		zap.String("map_key", mapKey),
		zap.Int64("match_id", matchID))
}

func (e *Entry) fbDetailEnded(ctx context.Context, session httpentity.FBSession, w *watch) bool {
	if e == nil || e.fb == nil || w == nil || len(w.fbSelections) == 0 {
		return false
	}
	matchID := w.fbSelections[0].selection.MatchID
	if matchID <= 0 {
		return false
	}
	detail, err := e.fb.GetMatchDetail(ctx, session, matchID)
	if err != nil {
		return false
	}
	if detail.ID != 0 && detail.ID != matchID {
		return false
	}
	if !fbStatusEnded(detail.MatchStatus) {
		return false
	}
	e.dropEndedFBMatch(w, matchID)
	return true
}

func (e *Entry) fbWatchEnded(ctx context.Context, w *watch) bool {
	if e == nil || e.fb == nil || w == nil || len(w.fbSelections) == 0 {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	session, err := e.fb.GetSession(cctx)
	if err != nil {
		return false
	}
	return e.fbDetailEnded(cctx, session, w)
}

// runWatch 盯一组 map_key，直到这组被换掉或进程停。
func (e *Entry) runWatch(ctx context.Context, rw *running, g group) {
	defer close(rw.done)
	defer func() {
		if r := recover(); r != nil {
			notification.SendErrorLog(ctx, "strategy_entry-group-panic",
				zap.Any("panic", r),
				zap.String("map_key", g.MapKey))
		}
	}()

	w := newWatch(ctx, e, g)
	w.httpFeed = rw.httpFeed
	e.mu.Lock()
	if e.watches[g.MapKey] == rw {
		rw.ws = w
	}
	e.mu.Unlock()
	if e.fbWatchEnded(ctx, w) {
		return
	}
	if e.fbGroupMarketClosed(ctx, g) {
		return
	}

	w.run()

	e.mu.Lock()
	if cur, ok := e.watches[g.MapKey]; ok && cur.ws == w {
		cur.ws = nil
	}
	e.mu.Unlock()
}
