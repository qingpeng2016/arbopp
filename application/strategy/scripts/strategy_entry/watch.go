package strategyentry

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	obcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/orderbook/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ordertimelist"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/onextwo"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	entryws "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ws"
	kalshiws "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ws/kalshi"
	polyws "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ws/polymarket"
	predictws "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ws/predict"
	sxbetws "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ws/sxbet"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

var errBusy = errors.New("strategy_entry event queue full")

// WS 落库折中：不写每笔 price_change，同 token 限速，Redis 队列有上限（见 wsbookqueue）。
const wsBookPersistMinInterval = 1 * time.Second

type event struct {
	Gen      int
	Platform string
	Kind     string
	ID       string
	Bids     []book.Level
	Asks     []book.Level
	NotAsks  []book.Level // SX：押 Not 吃单价
	NoBids   []book.Level
	Side     string
	Price    float64
	Size     float64
	Delta    float64
	Seq      int64
	Tick     float64
	MinSize  float64
	TS       time.Time
	Changes  []book.PolyChange
	RecvAt   time.Time // WS 回调收到消息的本地时间
	Mirror   bool      // 对端 TCP 镜像：不落 grab/relay；内存与 market_order_book_ws 与官方 WS 同路径异步落库
}

type connState struct {
	gen    int
	cancel context.CancelFunc
}

type watch struct {
	*watchgroup.Watch
	entry         *Entry
	ev            chan event
	mu            sync.Mutex
	conn          map[string]*connState
	yesno         *yesno.Runner
	onextwo       *onextwo.Runner
	negRisk       []bool
	wsHealth      *wsHealth
	wsPersistMu   sync.Mutex
	wsPersistLast map[string]time.Time
	fireArbID         atomic.Value // string
	fireStrategyType  atomic.Value // string
	fireArbOppID      atomic.Uint64
	fireTimelineMu    sync.Mutex
	fireTimeline      *ordertimelist.TimeList
}

// newWatch 为一组 map_key 建内存盘口，并记下 token、ticker 对应哪条结果。
func newWatch(ctx context.Context, e *Entry, g group) *watch {
	marketsByRow := map[uint]persistententity.Market{}
	for id, m := range g.MarketsByRowID {
		marketsByRow[id] = m
	}
	wg := &watchgroup.Watch{
		Ctx:            ctx,
		MapKey:         g.MapKey,
		Outcomes:       append([]persistententity.MarketOutcome(nil), g.Outcomes...),
		MarketsByRowID: marketsByRow,
		ByToken:        map[string]int{},
		ByTicker:       map[string]int{},
		ByPredict:      map[string]int{},
		BySxbet:        map[string]int{},
		Books:          book.NewStore(),
	}
	w := &watch{
		Watch:   wg,
		entry:   e,
		ev:      make(chan event, 2048),
		conn:    map[string]*connState{},
		negRisk: make([]bool, len(g.Outcomes)),
	}
	for i := range w.Outcomes {
		oc := &w.Outcomes[i]
		if strings.EqualFold(oc.Platform, appcommon.PlatformPolymarket) {
			if id := strings.TrimSpace(oc.YesTokenID); id != "" {
				w.ByToken[id] = i
			}
			if id := strings.TrimSpace(oc.NoTokenID); id != "" {
				w.ByToken[id] = i
			}
		}
		if strings.EqualFold(oc.Platform, appcommon.PlatformKalshi) {
			if id := strings.TrimSpace(oc.PlatformMarketOutcomeID); id != "" {
				w.ByTicker[id] = i
			}
		}
		if strings.EqualFold(oc.Platform, appcommon.PlatformPredict) {
			if id := strings.TrimSpace(oc.PlatformMarketOutcomeID); id != "" {
				w.ByPredict[id] = i
			}
		}
		if strings.EqualFold(oc.Platform, appcommon.PlatformSxbet) {
			if id := strings.TrimSpace(oc.PlatformMarketOutcomeID); id != "" {
				w.BySxbet[id] = i
			}
		}
		w.negRisk[i] = broker.ReadNegRisk(oc.Config)
	}
	w.Ops = watchgroup.Ops{
		StrategyParams: func() (float64, float64, float64) {
			if w.entry == nil {
				return 0, 0, 0
			}
			p := w.entry.Params()
			return p.MaxCost, p.MinAmount, p.MaxAmount
		},
		OneX2Limits: func() (float64, float64) {
			if w.entry == nil {
				return 0, 0
			}
			p := w.entry.Params()
			return p.OneX2YesMax, p.OneX2NoMax
		},
		FillShareMismatchPct: func() float64 {
			if w.entry == nil {
				return 0.01
			}
			return w.entry.Params().FillShareMismatchPct
		},
		TradeFee: func(platform, category, sub string) float64 {
			if w.entry == nil {
				return 0
			}
			return w.entry.Params().Fee(platform, category, sub)
		},
		CanTrade: func(platform string) bool {
			if w.entry == nil {
				return false
			}
			return w.entry.canTrade(platform)
		},
		MapKeyHasOpenOrders: func(mapKey string) bool {
			if w.entry == nil {
				return false
			}
			if w.entry.MapKeyInFireCooldown(mapKey) {
				return true
			}
			return w.entry.MapKeyHasOpenOrders(mapKey)
		},
		TryAcquireMapKeyFire: func(mapKey string) bool {
			if w.entry == nil {
				return false
			}
			return w.entry.TryAcquireMapKeyFire(mapKey)
		},
		ReleaseMapKeyFire: func(mapKey string) {
			if w.entry == nil {
				return
			}
			w.entry.ReleaseMapKeyFire(mapKey)
		},
		NoteOpenOrdersWritten: func(mapKey string) {
			if w.entry == nil {
				return
			}
			w.entry.MarkMapKeyOpenOrders(mapKey)
			w.entry.MarkMapKeyFireCooldown(mapKey)
		},
		TryConsumeOrderSlot: func() bool {
			if w.entry == nil {
				return false
			}
			return w.entry.TryConsumeOrderSlot()
		},
		OrderCountSnapshot: func() (placed, max int64) {
			if w.entry == nil {
				return 0, 0
			}
			return w.entry.OrderCount(), w.entry.Params().MaxOrderCount
		},
		BookAgeMs:     w.bookAgeMs,
		AwaitFireArbOppID: w.awaitFireArbOppID,
		WithFireArbID:        w.withFireArbID,
		FireTimeListJSON:     w.fireTimeListJSON,
		SimOrdersEnabled: func() bool {
			if w.entry == nil {
				return false
			}
			return w.entry.Params().SimOrdersEnabled
		},
		SendOnOutcome: w.sendOnOutcome,
		// FlattenOnOutcome: w.flattenOnOutcome, // 暂时关闭：单边成交后不再自动反向平仓
		// RecordDetectLatency：WS收包→下单前 + 纯试算（Fire 之前）。
		RecordDetectLatency: func(kind, mapKey, platform string, wsElapsed, computeElapsed time.Duration) {
			if w.entry == nil {
				return
			}
			switch kind {
			case "yesno":
				w.entry.recordDetectLatencyYesno(mapKey, platform, wsElapsed, computeElapsed)
			case "onextwo":
				w.entry.recordDetectLatencyOnextwo(mapKey, platform, wsElapsed, computeElapsed)
			}
		},
		RecordFireLatency: func(kind, mapKey string, platforms []string, elapsed time.Duration) {
			if w.entry == nil {
				return
			}
			switch kind {
			case "yesno":
				w.entry.recordFireLatencyYesno(mapKey, platforms, elapsed)
			case "onextwo":
				w.entry.recordFireLatencyOnextwo(mapKey, platforms, elapsed)
			}
		},
		OppRepo: func() persistentrepo.ArbBinaryOpportunityRepo {
			if w.entry == nil {
				return nil
			}
			return w.entry.oppRepo
		},
		OrderRepo: func() persistentrepo.ArbBinaryOrderRepo {
			if w.entry == nil {
				return nil
			}
			return w.entry.orderRepo
		},
		BookRepo: func() persistentrepo.OrderBookRepo {
			if w.entry == nil {
				return nil
			}
			return w.entry.bookRepo
		},
		BooksJSONForPair: w.booksJSONForOutcomePair,
		BookRowsForPair:  w.bookRowsForHit,
	}
	w.yesno = yesno.Entry(wg)
	w.onextwo = onextwo.Entry(wg)
	return w
}

// groupRescanInterval 兜底：无 WS 触发时仍按 OutcomeGroup 周期试算（补漏 SX/Poly NO 等边）。
const groupRescanInterval = 5 * time.Second

// run 同时盯多平台行情，这组被换掉或进程停时一起退出。
func (w *watch) run() {
	prof := w.entry.NodeProfile()
	allMode := conf.IsNodeAllMode()
	if prof == nil && !allMode {
		notification.SendErrorLog(w.Ctx, "strategy_entry-watch-skip",
			zap.String("reason", "node profile missing"))
		return
	}
	var wg sync.WaitGroup
	start := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}
	serves := func(platform string) bool {
		if allMode || prof == nil {
			return true
		}
		return prof.ServesOfficialWS(platform)
	}
	if serves(appcommon.PlatformPolymarket) {
		start(w.servePoly)
	}
	if serves(appcommon.PlatformKalshi) {
		start(w.serveKalshi)
	}
	if serves(appcommon.PlatformPredict) {
		start(w.servePredict)
	}
	if serves(appcommon.PlatformSxbet) {
		start(w.serveSxbet)
	}
	start(w.serveGroupRescan)
	<-w.Ctx.Done()
	wg.Wait()
}

func (w *watch) serveGroupRescan() {
	ticker := time.NewTicker(groupRescanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.Ctx.Done():
			return
		case <-ticker.C:
			w.rescanAllOutcomeGroups()
		}
	}
}

func (w *watch) rescanAllOutcomeGroups() {
	if w.yesno == nil && w.onextwo == nil {
		return
	}
	seenKey := map[string]struct{}{}
	start := time.Now()
	for i := range w.Outcomes {
		key := w.OutcomeGroupKeyAt(i)
		if key == "" {
			continue
		}
		if _, dup := seenKey[key]; dup {
			continue
		}
		seenKey[key] = struct{}{}
		w.dispatchBookUpdate(w.Outcomes[i].ID, "", start)
	}
}

// servePoly 有 Polymarket token 时维持这条连接。
func (w *watch) servePoly() {
	defer w.reconnect(appcommon.PlatformPolymarket)
	assets := polyws.Assets(w.Outcomes)
	if len(assets) == 0 || w.entry.poly == nil {
		return
	}
	st := w.entry.wsStaggerBounds()
	entryws.StaggerConnect(w.Ctx, st.MinMs, st.MaxMs)
	polyws.Run(w.Ctx, assets, w.MapKey, polyws.Session{
		Begin: func() (context.Context, int) { return w.beginConn(appcommon.PlatformPolymarket) },
		Apply: w.applyPoly,
	})
}

// applyPoly 一条 Polymarket 推送调用一次。price_change 的多档就是 Changes。
func (w *watch) applyPoly(msg polyws.Message) {
	recv := time.Now()
	switch msg.Kind {
	case "pong":
		w.touchWS(appcommon.PlatformPolymarket)
	case "pause":
		w.write(event{Gen: msg.Gen, Platform: appcommon.PlatformPolymarket, Kind: "pause"})
	case "book":
		w.write(event{
			Gen: msg.Gen, Platform: appcommon.PlatformPolymarket, Kind: "poly_all_book", ID: msg.ID,
			Bids: msg.Bids, Asks: msg.Asks, Tick: msg.Tick, MinSize: msg.MinSize, TS: msg.TS,
			RecvAt: recv,
		})
	case "price_change":
		w.write(event{
			Gen: msg.Gen, Platform: appcommon.PlatformPolymarket, Kind: "poly_price_change",
			Changes: msg.Changes, TS: msg.TS, RecvAt: recv,
		})
	}
}

// servePredict 有 Predict market id 且配置了 api key 时维持 WS。
func (w *watch) servePredict() {
	defer w.reconnect(appcommon.PlatformPredict)
	ids := predictws.MarketIDs(w.Outcomes)
	key := w.entry.predictAPIKey()
	if len(ids) == 0 || key == "" {
		return
	}
	st := w.entry.wsStaggerBounds()
	entryws.StaggerConnect(w.Ctx, st.MinMs, st.MaxMs)
	predictws.Run(w.Ctx, key, w.Outcomes, w.MapKey, predictws.Session{
		Begin:    func() (context.Context, int) { return w.beginConn(appcommon.PlatformPredict) },
		Apply:    w.applyPredict,
		Snapshot: w.bootstrapPredictBooks,
	})
}

// bootstrapPredictBooks REST 拉本组全部 Predict 盘口，避免 WS 只推变动时库里缺行。
func (w *watch) bootstrapPredictBooks(gen int) {
	if w.entry == nil || w.entry.predict == nil {
		return
	}
	ids := predictws.MarketIDs(w.Outcomes)
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(w.Ctx, 15*time.Second)
	defer cancel()
	books, err := w.entry.predict.GetOrderbooks(ctx, ids)
	if err != nil {
		notification.SendErrorLog(ctx, "strategy_entry-predict-snapshot-failed",
			zap.String("map_key", w.MapKey),
			zap.Int("markets", len(ids)),
			zap.Error(err))
		return
	}
	for i := range books {
		id := strconv.FormatInt(books[i].MarketID, 10)
		if id == "0" {
			continue
		}
		ts := time.Now().UTC()
		if books[i].UpdateTimestampMs > 0 {
			ts = time.UnixMilli(books[i].UpdateTimestampMs).UTC()
		}
		w.write(event{
			Gen: gen, Platform: appcommon.PlatformPredict, Kind: "predict_all_book", ID: id,
			Bids: predictws.LevelsFrom(books[i].Bids), Asks: predictws.LevelsFrom(books[i].Asks), TS: ts,
		})
	}
}

// serveSxbet 有 SX marketHash 且配置 API Key 时维持 orderbook_v3 WS。
func (w *watch) serveSxbet() {
	defer w.reconnect(appcommon.PlatformSxbet)
	hashes := sxbetws.MarketHashes(w.Outcomes)
	if len(hashes) == 0 {
		if w.platformExpected(appcommon.PlatformSxbet) {
			notification.SendErrorLog(w.Ctx, "strategy_entry-sxbet-ws-skip",
				zap.String("map_key", w.MapKey),
				zap.String("reason", "group has SXBET market but outcomes lack marketHash"))
		}
		return
	}
	if w.entry == nil || w.entry.sxbet == nil || w.entry.sxbetAPIKey() == "" {
		notification.SendErrorLog(w.Ctx, "strategy_entry-sxbet-ws-skip",
			zap.String("map_key", w.MapKey),
			zap.String("reason", "missing sxbet client or api_key (platform.extra 或 account)"),
			zap.Int("hashes", len(hashes)))
		return
	}
	st := w.entry.wsStaggerBounds()
	entryws.StaggerConnect(w.Ctx, st.MinMs, st.MaxMs)
	sxbetws.Run(w.Ctx, w.entry.sxbet, w.Outcomes, w.MapKey, sxbetws.Session{
		Begin: func() (context.Context, int) { return w.beginConn(appcommon.PlatformSxbet) },
		Apply: w.applySxbet,
		Snapshot: func(gen int) {
			w.bootstrapSxbetBooks(gen)
		},
		Stagger: func() { entryws.StaggerConnect(w.Ctx, st.MinMs, st.MaxMs) },
	})
}

func (w *watch) bootstrapSxbetBooks(gen int) {
	if w.entry == nil || w.entry.sxbet == nil {
		return
	}
	for _, hash := range sxbetws.MarketHashes(w.Outcomes) {
		ctx, cancel := context.WithTimeout(w.Ctx, 15*time.Second)
		snap, err := w.entry.sxbet.GetOrderbookSnapshot(ctx, hash)
		cancel()
		if err != nil || snap == nil {
			continue
		}
		msg, ok := sxbetws.MessageFromSnapshot(gen, snap)
		if !ok {
			continue
		}
		w.applySxbet(msg)
	}
}

func (w *watch) applySxbet(msg sxbetws.Message) {
	recv := time.Now()
	switch msg.Kind {
	case "heartbeat":
		w.touchWS(appcommon.PlatformSxbet)
	case "pause":
		w.write(event{Gen: msg.Gen, Platform: appcommon.PlatformSxbet, Kind: "pause"})
	case "book":
		w.write(event{
			Gen: msg.Gen, Platform: appcommon.PlatformSxbet, Kind: "sxbet_all_book", ID: msg.ID,
			Bids: msg.Bids, Asks: msg.Asks, NotAsks: msg.NotAsks, TS: msg.TS, RecvAt: recv,
		})
	}
}

func (w *watch) applyPredict(msg predictws.Message) {
	recv := time.Now()
	switch msg.Kind {
	case "heartbeat":
		w.touchWS(appcommon.PlatformPredict)
	case "pause":
		w.write(event{Gen: msg.Gen, Platform: appcommon.PlatformPredict, Kind: "pause"})
	case "book":
		w.write(event{
			Gen: msg.Gen, Platform: appcommon.PlatformPredict, Kind: "predict_all_book", ID: msg.ID,
			Bids: msg.Bids, Asks: msg.Asks, TS: msg.TS, RecvAt: recv,
		})
	}
}

// serveKalshi 有 Kalshi ticker 时维持这条连接。
func (w *watch) serveKalshi() {
	defer w.reconnect(appcommon.PlatformKalshi)
	tickers := kalshiws.Tickers(w.Outcomes)
	if len(tickers) == 0 || w.entry.kalshi == nil {
		return
	}
	st := w.entry.wsStaggerBounds()
	entryws.StaggerConnect(w.Ctx, st.MinMs, st.MaxMs)
	kalshiws.Run(w.Ctx, w.entry.kalshi, tickers, w.MapKey, func() httpentity.KalshiAccount {
		return w.entry.credsNow().kalshi
	}, func() bool {
		return w.entry.warnKalshiKey.CompareAndSwap(false, true)
	}, kalshiws.Session{
		Begin: func() (context.Context, int) { return w.beginConn(appcommon.PlatformKalshi) },
		Apply: w.applyKalshi,
	})
}

// applyKalshi 一条 Kalshi 推送调用一次。
func (w *watch) applyKalshi(msg kalshiws.Feed) {
	recv := time.Now()
	switch msg.Kind {
	case "pause":
		w.write(event{Gen: msg.Gen, Platform: appcommon.PlatformKalshi, Kind: "pause"})
	case "snap":
		w.write(event{
			Gen: msg.Gen, Platform: appcommon.PlatformKalshi, Kind: "kalshi_all_book", ID: msg.ID,
			Bids: msg.Bids, NoBids: msg.NoBids, Seq: msg.Seq, TS: msg.TS, RecvAt: recv,
		})
	case "delta":
		w.write(event{
			Gen: msg.Gen, Platform: appcommon.PlatformKalshi, Kind: "kalshi_price_change", ID: msg.ID,
			Side: msg.Side, Price: msg.Price, Delta: msg.Delta, Seq: msg.Seq, TS: msg.TS, RecvAt: recv,
		})
	}
}

// write 把这一条写入内存盘口。price_change 的多档是消息体，写完检测一次。
// 热路径：先改簿 → 立刻派发试算；Redis 落库异步，不挡 WS→检测。
func (w *watch) write(e event) {
	if e.TS.IsZero() {
		e.TS = recvAtOrNow(e.RecvAt)
	}
	if !w.ApplyBookEvent(func() bool {
		return w.applyBookEvent(e)
	}) {
		return
	}
	w.touchWS(e.Platform)

	if e.Mirror {
		// 镜像簿：不抢单、不向对端 relay；落库与官方 WS 相同（异步 Redis → ws_book_flush）。
		if w.entry != nil && w.entry.wsBookQueue != nil {
			go w.persistBookEventWS(e)
		}
		return
	}

	outcomeIDs := w.outcomeIDsForGrab(e)
	platform := e.Platform
	start := recvAtOrNow(e.RecvAt)
	for _, outcomeID := range outcomeIDs {
		oid := outcomeID
		go w.dispatchBookUpdate(oid, platform, start)
	}

	w.maybeRelayBook(e)

	if w.entry != nil && w.entry.wsBookQueue != nil {
		go w.persistBookEventWS(e)
	}
}

func (w *watch) persistBookEventWS(e event) {
	rows := w.orderBookRowsFromEvent(e)
	w.enqueueBookPersistWS(e, rows)
}

func (w *watch) applyBookEvent(e event) bool {
	if e.Gen != w.currentGen(e.Platform) {
		return false
	}
	switch e.Kind {
	case "pause":
		// 连接换代或断开，这家盘口先标成不可交易。
		w.markWSPause(e.Platform)
		w.Books.PausePlatform(e.Platform)
		return false
	case "poly_all_book":
		// 全量整本替换。订阅后的第一条，以及之后成交触发的 book，都走这里。
		if !w.Books.ApplyPolyBook(e.ID, e.Bids, e.Asks, e.Tick, e.MinSize, e.TS) {
			return false
		}
		if w.shouldSyncPolyComplementFromYes(e.ID) {
			w.syncPolyComplementNo(e.ID, e.TS)
		}
	case "poly_price_change":
		// 一条 price_change 里的多档一起写入。
		w.Books.ApplyPolyLevels(e.Changes, e.TS)
		for tok := range w.polyTokensTouched(e.Changes) {
			if w.shouldSyncPolyComplementFromYes(tok) {
				w.syncPolyComplementNo(tok, e.TS)
			}
		}
	case "kalshi_all_book":
		// 订阅成功后的全量。seq 作为后续增量的起点。
		if !w.Books.ApplyKalshiSnapshot(e.ID, e.Bids, e.NoBids, e.Seq, e.TS) {
			return false
		}
		w.syncComplementNoBook(appcommon.PlatformKalshi, e.ID, e.TS)
	case "predict_all_book":
		if !w.Books.ApplyPredictBook(e.ID, e.Bids, e.Asks, e.TS) {
			return false
		}
		w.syncComplementNoBook(appcommon.PlatformPredict, e.ID, e.TS)
	case "sxbet_all_book":
		if !w.Books.ApplySxbetBook(e.ID, e.Bids, e.Asks, e.TS) {
			return false
		}
		w.Books.ApplySxbetNotAsksBook(e.ID, e.NotAsks, e.TS)
	case "kalshi_price_change":
		// 订阅WS成功后，kalshi开始推送增量变化的订单簿信息
		ok, gap := w.Books.ApplyKalshiDelta(e.ID, e.Side, e.Price, e.Delta, e.Seq, e.TS)
		if gap {
			w.Books.PausePlatform(appcommon.PlatformKalshi)
			notification.SendErrorLog(w.Ctx, "strategy_entry-kalshi-seq-gap",
				zap.String("map_key", w.MapKey),
				zap.String("ticker", e.ID),
				zap.Int64("seq", e.Seq))
			w.reconnect(appcommon.PlatformKalshi)
			return false
		}
		if !ok {
			return false
		}
		w.syncComplementNoBook(appcommon.PlatformKalshi, e.ID, e.TS)
	default:
		return false
	}
	return true
}

// outcomeIDsForGrab 从本条 WS 事件解析需试算的 outcome（YES/NO token、SX hash 等均触发）。
func (w *watch) outcomeIDsForGrab(e event) []uint {
	var ids []uint
	seen := map[uint]struct{}{}
	add := func(id uint, ok bool) {
		if !ok || id == 0 {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	switch e.Kind {
	case "poly_price_change":
		for _, ch := range e.Changes {
			id, ok := w.outcomeIDOf(e.Platform, ch.ID)
			add(id, ok)
		}
	default:
		id, ok := w.outcomeIDOf(e.Platform, e.ID)
		add(id, ok)
	}
	return ids
}

func (w *watch) dispatchBookUpdate(outcomeID uint, platform string, start time.Time) {
	if w.yesno == nil && w.onextwo == nil {
		return
	}
	if !conf.IsNodeAllMode() {
		if prof := w.entry.NodeProfile(); prof != nil && !prof.MayInitiateArb(platform) {
			return
		}
	}
	// yesno / onextwo 并行：各自测 WS→试算，互不把对方发单耗时算进去。
	if w.yesno != nil {
		go w.yesno.OnBookUpdate(outcomeID, platform, start)
	}
	if w.onextwo != nil {
		go w.onextwo.OnBookUpdate(outcomeID, platform, start)
	}
}

func recvAtOrNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

func (w *watch) polyNoTokenForYes(yesToken string) string {
	yesToken = strings.TrimSpace(yesToken)
	idx, ok := w.ByToken[yesToken]
	if !ok || idx < 0 || idx >= len(w.Outcomes) {
		return ""
	}
	oc := &w.Outcomes[idx]
	if !strings.EqualFold(oc.Platform, appcommon.PlatformPolymarket) {
		return ""
	}
	if strings.TrimSpace(oc.YesTokenID) != yesToken {
		return ""
	}
	return strings.TrimSpace(oc.NoTokenID)
}

func (w *watch) isPolyYesToken(token string) bool {
	token = strings.TrimSpace(token)
	idx, ok := w.ByToken[token]
	if !ok || idx < 0 || idx >= len(w.Outcomes) {
		return false
	}
	oc := &w.Outcomes[idx]
	return strings.EqualFold(oc.Platform, appcommon.PlatformPolymarket) &&
		strings.TrimSpace(oc.YesTokenID) == token
}

func (w *watch) shouldSyncPolyComplementFromYes(yesToken string) bool {
	yesToken = strings.TrimSpace(yesToken)
	if !w.isPolyYesToken(yesToken) {
		return false
	}
	noTok := w.polyNoTokenForYes(yesToken)
	// 已订独立 NO token WS 时不再用 YES 互补覆盖。
	return noTok == "" || noTok == yesToken
}

func (w *watch) syncPolyComplementNo(yesToken string, ts time.Time) {
	noTok := w.polyNoTokenForYes(yesToken)
	if noTok == "" {
		return
	}
	w.Books.SyncPolyNoTokenFromYes(yesToken, noTok, ts)
}

func complementNoBookKey(oc *persistententity.MarketOutcome) string {
	if k := strings.TrimSpace(oc.NoTokenID); k != "" {
		return k
	}
	mid := strings.TrimSpace(oc.PlatformMarketOutcomeID)
	if mid == "" {
		return ""
	}
	return mid + ":no"
}

func (w *watch) syncComplementNoBook(platform, yesBookKey string, ts time.Time) {
	platform = strings.ToUpper(strings.TrimSpace(platform))
	yesBookKey = strings.TrimSpace(yesBookKey)
	if yesBookKey == "" {
		return
	}
	var idx int
	var ok bool
	switch platform {
	case appcommon.PlatformKalshi:
		idx, ok = w.ByTicker[yesBookKey]
	case appcommon.PlatformPredict:
		idx, ok = w.ByPredict[yesBookKey]
	case appcommon.PlatformSxbet:
		idx, ok = w.BySxbet[yesBookKey]
	default:
		return
	}
	if !ok || idx < 0 || idx >= len(w.Outcomes) {
		return
	}
	noKey := complementNoBookKey(&w.Outcomes[idx])
	if noKey == "" || noKey == yesBookKey {
		return
	}
	w.Books.SyncComplementNoFromYes(platform, yesBookKey, noKey, ts)
}

func (w *watch) polyYesTokensTouched(changes []book.PolyChange) map[string]struct{} {
	out := make(map[string]struct{}, len(changes))
	for _, ch := range changes {
		if !w.isPolyYesToken(ch.ID) {
			continue
		}
		out[strings.TrimSpace(ch.ID)] = struct{}{}
	}
	return out
}

func (w *watch) polyTokensTouched(changes []book.PolyChange) map[string]struct{} {
	out := make(map[string]struct{}, len(changes))
	for _, ch := range changes {
		tok := strings.TrimSpace(ch.ID)
		if tok == "" {
			continue
		}
		if _, ok := w.ByToken[tok]; !ok {
			continue
		}
		out[tok] = struct{}{}
	}
	return out
}

// enqueueBookPersistWS 将 WS 盘口推入 Redis，由 ws_book_flush 批量写 market_order_book_ws。
func eventSnapshotMs(e event) int64 {
	if !e.TS.IsZero() {
		return e.TS.UnixMilli()
	}
	if !e.RecvAt.IsZero() {
		return e.RecvAt.UnixMilli()
	}
	return time.Now().UnixMilli()
}

func snapshotMsForWSRow(row *persistententity.OrderBook, e event) int64 {
	if row != nil && row.SnapshotAtMs > 0 {
		return row.SnapshotAtMs
	}
	return eventSnapshotMs(e)
}

func (w *watch) enqueueBookPersistWS(e event, rows []*persistententity.OrderBook) {
	if len(rows) == 0 {
		return
	}
	q := w.entry.wsBookQueue
	for _, row := range rows {
		if row == nil {
			continue
		}
		dup := cloneOrderBookRow(row)
		w.enrichBookRow(dup)
		if dup.SnapshotAtMs <= 0 {
			dup.SnapshotAtMs = eventSnapshotMs(e)
		}
		wsRow := persistententity.OrderBookWSCopy(dup)
		if wsRow == nil {
			continue
		}
		if !w.allowWSPersistRow(dup.Platform, dup.TokenID) {
			continue
		}
		wsRow.SnapshotAtMs = snapshotMsForWSRow(dup, e)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := q.Push(ctx, wsRow)
		cancel()
		if err != nil {
			notification.SendErrorLog(ctx, "strategy_entry-ws-book-queue-push",
				zap.Error(err),
				zap.String("platform", dup.Platform),
				zap.String("outcome_id", dup.PlatformMarketOutcomeID),
				zap.String("token_id", dup.TokenID))
		}
	}
}

func (w *watch) allowWSPersistRow(platform, tokenID string) bool {
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return true
	}
	key := strings.ToUpper(strings.TrimSpace(platform)) + "|" + tokenID
	now := time.Now()
	w.wsPersistMu.Lock()
	defer w.wsPersistMu.Unlock()
	if w.wsPersistLast == nil {
		w.wsPersistLast = make(map[string]time.Time)
	}
	if t, ok := w.wsPersistLast[key]; ok && now.Sub(t) < wsBookPersistMinInterval {
		return false
	}
	w.wsPersistLast[key] = now
	return true
}

func cloneOrderBookRow(src *persistententity.OrderBook) *persistententity.OrderBook {
	if src == nil {
		return nil
	}
	dup := *src
	if src.MapKey != nil {
		v := *src.MapKey
		dup.MapKey = &v
	}
	if src.Category != nil {
		v := *src.Category
		dup.Category = &v
	}
	if src.SubCategory != nil {
		v := *src.SubCategory
		dup.SubCategory = &v
	}
	if src.Competition != nil {
		v := *src.Competition
		dup.Competition = &v
	}
	if src.CompetitionEn != nil {
		v := *src.CompetitionEn
		dup.CompetitionEn = &v
	}
	if src.MarketName != nil {
		v := *src.MarketName
		dup.MarketName = &v
	}
	if src.OutcomeName != nil {
		v := *src.OutcomeName
		dup.OutcomeName = &v
	}
	if src.TokenName != nil {
		v := *src.TokenName
		dup.TokenName = &v
	}
	if src.SelectionID != nil {
		v := *src.SelectionID
		dup.SelectionID = &v
	}
	return &dup
}

func (w *watch) enrichBookRow(row *persistententity.OrderBook) {
	if w == nil || row == nil {
		return
	}
	oc := w.outcomeForBookRow(row)
	if oc == nil {
		return
	}
	var fx *persistententity.Market
	if m, ok := w.MarketsByRowID[oc.MarketRowID]; ok {
		fx = &m
	}
	obcommon.EnrichOrderBookFromOutcome(row, oc, fx, row.TokenID)
}

func (w *watch) outcomeForBookRow(row *persistententity.OrderBook) *persistententity.MarketOutcome {
	if w == nil || row == nil {
		return nil
	}
	wantPlat := strings.ToUpper(strings.TrimSpace(row.Platform))
	wantOutcome := strings.TrimSpace(row.PlatformMarketOutcomeID)
	for i := range w.Outcomes {
		oc := &w.Outcomes[i]
		if strings.ToUpper(strings.TrimSpace(oc.Platform)) != wantPlat {
			continue
		}
		if strings.TrimSpace(oc.PlatformMarketOutcomeID) == wantOutcome {
			return oc
		}
	}
	return nil
}

// orderBookRowsFromEvent 按平台与事件类型取出待落库的盘口行。
func (w *watch) orderBookRowsFromEvent(e event) []*persistententity.OrderBook {
	switch e.Kind {
	case "poly_all_book":
		return w.bookRowsForPolyTokenAllSides(e.ID)
	case "poly_price_change":
		var rows []*persistententity.OrderBook
		seenIdx := make(map[int]struct{}, len(e.Changes))
		for _, ch := range e.Changes {
			token := strings.TrimSpace(ch.ID)
			if token == "" {
				continue
			}
			idx, ok := w.ByToken[token]
			if !ok {
				continue
			}
			if _, dup := seenIdx[idx]; dup {
				continue
			}
			seenIdx[idx] = struct{}{}
			rows = append(rows, w.bookRowsForPolyOutcome(idx)...)
		}
		return rows
	case "kalshi_all_book", "kalshi_price_change":
		return w.bookRowsForKalshiTicker(e.ID)
	case "predict_all_book":
		return w.bookRowsForPredictMarket(e)
	case "sxbet_all_book":
		return w.bookRowsForSxbetMarket(e)
	default:
		return nil
	}
}

func (w *watch) bookRowsForPolyTokenAllSides(token string) []*persistententity.OrderBook {
	idx, ok := w.ByToken[strings.TrimSpace(token)]
	if !ok {
		return nil
	}
	return w.bookRowsForPolyOutcome(idx)
}

func (w *watch) bookRowsForPolyOutcome(outcomeIndex int) []*persistententity.OrderBook {
	if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) {
		return nil
	}
	oc := &w.Outcomes[outcomeIndex]
	var rows []*persistententity.OrderBook
	for _, token := range []string{oc.YesTokenID, oc.NoTokenID} {
		rows = append(rows, w.bookRowsForPolyToken(token)...)
	}
	return rows
}

func (w *watch) bookRowsForPolyToken(token string) []*persistententity.OrderBook {
	idx, ok := w.ByToken[strings.TrimSpace(token)]
	if !ok {
		return nil
	}
	b, ok := w.Books.Get(appcommon.PlatformPolymarket, strings.TrimSpace(token))
	if !ok {
		return nil
	}
	oc := &w.Outcomes[idx]
	row := bookRow(oc, w.fixtureForOutcome(oc), b.Bids, b.Asks, strings.TrimSpace(token))
	if row == nil {
		return nil
	}
	if !b.ExchangeTS.IsZero() {
		row.SnapshotAtMs = b.ExchangeTS.UnixMilli()
	}
	return []*persistententity.OrderBook{row}
}

func (w *watch) bookRowsForSxbetMarket(e event) []*persistententity.OrderBook {
	marketHash := strings.TrimSpace(e.ID)
	idx, ok := w.BySxbet[marketHash]
	if !ok {
		return nil
	}
	b, ok := w.Books.Get(appcommon.PlatformSxbet, marketHash)
	if !ok {
		return nil
	}
	oc := &w.Outcomes[idx]
	ms := eventSnapshotMs(e)
	var rows []*persistententity.OrderBook
	if token := strings.TrimSpace(oc.YesTokenID); token != "" {
		row := bookRow(oc, w.fixtureForOutcome(oc), b.Bids, b.Asks, token)
		row.SnapshotAtMs = ms
		rows = append(rows, row)
	}
	no, ok := w.Books.Get(appcommon.PlatformSxbet, marketHash+":not")
	if ok && no.Live {
		token := strings.TrimSpace(oc.NoTokenID)
		if token == "" {
			token = marketHash + ":no"
		}
		row := bookRow(oc, w.fixtureForOutcome(oc), no.Bids, no.Asks, token)
		row.SnapshotAtMs = ms
		rows = append(rows, row)
	}
	return rows
}

func (w *watch) sxbetPersistRows(oc *persistententity.MarketOutcome, yesBids, yesAsks []book.Level, updateTimestampMs int64) []*persistententity.OrderBook {
	if w == nil || oc == nil {
		return nil
	}
	var fx *persistententity.Market
	if m, ok := w.MarketsByRowID[oc.MarketRowID]; ok {
		fx = &m
	}
	snapMs := updateTimestampMs
	if snapMs <= 0 {
		snapMs = time.Now().UnixMilli()
	}
	rows := obcommon.PredictBookRowsWithFixture(oc, fx, yesBids, yesAsks, snapMs)
	if len(rows) == 0 {
		return nil
	}
	out := make([]*persistententity.OrderBook, 0, len(rows))
	for _, r := range rows {
		if r != nil {
			out = append(out, r)
		}
	}
	return out
}

func (w *watch) bookRowsForPredictMarket(e event) []*persistententity.OrderBook {
	marketID := strings.TrimSpace(e.ID)
	idx, ok := w.ByPredict[marketID]
	if !ok {
		return nil
	}
	b, ok := w.Books.Get(appcommon.PlatformPredict, marketID)
	if !ok {
		return nil
	}
	ms := int64(0)
	if !e.TS.IsZero() {
		ms = e.TS.UnixMilli()
	}
	return w.predictPersistRows(&w.Outcomes[idx], b.Bids, b.Asks, ms)
}

func (w *watch) predictPersistRows(oc *persistententity.MarketOutcome, yesBids, yesAsks []book.Level, updateTimestampMs int64) []*persistententity.OrderBook {
	if w == nil || oc == nil {
		return nil
	}
	var fx *persistententity.Market
	if m, ok := w.MarketsByRowID[oc.MarketRowID]; ok {
		fx = &m
	}
	snapMs := updateTimestampMs
	if snapMs <= 0 {
		snapMs = time.Now().UnixMilli()
	}
	rows := obcommon.PredictBookRowsWithFixture(oc, fx, yesBids, yesAsks, snapMs)
	if len(rows) == 0 {
		return nil
	}
	out := make([]*persistententity.OrderBook, 0, len(rows))
	for _, r := range rows {
		if r == nil {
			continue
		}
		out = append(out, r)
	}
	return out
}

func (w *watch) bookRowsForKalshiTicker(ticker string) []*persistententity.OrderBook {
	ticker = strings.TrimSpace(ticker)
	idx, ok := w.ByTicker[ticker]
	if !ok {
		return nil
	}
	b, ok := w.Books.Get(appcommon.PlatformKalshi, ticker)
	if !ok {
		return nil
	}
	oc := &w.Outcomes[idx]
	row := bookRow(oc, w.fixtureForOutcome(oc), b.Bids, b.Asks, ticker)
	if row == nil {
		return nil
	}
	if !b.ExchangeTS.IsZero() {
		row.SnapshotAtMs = b.ExchangeTS.UnixMilli()
	}
	return []*persistententity.OrderBook{row}
}

// bookRowsForHit 取出这次组合两边相关的盘口行，供协程直接写 DB。
func (w *watch) bookRowsForHit(view book.Snapshot, aIndex, bIndex int) []*persistententity.OrderBook {
	var rows []*persistententity.OrderBook
	for _, outcomeIndex := range []int{aIndex, bIndex} {
		if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) {
			continue
		}
		oc := &w.Outcomes[outcomeIndex]
		if strings.EqualFold(oc.Platform, appcommon.PlatformPolymarket) {
			for _, token := range []string{oc.YesTokenID, oc.NoTokenID} {
				token = strings.TrimSpace(token)
				idx, ok := w.ByToken[token]
				if !ok {
					continue
				}
				bk, ok := view.Get(appcommon.PlatformPolymarket, token)
				if !ok {
					continue
				}
				tokOc := &w.Outcomes[idx]
				row := bookRow(tokOc, w.fixtureForOutcome(tokOc), bk.Bids, bk.Asks, token)
				row.SnapshotAtMs = bk.ExchangeTS.UnixMilli()
				rows = append(rows, row)
			}
			continue
		}
		bookID := strings.TrimSpace(oc.PlatformMarketOutcomeID)
		var idx int
		var ok bool
		switch strings.ToUpper(strings.TrimSpace(oc.Platform)) {
		case appcommon.PlatformKalshi:
			idx, ok = w.ByTicker[bookID]
		case appcommon.PlatformPredict:
			idx, ok = w.ByPredict[bookID]
		case appcommon.PlatformSxbet:
			idx, ok = w.BySxbet[bookID]
		default:
			continue
		}
		if !ok {
			continue
		}
		bk, ok := view.Get(oc.Platform, bookID)
		if !ok {
			continue
		}
		if strings.EqualFold(oc.Platform, appcommon.PlatformPredict) {
			rows = append(rows, w.predictPersistRows(&w.Outcomes[idx], bk.Bids, bk.Asks, bk.ExchangeTS.UnixMilli())...)
			continue
		}
		if strings.EqualFold(oc.Platform, appcommon.PlatformSxbet) {
			rows = append(rows, w.sxbetPersistRows(&w.Outcomes[idx], bk.Bids, bk.Asks, bk.ExchangeTS.UnixMilli())...)
			continue
		}
		hitOc := &w.Outcomes[idx]
		row := bookRow(hitOc, w.fixtureForOutcome(hitOc), bk.Bids, bk.Asks, bookID)
		row.SnapshotAtMs = bk.ExchangeTS.UnixMilli()
		rows = append(rows, row)
	}
	return rows
}

func (w *watch) predictSlippage() broker.PredictSlippage {
	if w.entry == nil {
		return broker.PredictSlippage{Abs: 0.03}
	}
	p := w.entry.Params()
	abs := p.PredictSlippage
	if !(abs > 0) {
		abs = 0.03
	}
	return broker.PredictSlippage{Abs: abs}
}

func (w *watch) reserveFireOpportunity(mapKey, arbID, strategyType string) uint {
	if w == nil || w.entry == nil || w.entry.oppRepo == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pg := yesno.PersistGrab{
		OppRepo:   w.entry.oppRepo,
		SimOrders: w.entry.Params().SimOrdersEnabled,
	}
	id, err := yesno.ReserveFireOpportunity(ctx, pg, mapKey, arbID, arbID, strategyType)
	if err != nil {
		notification.SendErrorLog(ctx, "strategy_entry-ReserveFireOpportunityFailed",
			zap.String("map_key", mapKey), zap.String("arb_id", arbID), zap.Error(err))
		return 0
	}
	return id
}

func (w *watch) reserveFireOppAsync(mapKey, arbID, strategyType string) {
	if w == nil || w.entry == nil {
		return
	}
	id := w.reserveFireOpportunity(mapKey, arbID, strategyType)
	if id > 0 {
		w.fireArbOppID.Store(uint64(id))
	}
}

func (w *watch) awaitFireArbOppID(maxWait time.Duration) uint {
	if w == nil || maxWait <= 0 {
		if w != nil {
			return uint(w.fireArbOppID.Load())
		}
		return 0
	}
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if id := uint(w.fireArbOppID.Load()); id > 0 {
			return id
		}
		time.Sleep(2 * time.Millisecond)
	}
	return uint(w.fireArbOppID.Load())
}

func (w *watch) withFireArbID(arbID, strategyType string, triggerUnixMs int64, fn func()) {
	if fn == nil {
		return
	}
	arbID = strings.TrimSpace(arbID)
	strategyType = strings.TrimSpace(strategyType)
	if arbID != "" {
		w.fireArbID.Store(arbID)
		defer w.fireArbID.Store("")
	}
	if strategyType != "" {
		w.fireStrategyType.Store(strategyType)
		defer w.fireStrategyType.Store("")
	}
	w.fireArbOppID.Store(0)
	defer w.fireArbOppID.Store(0)
	w.beginFireTimeline(triggerUnixMs)
	defer w.endFireTimeline()
	// 仅双节点：异步占位 arb_binary_opportunity（arb_opp_no=arb_id）；--node=ALL 不占位，SaveGrabHit 单次 BatchCreate。
	if arbID != "" && !conf.IsNodeAllMode() {
		mapKey := strings.TrimSpace(w.MapKey)
		go w.reserveFireOppAsync(mapKey, arbID, strategyType)
	}
	fn()
}

func (w *watch) beginFireTimeline(triggerUnixMs int64) {
	if w == nil {
		return
	}
	w.fireTimelineMu.Lock()
	defer w.fireTimelineMu.Unlock()
	w.fireTimeline = ordertimelist.NewWS(triggerUnixMs)
}

func (w *watch) endFireTimeline() {
	if w == nil {
		return
	}
	w.fireTimelineMu.Lock()
	defer w.fireTimelineMu.Unlock()
	w.fireTimeline = nil
}

func (w *watch) fireTimeListJSON() string {
	if w == nil {
		return ""
	}
	w.fireTimelineMu.Lock()
	defer w.fireTimelineMu.Unlock()
	if w.fireTimeline == nil {
		return ""
	}
	return w.fireTimeline.JSON()
}

func (w *watch) recordPreAPI(platform string) {
	if w == nil {
		return
	}
	w.fireTimelineMu.Lock()
	defer w.fireTimelineMu.Unlock()
	if w.fireTimeline == nil {
		return
	}
	w.fireTimeline.SetPreAPI(platform, time.Now().UnixMilli())
}

func (w *watch) mergeSendTiming(platform string, t watchgroup.LegTiming) {
	if w == nil {
		return
	}
	w.fireTimelineMu.Lock()
	defer w.fireTimelineMu.Unlock()
	if w.fireTimeline == nil {
		return
	}
	w.fireTimeline.MergeSendTiming(platform, t.PreAPIMS, t.ExchangeMS, t.KnownMS)
}

func (w *watch) recordRelayOutTerminal(platform string) {
	known := time.Now().UnixMilli()
	w.fireTimelineMu.Lock()
	defer w.fireTimelineMu.Unlock()
	if w.fireTimeline == nil {
		return
	}
	w.fireTimeline.SetTerminal(platform, nil, known)
}

func (w *watch) bookAgeMs(platform string) int64 {
	if w == nil {
		return -1
	}
	platform = strings.ToUpper(strings.TrimSpace(platform))
	h := w.wsHealthState()
	h.mu.Lock()
	t, ok := h.lastRx[platform]
	h.mu.Unlock()
	if !ok || t.IsZero() {
		return -1
	}
	return time.Since(t).Milliseconds()
}

func (w *watch) sendOnOutcome(outcomeIndex int, buyYes bool, px, qty float64, relaySideNo uint8) (watchgroup.SendResult, error) {
	if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) || w.entry == nil {
		return watchgroup.SendResult{}, nil
	}
	oc := &w.Outcomes[outcomeIndex]
	platform := strings.ToUpper(strings.TrimSpace(oc.Platform))
	if prof := w.entry.NodeProfile(); prof != nil && !prof.IsLocalPlatform(platform) {
		if prof.EdgeForPlatform(platform) == nil {
			return watchgroup.SendResult{}, errors.New("no relay edge for platform " + platform)
		}
		hub := w.entry.Relay()
		if hub == nil {
			return watchgroup.SendResult{}, errors.New("relay hub unavailable for platform " + platform)
		}
		cmd := noderelay.HedgeCmd{
			MapKey:                  w.MapKey,
			Platform:                platform,
			BookID:                  PlatformBookWireID(platform, oc, buyYes),
			LegTokenID:              relayLegTokenForWire(platform, oc, buyYes),
			PlatformMarketOutcomeID: strings.TrimSpace(oc.PlatformMarketOutcomeID),
			BuyYes:                  buyYes,
			Px:                      px,
			Qty:                     qty,
		}
		arbID := ""
		if v := w.fireArbID.Load(); v != nil {
			if id, _ := v.(string); strings.TrimSpace(id) != "" {
				arbID = strings.TrimSpace(id)
			}
		}
		if arbID == "" {
			arbID = yesno.NewArbID()
		}
		cmd.ArbID = arbID
		if v := w.fireStrategyType.Load(); v != nil {
			if st, _ := v.(string); strings.TrimSpace(st) != "" {
				cmd.StrategyType = strings.TrimSpace(st)
			}
		}
		if relaySideNo > 0 {
			cmd.SideNo = relaySideNo
		}
		cmd.ClientOrderID = noderelay.LegClientOrderID(arbID, cmd)
		cmd.ArbOppNo = arbID
		w.recordPreAPI(platform)
		err := hub.SendHedge(platform, cmd)
		w.recordRelayOutTerminal(platform)
		if err != nil {
			return watchgroup.SendResult{}, err
		}
		// 对端写 RELAY_IN 到共享库；发起侧不落 RELAY_OUT 行。
		return watchgroup.SendResult{RoutedPeer: true, ClientOrderID: cmd.ClientOrderID}, nil
	}
	if w.entry.Params().SimOrdersEnabled {
		w.recordPreAPI(platform)
		res := broker.SimulateSend(px, qty)
		now := time.Now().UnixMilli()
		res.Timing = watchgroup.LegTiming{PreAPIMS: now, KnownMS: now, ExchangeMS: now}
		w.mergeSendTiming(platform, res.Timing)
		return res, nil
	}
	c := w.entry.credsNow()
	orderQty := qty
	view, _ := w.StrategySnapshot()
	es, esOK := yesno.QuoteExecSide(w.Watch, view, outcomeIndex)
	if esOK {
		orderQty = es.OrderShares(buyYes, qty)
	}
	w.recordPreAPI(platform)
	res, err := broker.SendOnOutcome(
		w.entry.poly, w.entry.kalshi, w.entry.predict, w.entry.sxbet,
		broker.PolyCreds{Account: c.poly, OK: c.polyOK},
		broker.KalshiCreds{Account: c.kalshi, OK: c.kalshiOK},
		broker.PredictCreds{Account: c.predict, OK: c.predictOK},
		broker.SxbetCreds{Account: c.sxbet, OK: c.sxbetOK},
		oc, buyYes, px, orderQty,
		outcomeIndex < len(w.negRisk) && w.negRisk[outcomeIndex],
		w.predictSlippage(),
	)
	if esOK {
		res.Fill = es.FillToNet(buyYes, res.Fill)
	}
	if res.Timing.KnownMS == 0 && err == nil {
		now := time.Now().UnixMilli()
		res.Timing.KnownMS = now
		if res.Timing.ExchangeMS == 0 {
			res.Timing.ExchangeMS = now
		}
	}
	w.mergeSendTiming(platform, res.Timing)
	return res, err
}

func (w *watch) flattenOnOutcome(outcomeIndex int, boughtYes bool, mine, other float64) {
	if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) || w.entry == nil || mine <= 0 || other > 0 {
		return
	}
	oc := &w.Outcomes[outcomeIndex]
	c := w.entry.credsNow()
	qty := mine
	view, _ := w.StrategySnapshot()
	if es, esOK := yesno.QuoteExecSide(w.Watch, view, outcomeIndex); esOK {
		qty = es.OrderShares(boughtYes, mine)
	}
	broker.FlattenOnOutcome(
		w.entry.poly, w.entry.kalshi, w.entry.predict, w.entry.sxbet,
		broker.PolyCreds{Account: c.poly, OK: c.polyOK},
		broker.KalshiCreds{Account: c.kalshi, OK: c.kalshiOK},
		broker.PredictCreds{Account: c.predict, OK: c.predictOK},
		broker.SxbetCreds{Account: c.sxbet, OK: c.sxbetOK},
		oc, boughtYes, qty, 0,
		outcomeIndex < len(w.negRisk) && w.negRisk[outcomeIndex],
		w.predictSlippage(),
	)
}

// savePoly 把这个 token 的盘口交给异步落库。
func (w *watch) savePoly(token string) {
	idx, ok := w.ByToken[token]
	if !ok || w.entry.flush == nil {
		return
	}
	b, ok := w.Books.Get(appcommon.PlatformPolymarket, token)
	if !ok {
		return
	}
	oc := &w.Outcomes[idx]
	w.entry.flush.Book(bookRow(oc, w.fixtureForOutcome(oc), b.Bids, b.Asks, token))
}

// saveKalshi 把这个 ticker 的盘口交给异步落库。
func (w *watch) saveKalshi(ticker string) {
	idx, ok := w.ByTicker[ticker]
	if !ok || w.entry.flush == nil {
		return
	}
	b, ok := w.Books.Get(appcommon.PlatformKalshi, ticker)
	if !ok {
		return
	}
	oc := &w.Outcomes[idx]
	w.entry.flush.Book(bookRow(oc, w.fixtureForOutcome(oc), b.Bids, b.Asks, ticker))
}

// booksJSON 单 outcome 时只写 side 1；两边时写 side 1 + side 2。
func (w *watch) booksJSON(ocs ...*persistententity.MarketOutcome) string {
	if len(ocs) == 1 && ocs[0] != nil {
		return w.booksJSONForOutcomePair(w.outcomeIndexByPtr(ocs[0]), -1)
	}
	if len(ocs) >= 2 {
		return w.booksJSONForOutcomePair(w.outcomeIndexByPtr(ocs[0]), w.outcomeIndexByPtr(ocs[1]))
	}
	return `{"outcomes":[]}`
}

func (w *watch) outcomeIndexByPtr(oc *persistententity.MarketOutcome) int {
	if oc == nil {
		return -1
	}
	for i := range w.Outcomes {
		if w.Outcomes[i].ID == oc.ID {
			return i
		}
	}
	return -1
}

func (w *watch) booksJSONForOutcomePair(outcomeIndexA, outcomeIndexB int) string {
	return w.BooksJSONForOutcomePair(outcomeIndexA, outcomeIndexB)
}

// beginConn 换一代连接。旧连接上迟到的包会被丢掉。
func (w *watch) beginConn(platform string) (context.Context, int) {
	var result context.Context
	var gen int
	w.ApplyBookEvent(func() bool {
		result, gen = w.beginBookConnection(platform)
		w.Books.PausePlatform(platform)
		return true
	})
	return result, gen
}

func (w *watch) beginBookConnection(platform string) (context.Context, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.conn[platform]
	if st == nil {
		st = &connState{}
		w.conn[platform] = st
	}
	if st.cancel != nil {
		st.cancel()
	}
	st.gen++
	ctx, cancel := context.WithCancel(w.Ctx)
	st.cancel = cancel
	w.markWSConn(platform)
	return ctx, st.gen
}

// currentGen 读这家当前是第几代连接。
func (w *watch) currentGen(platform string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.conn[platform]
	if st == nil {
		return 0
	}
	return st.gen
}

// reconnect 关掉这家当前连接，让外层重新订阅。
func (w *watch) reconnect(platform string) {
	w.mu.Lock()
	st := w.conn[platform]
	if st != nil && st.cancel != nil {
		st.cancel()
	}
	w.mu.Unlock()
}

// emit 把事件放进队列。队列满了就丢，不堵住读包。
func (w *watch) emit(e event) error {
	select {
	case <-w.Ctx.Done():
		return w.Ctx.Err()
	case w.ev <- e:
		return nil
	default:
		return errBusy
	}
}

// top 只留前 n 档。
func top(ls []book.Level, n int) []book.Level {
	if len(ls) > n {
		return ls[:n]
	}
	return ls
}

func (w *watch) outcomeIDOf(platform, id string) (uint, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return 0, false
	}
	var outcomeIndex int
	var ok bool
	switch strings.ToUpper(strings.TrimSpace(platform)) {
	case appcommon.PlatformPolymarket:
		outcomeIndex, ok = w.ByToken[id]
	case appcommon.PlatformKalshi:
		outcomeIndex, ok = w.ByTicker[id]
	case appcommon.PlatformPredict:
		outcomeIndex, ok = w.ByPredict[id]
	case appcommon.PlatformSxbet:
		outcomeIndex, ok = w.BySxbet[id]
	default:
		return 0, false
	}
	if !ok || outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) {
		return 0, false
	}
	return w.Outcomes[outcomeIndex].ID, true
}

// sleepCtx 等待一段时间。上下文取消时提前返回。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// bookRow 把内存盘口收成一行待落库的订单簿。
func bookRow(m *persistententity.MarketOutcome, fx *persistententity.Market, bids, asks []book.Level, tokenID string) *persistententity.OrderBook {
	if m == nil {
		return nil
	}
	addr := ""
	if m.MarketAddress != nil {
		addr = strings.TrimSpace(*m.MarketAddress)
	}
	row := &persistententity.OrderBook{
		Platform:                strings.ToUpper(strings.TrimSpace(m.Platform)),
		MarketRowID:             m.MarketRowID,
		PlatformMarketID:        strings.TrimSpace(m.PlatformMarketID),
		MarketURL:               strings.TrimSpace(m.MarketURL),
		PlatformMarketOutcomeID: strings.TrimSpace(m.PlatformMarketOutcomeID),
		MarketAddress:           addr,
		TokenID:                 tokenID,
		OrderBookBids:           levelsJSON(bids),
		OrderBookAsks:           levelsJSON(asks),
	}
	if m.SelectionID != nil {
		row.SelectionID = m.SelectionID
	}
	obcommon.EnrichOrderBookFromOutcome(row, m, fx, tokenID)
	return row
}

func (w *watch) fixtureForOutcome(oc *persistententity.MarketOutcome) *persistententity.Market {
	if w == nil || oc == nil || oc.MarketRowID == 0 {
		return nil
	}
	if m, ok := w.MarketsByRowID[oc.MarketRowID]; ok {
		return &m
	}
	return nil
}

// levelsJSON 把档位收成价、量的 JSON。
func levelsJSON(ls []book.Level) string {
	rows := make([][]string, 0, len(ls))
	for _, lv := range ls {
		rows = append(rows, []string{formatNum(lv.Price), formatNum(lv.Size)})
	}
	b, err := json.Marshal(rows)
	if err != nil || len(b) == 0 {
		return "[]"
	}
	return string(b)
}

// formatNum 把浮点收成不带多余小数的字符串。
func formatNum(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
