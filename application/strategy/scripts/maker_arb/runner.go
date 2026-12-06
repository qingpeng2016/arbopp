package makerarb

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	polyws "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ws/polymarket"
	sxws "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ws/sxbet"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
)

// Runner Maker 挂单套利独立运行控制器（完全解耦于 strategy_entry）。
type Runner struct {
	markerRepo   persistentrepo.ConfigStrategyMarkerRepo
	marketRepo   persistentrepo.MarketRepo
	outcomeRepo  persistentrepo.MarketOutcomeRepo
	platformRepo persistentrepo.PlatformRepo
	accountRepo  persistentrepo.AccountRepo
	orderRepo    persistentrepo.ArbBinaryOrderRepo
	profitRepo   persistentrepo.MakerArbProfitRepo
	sxRepo       httprepo.SxbetRepo
	polyRepo     httprepo.PolymarketRepo

	engine        *Engine
	store         *book.Store
	asyncRecorder *AsyncOrderRecorder
	wsBookPusher  *AsyncWSBookPusher
	metrics       *MetricsRecorder
	polyUpdateCh  chan PolyBookSnapshot
	sxFillCh      chan SXFillEvent
	coalescedPoly map[string]PolyBookSnapshot

	mu              sync.Mutex
	polySubSig      string
	polySubCancel   context.CancelFunc
	privSubEOA      string
	privSubCancel   context.CancelFunc
	simSXSubSig     string
	simSXSubCancel  context.CancelFunc
	pairByPolyToken map[string]QuotePair
	pairBySXHash    map[string]QuotePair
	lastPairHashes  map[string]struct{} // 上一轮监控配对（用于场次增减 Lark）
	lastPairsN      int
	lastMapKeysN    int
	lastPairDist    string
	lastMultiLegN   int
	lastSimMode     bool
	calibratedFee   float64
	feeCalibrated   bool
	startupReady    atomic.Bool
	feeRefreshing   atomic.Bool
	feeCache        *PolyFeeCache
	journal         *quoteJournal

	// WS 旁路健康：热路径只 atomic.Store；Lark 在独立协程/定时器发出，不进下单热路径。
	polyWSHealth      wsLinkHealth
	sxPublicWSHealth  wsLinkHealth
	sxPrivateWSHealth wsLinkHealth
}

type RunnerDeps struct {
	MarkerRepo   persistentrepo.ConfigStrategyMarkerRepo
	MarketRepo   persistentrepo.MarketRepo
	OutcomeRepo  persistentrepo.MarketOutcomeRepo
	PlatformRepo persistentrepo.PlatformRepo
	AccountRepo  persistentrepo.AccountRepo
	OrderRepo    persistentrepo.ArbBinaryOrderRepo
	ProfitRepo   persistentrepo.MakerArbProfitRepo
	WSBookQueue  WSBookQueuePusher
	SXRepo       httprepo.SxbetRepo
	PolyRepo     httprepo.PolymarketRepo
}

func NewRunner(d RunnerDeps) *Runner {
	asyncRec := StartAsyncOrderRecorder(d.OrderRepo, 256)
	asyncRec.SetProfitRepo(d.ProfitRepo)
	metrics := StartMetricsRecorder(2048)
	wsPusher := StartAsyncWSBookPusher(d.WSBookQueue, 1024, defaultWSBookMinInterval)
	hedger := NewHedger(NewRealPolyHedgeClient(d.PolyRepo), asyncRec)
	feeCache := NewPolyFeeCache()
	journal := newQuoteJournal(defaultQuoteJournalPath())
	engine := NewEngine(d.SXRepo, hedger, DefaultConfig())
	engine.SetFeeCache(feeCache)
	engine.SetQuoteJournal(journal)
	if hPath := strings.TrimSpace(os.Getenv("MAKER_ARB_HEDGE_STATE")); hPath != "" {
		if tr, err := dynamicsizing.NewHedgeTracker(hPath); err == nil {
			engine.SetDynamicTracker(tr)
		}
	} else if tr, err := dynamicsizing.NewHedgeTracker("maker_arb_hedge_state.json"); err == nil {
		engine.SetDynamicTracker(tr)
	}
	engine.SetMetrics(metrics)
	engine.SetSimHedgeAsync(true) // 仅模拟盘生效：滚球延迟模拟对冲异步执行，不阻塞 SX 公共 WS 读协程
	return &Runner{
		markerRepo:      d.MarkerRepo,
		marketRepo:      d.MarketRepo,
		outcomeRepo:     d.OutcomeRepo,
		platformRepo:    d.PlatformRepo,
		accountRepo:     d.AccountRepo,
		orderRepo:       d.OrderRepo,
		profitRepo:      d.ProfitRepo,
		sxRepo:          d.SXRepo,
		polyRepo:        d.PolyRepo,
		engine:          engine,
		store:           book.NewStore(),
		asyncRecorder:   asyncRec,
		wsBookPusher:    wsPusher,
		metrics:         metrics,
		polyUpdateCh:    make(chan PolyBookSnapshot, 1024),
		sxFillCh:        make(chan SXFillEvent, 256),
		pairByPolyToken: make(map[string]QuotePair),
		pairBySXHash:    make(map[string]QuotePair),
		lastPairHashes:  make(map[string]struct{}),
		feeCache:        feeCache,
		journal:         journal,
	}
}

// Engine 暴露底层引擎（便于外部读取指标或测试）。
func (r *Runner) Engine() *Engine {
	return r.engine
}

// Metrics 暴露当前非阻塞耗时统计快照。
func (r *Runner) Metrics() MetricsSnapshot {
	return r.metrics.Snapshot()
}

// Run 阻塞运行 Maker 套利主循环，直到 ctx 取消并完成优雅全撤停机。
func (r *Runner) Run(ctx context.Context) error {
	logger.InfoZ(ctx, "maker_arb-starting")
	if r.profitRepo != nil {
		go func() {
			n, err := r.profitRepo.BackfillFromOrders(context.Background())
			if err != nil {
				logger.WarnZ(context.Background(), "maker_arb-profit-backfill-err", zap.Error(err))
				return
			}
			if n > 0 {
				logger.InfoZ(context.Background(), "maker_arb-profit-backfill", zap.Int64("rows", n))
			}
			updated, uerr := RecomputeAllProfits(context.Background(), r.orderRepo, r.profitRepo)
			if uerr != nil {
				logger.WarnZ(context.Background(), "maker_arb-profit-recompute-err", zap.Error(uerr))
				return
			}
			if updated > 0 {
				logger.InfoZ(context.Background(), "maker_arb-profit-recompute", zap.Int("rows", updated))
			}
		}()
	}

	// 0. 启动非阻塞热路径 worker 池（使 WS 读协程微秒级返回，不因网络下单阻塞行情流）
	for i := 0; i < 8; i++ {
		go r.polyWorkerLoop(ctx)
	}
	for i := 0; i < 4; i++ {
		go r.sxFillWorkerLoop(ctx)
	}

	// 首次同步加载配置、账号、场次
	cfg := r.reconcileOnce(ctx)

	// 1. 启动 500ms Stale Watchdog
	go r.watchdogLoop(ctx)

	// 2. 启动 SX Bet Heartbeat 续命协程
	go r.heartbeatLoop(ctx)

	// 3. 旁路 WS 监听数量 Lark（与 strategy_entry 同：独立 2min ticker，异步发消息，不进热路径）
	go r.wsNotifyHeartbeatLoop(ctx)

	// 4. 旁路全内存运行态快照定时原子落盘（独立 select/case，默认 10s 覆盖写单文件，零热路径耗时与日志）
	go r.runtimeSnapshotLoop(ctx)

	// 5. 定时热刷新配置/账号/监控场次
	interval := cfg.ReconcileInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			preStat := r.engine.Stat()
			logger.InfoZ(ctx, "maker_arb-shutting-down",
				zap.Any("pre_shutdown_stat", preStat),
				zap.Any("metrics", r.metrics.Snapshot()))
			r.stopSubStreams()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			r.engine.Shutdown(shutCtx)
			cancel()
			logger.InfoZ(context.Background(), "maker_arb-stopped",
				zap.Any("stat", r.engine.Stat()),
				zap.Int64("orders_written", r.asyncRecorder.Written()),
				zap.Int64("orders_dropped", r.asyncRecorder.Dropped()))
			return ctx.Err()
		case <-ticker.C:
			newCfg := r.reconcileOnce(ctx)
			if newIv := newCfg.ReconcileInterval(); newIv != interval {
				interval = newIv
				ticker.Reset(interval)
			}
		}
	}
}

func (r *Runner) polyWorkerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case snap := <-r.polyUpdateCh:
			r.engine.OnPolyBookUpdate(ctx, snap, snap.UpdatedAt)
			r.drainCoalescedPoly(ctx)
		}
	}
}

func (r *Runner) sxFillWorkerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-r.sxFillCh:
			r.engine.OnSXFill(ctx, ev)
		}
	}
}

func (r *Runner) reconcileOnce(ctx context.Context) Config {
	cfg, err := LoadConfig(ctx, r.markerRepo)
	if err != nil {
		logger.WarnZ(ctx, "maker_arb-load-config-err", zap.Error(err))
		cfg = DefaultConfig()
	}

	creds, err := LoadAccountCreds(ctx, r.accountRepo)
	if err != nil {
		logger.WarnZ(ctx, "maker_arb-load-creds-err", zap.Error(err))
	}
	r.engine.UpdateCreds(creds)

	// 启动首次实盘凭据就绪时，自动查询 /user/fees-v3 校准 makerPayoutFee（取配置与真实费率的较大值保底）
	if creds.SXOK && r.sxRepo != nil && !r.feeCalibrated {
		if fees, ferr := r.sxRepo.GetUserFees(ctx, creds.SX); ferr == nil && fees != nil {
			realMakerFee := 0.0
			if fees.MakerPayoutFee != nil && strings.TrimSpace(*fees.MakerPayoutFee) != "" {
				if v, perr := strconv.ParseFloat(strings.TrimSpace(*fees.MakerPayoutFee), 64); perr == nil && v > 0 {
					realMakerFee = v
				}
			}
			r.calibratedFee = realMakerFee
			r.feeCalibrated = true
			logger.InfoZ(ctx, "maker_arb-sx-fee-calibrated", zap.Float64("maker_payout_fee", realMakerFee))
		}
	}
	if r.feeCalibrated && r.calibratedFee > cfg.SxMakerFeeRate {
		cfg.SxMakerFeeRate = r.calibratedFee
	}
	r.engine.UpdateConfig(ctx, cfg)

	pairs, err := LoadQuotePairsFromDB(ctx, r.marketRepo, r.outcomeRepo, r.platformRepo, cfg, time.Now().UTC())
	if err != nil {
		logger.WarnZ(ctx, "maker_arb-load-pairs-err", zap.Error(err))
		if !r.startupReady.Load() && creds.SXOK && r.sxRepo != nil {
			if cerr := r.sxRepo.CancelAllOrders(ctx, creds.SX); cerr != nil {
				logger.WarnZ(ctx, "maker_arb-startup-cancel-all-err", zap.Error(cerr))
			}
		}
		return cfg
	}
	r.engine.SetPairs(ctx, pairs)
	r.updatePairIndexes(pairs)
	// 先撤残留挂单并回补宕机期间的成交，再订阅成交流。撤单失败就不续心跳、也不听成交。
	if !r.startupReady.Load() {
		if serr := r.sweepStartupSX(ctx, creds); serr != nil {
			logger.WarnZ(ctx, "maker_arb-startup-sweep-err", zap.Error(serr))
			return cfg
		}
		r.startupReady.Store(true)
	}
	r.ensurePolyStreams(ctx, pairs)
	r.refreshPolyFeeRatesAsync(ctx, pairs, creds)
	r.ensureSXPrivateStream(ctx, cfg, creds)
	r.ensureSXSimPublicStream(ctx, cfg, pairs)
	r.notifyPairWatchSummary(ctx, pairs, cfg.SimOrdersEnabled)

	// 实盘定时对账：清理孤儿挂单 + 补偿可能漏收 WS 推送的成交对冲
	if !cfg.SimOrdersEnabled && creds.SXOK && r.sxRepo != nil {
		if activeOrders, aerr := r.sxRepo.GetActiveOrders(ctx, creds.SX, ""); aerr != nil {
			logger.WarnZ(ctx, "maker_arb-reconcile-get-active-err", zap.Error(aerr))
		} else {
			orphans, missing := r.engine.ReconcileExchangeOrders(ctx, activeOrders, func(c context.Context, q *ActiveQuote) []SXFillEvent {
				fill, ferr := r.sxRepo.GetFillsByOrderID(c, creds.SX, q.OrderID)
				if ferr != nil || fill == nil || fill.NetPayoutQty <= 0 {
					return nil
				}
				already := r.engine.hedger.HedgedSharesForOrder(q.OrderID)
				deltaShares := fill.NetPayoutQty - already
				if deltaShares <= 0.01 {
					return nil
				}
				avgPx := fill.AvgPrice
				if !(avgPx > 0 && avgPx < 1) {
					avgPx = q.Price
				}
				return []SXFillEvent{{
					FillID:              "reconcile:" + q.OrderID + ":" + strconv.FormatInt(time.Now().UnixNano(), 36),
					OrderID:             q.OrderID,
					MarketHash:          q.MarketHash,
					IsBettingOutcomeOne: q.BuyYes,
					IsMaker:             true,
					Status:              "MATCHED",
					StakeUSDC:           deltaShares * avgPx,
					FillOdds:            avgPx,
					ReturnUSDC:          deltaShares,
					NetReturnUSDC:       deltaShares,
					NetShares:           deltaShares,
					AvgPrice:            avgPx,
					CeRefundFeeUSDC:     fill.FeeUSDT,
					ClientOrderID:       q.ClientOrderID,
					ReceivedAt:          time.Now().UTC(),
				}}
			})
			if orphans > 0 || missing > 0 {
				logger.InfoZ(ctx, "maker_arb-reconcile-exchange-done",
					zap.Int("orphans_cancelled", orphans),
					zap.Int("missing_reconciled", missing))
			}
		}
	}

	stat := r.engine.Stat()
	diag := r.engine.DiagnosticSnapshot(time.Now().UTC())
	feeCached, feeZero := r.feeCache.Stats(time.Now().UTC())
	ms := r.metrics.Snapshot()
	fields := []zap.Field{
		zap.Bool("enabled", cfg.Enabled),
		zap.Bool("sim", cfg.SimOrdersEnabled),
		zap.Bool("dyn_enabled", cfg.DynamicSizing.Enabled),
		zap.Int("pairs", len(pairs)),
		zap.Int("live_pairs", diag.LivePairs),
		zap.Int("active_quotes", stat.ActiveQuotes),
		zap.Int("active_pre", diag.ActivePre),
		zap.Int("active_live", diag.ActiveLive),
		zap.Int("clamped_quotes", diag.ClampedQuotes),
		zap.Int("multi_lvl_quotes", diag.MultiLevelQuotes),
		zap.Float64("min_sx_ask_gap", diag.MinSXAskGap),
		zap.String("bucket_dist", diag.BucketDist),
		zap.String("strat_dist", diag.StrategyDist),
		zap.Int("fee_cached", feeCached),
		zap.Int("fee_zero", feeZero),
		zap.String("unquoted_reasons", diag.UnquotedReasons),
		zap.Int64("real_orders", stat.RealOrderCount),
		zap.Int64("sim_orders", stat.SimOrderCount),
		zap.Float64("total_exposure", stat.TotalExposureUSDC),
		zap.Bool("tripped", stat.GlobalTripped),
		zap.Float64("eval_avg_us", ms.EvalAvgUs),
		zap.Float64("eval_max_us", ms.EvalMaxUs),
		zap.Float64("sx_place_avg_ms", ms.SXPlaceAvgMs),
		zap.Float64("sx_cancel_avg_ms", ms.SXCancelAvgMs),
		zap.Float64("hedge_avg_ms", ms.HedgeAvgMs),
		zap.Int64("urgent_cancels", ms.UrgentCancelCount),
		zap.Int64("safe_reprices", ms.SafeRepriceCount),
		zap.Int64("poly_recv", ms.PolyUpdatesReceived),
		zap.Int64("poly_drop", ms.PolyUpdatesDropped),
		zap.Int64("ws_book_pushed", r.wsBookPusher.Pushed()),
		zap.Int64("ws_book_drop", r.wsBookPusher.Dropped()),
		zap.Int64("orders_written", r.asyncRecorder.Written()),
		zap.Int64("orders_drop", r.asyncRecorder.Dropped()),
	}
	if cfg.DynamicSizing.Enabled {
		ls := r.engine.DynamicLedgerSnapshot()
		fields = append(fields,
			zap.Float64("dyn_free_sx", ls.NormalFreeSXUSDC),
			zap.Float64("dyn_free_poly", ls.NormalFreePolyUSDC),
			zap.Float64("dyn_res_sx", ls.TotalSXReservedUSDC),
			zap.Float64("dyn_res_poly", ls.RawPolyReservedUSDC),
			zap.Float64("dyn_pending_hedge_poly", ls.PendingHedgePoly),
			zap.Float64("dyn_vanished_sx", ls.VanishedOrCancelSX),
			zap.Float64("dyn_emergency_buf_poly", ls.EmergencyBufferPoly),
		)
	}
	logger.InfoZ(ctx, "maker_arb-reconciled", fields...)
	return cfg
}

func (r *Runner) refreshPolyFeeRatesAsync(ctx context.Context, pairs []QuotePair, creds AccountCreds) {
	if r == nil || r.feeCache == nil || len(pairs) == 0 {
		return
	}
	if !r.feeRefreshing.CompareAndSwap(false, true) {
		return
	}
	tokens := make([]string, 0, len(pairs)*2)
	for _, p := range pairs {
		tokens = append(tokens, p.AllPolyTokens()...)
	}
	go func() {
		defer r.feeRefreshing.Store(false)
		fetched, errs := r.feeCache.RefreshTokens(ctx, tokens, r.polyRepo, creds.Poly, creds.PolyOK)
		if fetched > 0 || errs > 0 {
			cached, zero := r.feeCache.Stats(time.Now().UTC())
			logger.InfoZ(ctx, "maker_arb-poly-fee-cache-refreshed",
				zap.Int("fetched", fetched),
				zap.Int("errs", errs),
				zap.Int("cached", cached),
				zap.Int("zero_fee_tokens", zero))
		}
	}()
}

func (r *Runner) ensurePolyStreams(ctx context.Context, pairs []QuotePair) {
	tokenSet := make(map[string]struct{}, len(pairs)*2)
	for _, p := range pairs {
		for _, tok := range p.AllPolyTokens() {
			tokenSet[tok] = struct{}{}
		}
	}
	tokens := make([]string, 0, len(tokenSet))
	for t := range tokenSet {
		tokens = append(tokens, t)
	}
	sort.Strings(tokens)
	sig := strings.Join(tokens, ",")

	r.mu.Lock()
	if sig == r.polySubSig {
		r.mu.Unlock()
		return
	}
	if r.polySubCancel != nil {
		r.polySubCancel()
		r.polySubCancel = nil
	}
	r.polySubSig = sig
	if len(tokens) == 0 {
		r.mu.Unlock()
		return
	}
	subCtx, cancel := context.WithCancel(ctx)
	r.polySubCancel = cancel
	r.mu.Unlock()

	const chunkSize = 50
	for i := 0; i < len(tokens); i += chunkSize {
		end := i + chunkSize
		if end > len(tokens) {
			end = len(tokens)
		}
		chunk := append([]string(nil), tokens[i:end]...)
		go r.runPolyStreamChunk(subCtx, chunk)
	}
}

func (r *Runner) runPolyStreamChunk(ctx context.Context, assets []string) {
	backoff := time.Second
	var lastFeedTouch time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		r.polyWSHealth.markConn(time.Now().UTC())
		err := polyws.Stream(ctx, "maker_arb", assets, func(msg polyws.Message) error {
			now := time.Now().UTC()
			r.polyWSHealth.touch(now) // atomic only
			// PONG 也算这条连接活着。安静盘口没有 book，不能因此撤掉 SX 挂单。
			// 5s 节流：超时下限是 30s，不必每条消息都抢引擎锁。
			if lastFeedTouch.IsZero() || now.Sub(lastFeedTouch) >= 5*time.Second {
				lastFeedTouch = now
				r.engine.TouchPolyFeed(assets, now)
			}
			ts := msg.TS
			if ts.IsZero() {
				ts = now
			}
			switch msg.Kind {
			case "book":
				r.store.ApplyPolyBook(msg.ID, msg.Bids, msg.Asks, msg.Tick, msg.MinSize, ts)
				r.dispatchPolyToken(ctx, msg.ID, now)
			case "price_change":
				r.store.ApplyPolyLevels(msg.Changes, ts)
				seen := make(map[string]struct{}, len(msg.Changes))
				for _, ch := range msg.Changes {
					id := strings.TrimSpace(ch.ID)
					if id == "" {
						continue
					}
					if _, ok := seen[id]; ok {
						continue
					}
					seen[id] = struct{}{}
					r.dispatchPolyToken(ctx, id, now)
				}
			}
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		logger.WarnZ(ctx, "maker_arb-poly-ws-reconnecting", zap.Int("assets", len(assets)), zap.Error(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			if backoff < 10*time.Second {
				backoff *= 2
			}
		}
	}
}

func (r *Runner) drainCoalescedPoly(ctx context.Context) {
	for {
		r.mu.Lock()
		var snap PolyBookSnapshot
		found := false
		for id, s := range r.coalescedPoly {
			snap = s
			delete(r.coalescedPoly, id)
			found = true
			break
		}
		r.mu.Unlock()
		if !found {
			return
		}
		r.engine.OnPolyBookUpdate(ctx, snap, snap.UpdatedAt)
	}
}

func (r *Runner) dispatchPolyToken(ctx context.Context, tokenID string, now time.Time) {
	askPx, askSz, askOK := r.store.Ask(appcommon.PlatformPolymarket, tokenID)
	bidPx, bidSz, bidOK := r.store.Bid(appcommon.PlatformPolymarket, tokenID)
	if !askOK && !bidOK {
		return
	}
	r.metrics.IncPolyRecv()
	var askLevels []dynamicsizing.PriceLevel
	if b, ok := r.store.Get(appcommon.PlatformPolymarket, tokenID); ok && b.Live && len(b.Asks) > 0 {
		limit := len(b.Asks)
		if limit > 5 {
			limit = 5
		}
		askLevels = make([]dynamicsizing.PriceLevel, 0, limit)
		for i := 0; i < limit; i++ {
			lv := b.Asks[i]
			if lv.Price > 0 && lv.Size > 0 {
				askLevels = append(askLevels, dynamicsizing.PriceLevel{Price: lv.Price, Size: lv.Size})
			}
		}
	}
	snap := PolyBookSnapshot{
		TokenID:   tokenID,
		BestBid:   bidPx,
		BestBidSz: bidSz,
		BestAsk:   askPx,
		BestAskSz: askSz,
		Asks:      askLevels,
		UpdatedAt: now,
	}
	// 非阻塞 select/case 投递给 worker 池，确保 Polymarket WS 读协程微秒级返回不阻塞
	select {
	case r.polyUpdateCh <- snap:
	default:
		// 通道满了就只留这个 token 的最新一笔，工人处理完队列后补上。丢掉的是重复推送，不是最后的价格。
		r.metrics.IncPolyDrop()
		r.mu.Lock()
		if r.coalescedPoly == nil {
			r.coalescedPoly = make(map[string]PolyBookSnapshot)
		}
		r.coalescedPoly[tokenID] = snap
		r.mu.Unlock()
	}
	// 非阻塞异步推送 Redis ob:ws:mysql_queue（限速 1s/token，由 ws_book_flush 批量落库）
	if r.wsBookPusher != nil {
		r.mu.Lock()
		p, ok := r.pairByPolyToken[tokenID]
		r.mu.Unlock()
		var pairPtr *QuotePair
		if ok {
			pairPtr = &p
		}
		r.wsBookPusher.Enqueue(buildPolyOrderBookWS(pairPtr, snap), now)
	}
}

func (r *Runner) updatePairIndexes(pairs []QuotePair) {
	byPoly := make(map[string]QuotePair, len(pairs)*2)
	bySX := make(map[string]QuotePair, len(pairs))
	for _, p := range pairs {
		for _, tok := range p.AllPolyTokens() {
			byPoly[tok] = p
		}
		if p.SXMarketHash != "" {
			bySX[p.SXMarketHash] = p
		}
	}
	r.mu.Lock()
	r.pairByPolyToken = byPoly
	r.pairBySXHash = bySX
	r.mu.Unlock()
}

func (r *Runner) ensureSXPrivateStream(ctx context.Context, cfg Config, creds AccountCreds) {
	wantEOA := ""
	if !cfg.SimOrdersEnabled && creds.SXOK && creds.SX.EOAAddress != "" && r.sxRepo != nil {
		wantEOA = strings.TrimSpace(creds.SX.EOAAddress)
	}
	r.mu.Lock()
	if wantEOA == r.privSubEOA {
		r.mu.Unlock()
		return
	}
	if r.privSubCancel != nil {
		r.privSubCancel()
		r.privSubCancel = nil
	}
	r.privSubEOA = wantEOA
	if wantEOA == "" {
		r.mu.Unlock()
		return
	}
	subCtx, cancel := context.WithCancel(ctx)
	r.privSubCancel = cancel
	r.mu.Unlock()

	go func(eoa string) {
		backoff := time.Second
		for {
			if subCtx.Err() != nil {
				return
			}
			r.sxPrivateWSHealth.markConn(time.Now().UTC())
			err := StreamSXPrivateAccount(subCtx, r.sxRepo, eoa,
				func(ev SXOrderEvent) {
					now := time.Now().UTC()
					r.sxPrivateWSHealth.touch(now) // atomic only
					r.engine.OnSXOrderUpdate(subCtx, ev, now)
				},
				func(ev SXFillEvent) {
					r.sxPrivateWSHealth.touch(time.Now().UTC()) // atomic only
					// 成交对冲永不丢弃：优先走非阻塞 worker 通道，极端拥堵时起独立协程兜底不卡 WS 读流
					select {
					case r.sxFillCh <- ev:
					default:
						go r.engine.OnSXFill(subCtx, ev)
					}
				},
			)
			if subCtx.Err() != nil {
				return
			}
			logger.WarnZ(subCtx, "maker_arb-sx-private-ws-reconnecting", zap.Error(err))
			select {
			case <-subCtx.Done():
				return
			case <-time.After(backoff):
				if backoff < 10*time.Second {
					backoff *= 2
				}
			}
		}
	}(wantEOA)
}

func (r *Runner) watchdogLoop(ctx context.Context) {
	tk := time.NewTicker(500 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tk.C:
			r.engine.TickWatchdog(ctx, now.UTC())
		}
	}
}

func (r *Runner) heartbeatLoop(ctx context.Context) {
	tk := time.NewTicker(5 * time.Second)
	defer tk.Stop()
	var lastBeat time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tk.C:
			r.engine.mu.Lock()
			cfg := r.engine.cfg
			creds := r.engine.creds
			r.engine.mu.Unlock()
			if !r.startupReady.Load() || cfg.SimOrdersEnabled || !cfg.Enabled || cfg.HeartbeatTimeoutSec <= 0 || !creds.SXOK || r.sxRepo == nil {
				continue
			}
			refreshEvery := time.Duration(cfg.HeartbeatTimeoutSec/3) * time.Second
			if refreshEvery < 5*time.Second {
				refreshEvery = 5 * time.Second
			}
			if !lastBeat.IsZero() && now.Sub(lastBeat) < refreshEvery {
				continue
			}
			if _, err := r.sxRepo.SendHeartbeat(ctx, creds.SX, cfg.HeartbeatTimeoutSec); err != nil {
				logger.WarnZ(ctx, "maker_arb-sx-heartbeat-err", zap.Error(err))
			} else {
				lastBeat = now
			}
		}
	}
}

func (r *Runner) ensureSXSimPublicStream(ctx context.Context, cfg Config, pairs []QuotePair) {
	hashes := make([]string, 0, len(pairs))
	// 模拟盘用于自动撮合；开启 wsBookPusher 时实盘也同步把 SX 公共盘口推入 Redis ob:ws:mysql_queue 供复盘
	if cfg.Enabled && (cfg.SimOrdersEnabled || r.wsBookPusher != nil) && r.sxRepo != nil && strings.TrimSpace(r.sxRepo.APIKey()) != "" {
		seen := make(map[string]struct{}, len(pairs))
		for _, p := range pairs {
			h := strings.TrimSpace(p.SXMarketHash)
			if h == "" {
				continue
			}
			if _, ok := seen[h]; ok {
				continue
			}
			seen[h] = struct{}{}
			hashes = append(hashes, h)
		}
		sort.Strings(hashes)
	}
	sig := strings.Join(hashes, ",")

	r.mu.Lock()
	if sig == r.simSXSubSig {
		r.mu.Unlock()
		return
	}
	if r.simSXSubCancel != nil {
		r.simSXSubCancel()
		r.simSXSubCancel = nil
	}
	r.simSXSubSig = sig
	if len(hashes) == 0 {
		r.mu.Unlock()
		return
	}
	subCtx, cancel := context.WithCancel(ctx)
	r.simSXSubCancel = cancel
	r.mu.Unlock()

	go func(hs []string) {
		backoff := time.Second
		for {
			if subCtx.Err() != nil {
				return
			}
			r.sxPublicWSHealth.markConn(time.Now().UTC())
			err := sxws.Stream(subCtx, r.sxRepo, hs, 1, func(msg sxws.Message) {
				if msg.Kind != "book" {
					return
				}
				now := time.Now().UTC()
				r.sxPublicWSHealth.touch(now) // atomic only
				ts := msg.TS
				if ts.IsZero() {
					ts = now
				}
				// 非阻塞推送 SX 公共盘口（YES + NO）到 Redis ob:ws:mysql_queue
				if r.wsBookPusher != nil {
					r.mu.Lock()
					p, ok := r.pairBySXHash[msg.ID]
					r.mu.Unlock()
					var pairPtr *QuotePair
					if ok {
						pairPtr = &p
					}
					for _, row := range buildSXOrderBookWSRows(pairPtr, msg.ID, msg.Bids, msg.Asks, msg.NotAsks, ts) {
						r.wsBookPusher.Enqueue(row, now)
					}
				}
				bestYesAsk, bestYesAskSz := 0.0, 0.0
				if len(msg.Asks) > 0 {
					bestYesAsk = msg.Asks[0].Price
					bestYesAskSz = msg.Asks[0].Size
				}
				bestNoAsk, bestNoAskSz := 0.0, 0.0
				if len(msg.NotAsks) > 0 {
					bestNoAsk = msg.NotAsks[0].Price
					bestNoAskSz = msg.NotAsks[0].Size
				}
				r.engine.OnSXPublicBookUpdate(subCtx, msg.ID, bestYesAsk, bestYesAskSz, bestNoAsk, bestNoAskSz, now)
			})
			if subCtx.Err() != nil {
				return
			}
			logger.WarnZ(subCtx, "maker_arb-sx-sim-public-ws-reconnecting", zap.Int("markets", len(hs)), zap.Error(err))
			select {
			case <-subCtx.Done():
				return
			case <-time.After(backoff):
				if backoff < 10*time.Second {
					backoff *= 2
				}
			}
		}
	}(hashes)
}

// notifyPairWatchSummary 对比上一轮配对增减，异步 Lark（与 strategy_entry.notifyWatchSummary 同口径）。
func (r *Runner) notifyPairWatchSummary(ctx context.Context, pairs []QuotePair, simMode bool) {
	next := pairHashSet(pairs)
	mapKeysN := countUniqueMapKeys(pairs)
	pairDist, multiLegN := summarizePairStrategies(pairs)
	r.mu.Lock()
	prev := r.lastPairHashes
	removed, added := diffPairSets(prev, next)
	r.lastPairHashes = next
	r.lastPairsN = len(pairs)
	r.lastMapKeysN = mapKeysN
	r.lastPairDist = pairDist
	r.lastMultiLegN = multiLegN
	r.lastSimMode = simMode
	running := len(next)
	r.mu.Unlock()
	notifyWatchSummaryAsync(ctx, removed, added, running, mapKeysN, pairDist, multiLegN)
}

func (r *Runner) wsNotifyHeartbeatLoop(ctx context.Context) {
	tk := time.NewTicker(wsHeartbeatEvery)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			r.notifyWSHeartbeat(ctx)
		}
	}
}

func (r *Runner) notifyWSHeartbeat(ctx context.Context) {
	now := time.Now().UTC()
	var diag EngineDiagnostics
	if r.engine != nil {
		diag = r.engine.DiagnosticSnapshot(now)
	}
	r.mu.Lock()
	snap := wsHeartbeatSnapshot{
		Pairs:            r.lastPairsN,
		MapKeys:          r.lastMapKeysN,
		PairStratDist:    r.lastPairDist,
		MultiLegPairs:    r.lastMultiLegN,
		ActiveQuotes:     diag.ActivePre + diag.ActiveLive,
		ActivePre:        diag.ActivePre,
		ActiveLive:       diag.ActiveLive,
		TotalSlots:       diag.TotalSlots,
		ActiveStratDist:  diag.StrategyDist,
		PolyTokens:       countCSVItems(r.polySubSig),
		PolySubActive:    r.polySubSig != "" && r.polySubCancel != nil,
		PolyHealthy:      r.polyWSHealth.healthy(now),
		SXMarkets:        countCSVItems(r.simSXSubSig),
		SXPublicActive:   r.simSXSubSig != "" && r.simSXSubCancel != nil,
		SXPublicHealthy:  r.sxPublicWSHealth.healthy(now),
		SXPrivateWant:    r.privSubEOA != "",
		SXPrivateActive:  r.privSubEOA != "" && r.privSubCancel != nil,
		SXPrivateHealthy: r.sxPrivateWSHealth.healthy(now),
		SimMode:          r.lastSimMode,
	}
	r.mu.Unlock()
	notifyWSHeartbeatAsync(ctx, snap)
}

func countCSVItems(sig string) int {
	sig = strings.TrimSpace(sig)
	if sig == "" {
		return 0
	}
	n := 1
	for i := 0; i < len(sig); i++ {
		if sig[i] == ',' {
			n++
		}
	}
	return n
}

func (r *Runner) stopSubStreams() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.polySubCancel != nil {
		r.polySubCancel()
		r.polySubCancel = nil
	}
	if r.privSubCancel != nil {
		r.privSubCancel()
		r.privSubCancel = nil
	}
	if r.simSXSubCancel != nil {
		r.simSXSubCancel()
		r.simSXSubCancel = nil
	}
}
