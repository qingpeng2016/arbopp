package makerarb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap/zapcore"
)

func TestMain(m *testing.M) {
	dir, _ := os.MkdirTemp("", "maker_arb_test_log_*")
	logger.NewLogger("maker_arb_test", dir, zapcore.ErrorLevel)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// --- Mocks ---

type mockSXClient struct {
	mu                   sync.Mutex
	placed               []httpentity.SxbetPlaceOrderReq
	cancelledIDs         []string
	cancelAllCalls       int
	heartbeats           []int
	nextOrderSeq         int
	forcePostReject      bool
	forceCancelErr       error
	rejectCancel         bool
	activeAfterCancelAll []httpentity.SxbetOrderView
	onPlaceHook          func(req httpentity.SxbetPlaceOrderReq)
}

func (m *mockSXClient) PlaceGTCOrder(_ context.Context, _ httpentity.SxbetAccount, req httpentity.SxbetPlaceOrderReq) (*httprepo.SxbetPlaceOrderResult, error) {
	m.mu.Lock()
	hook := m.onPlaceHook
	m.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.placed = append(m.placed, req)
	m.nextOrderSeq++
	oid := fmt.Sprintf("0xsx_ord_%d", m.nextOrderSeq)
	if m.forcePostReject {
		return &httprepo.SxbetPlaceOrderResult{OrderID: oid, Status: "SUBMITTED", State: "INACTIVE", RawError: "POST_ONLY_WOULD_CROSS"}, nil
	}
	return &httprepo.SxbetPlaceOrderResult{OrderID: oid, Status: "SUBMITTED", State: "ACTIVE"}, nil
}

func (m *mockSXClient) CancelOrdersByID(_ context.Context, _ httpentity.SxbetAccount, orderIDs []string) (*httpentity.SxbetCancelOrdersData, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.forceCancelErr != nil {
		return nil, m.forceCancelErr
	}
	m.cancelledIDs = append(m.cancelledIDs, orderIDs...)
	out := &httpentity.SxbetCancelOrdersData{}
	for _, id := range orderIDs {
		if m.rejectCancel {
			out.NotCancelled = append(out.NotCancelled, struct {
				OrderID string `json:"orderId"`
				Reason  string `json:"reason"`
			}{OrderID: id, Reason: "still_active"})
			continue
		}
		out.Cancelled = append(out.Cancelled, struct {
			OrderID   string `json:"orderId"`
			CommandID string `json:"commandId"`
		}{OrderID: id, CommandID: "cmd"})
	}
	return out, nil
}

func (m *mockSXClient) CancelAllOrders(_ context.Context, _ httpentity.SxbetAccount) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelAllCalls++
	return nil
}

func (m *mockSXClient) GetActiveOrders(_ context.Context, _ httpentity.SxbetAccount, _ string) ([]httpentity.SxbetOrderView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]httpentity.SxbetOrderView(nil), m.activeAfterCancelAll...), nil
}

func (m *mockSXClient) SendHeartbeat(_ context.Context, _ httpentity.SxbetAccount, timeoutSeconds int) (*httpentity.SxbetHeartbeatData, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.heartbeats = append(m.heartbeats, timeoutSeconds)
	return &httpentity.SxbetHeartbeatData{TimeoutSeconds: timeoutSeconds}, nil
}

func (m *mockSXClient) GetUserFees(_ context.Context, _ httpentity.SxbetAccount) (*httpentity.SxbetUserFees, error) {
	return &httpentity.SxbetUserFees{}, nil
}

type mockPolyCall struct {
	tokenID    string
	limitPrice float64
	shares     float64
	negRisk    bool
}

type mockPolyClient struct {
	mu      sync.Mutex
	calls   []mockPolyCall
	handler func(callIdx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error)
}

func (m *mockPolyClient) PlaceBuyFAK(_ context.Context, _ httpentity.PolymarketAccount, tokenID string, limitPrice, shares float64, negRisk bool) (string, float64, float64, error) {
	m.mu.Lock()
	idx := len(m.calls)
	m.calls = append(m.calls, mockPolyCall{tokenID: tokenID, limitPrice: limitPrice, shares: shares, negRisk: negRisk})
	h := m.handler
	m.mu.Unlock()
	if h != nil {
		return h(idx, tokenID, limitPrice, shares)
	}
	return fmt.Sprintf("poly_ord_%d", idx+1), shares, limitPrice, nil
}

type mockRecorder struct {
	mu   sync.Mutex
	rows []*persistententity.ArbBinaryOrder
}

func (m *mockRecorder) RecordOrders(_ context.Context, rows []*persistententity.ArbBinaryOrder) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = append(m.rows, rows...)
	return nil
}

func sampleLiveCreds() AccountCreds {
	return AccountCreds{
		SX:     httpentity.SxbetAccount{APIKey: "sxk", PrivateKey: "pk", EOAAddress: "0x1", ProxyAddress: "0x2"},
		SXOK:   true,
		Poly:   httpentity.PolymarketAccount{APIKey: "pk", APISecret: "ps", APIPassphrase: "pp", PrivateKey: "priv", ProxyAddress: "0x3"},
		PolyOK: true,
	}
}

func samplePair(now time.Time, live bool) QuotePair {
	start := now.Add(30 * time.Minute)
	if live {
		start = now.Add(-15 * time.Minute)
	}
	return QuotePair{
		MapKey:          "v1|NBA|nba-lal-bos-2026-12-04",
		Category:        "Sports",
		SubCategory:     "Basketball",
		EventStartTime:  start,
		HasEventStart:   true,
		SXMarketHash:    "0xsx_lal",
		PolyConditionID: "0xpoly_lal",
		PolyYesTokenID:  "poly_yes_lal",
		PolyNoTokenID:   "poly_no_bos",
		PolyNegRisk:     false,
		PolyDelaySec:    0,
	}
}

// 场景 1 + 2：正常挂单 → 成交 → Poly 秒对冲锁利润 + 重复 FillID 幂等去重
func TestEngineLivePlaceFillHedgeAndIdempotency(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.MaxOrderCount = 10
	cfg.MaxQuoteShares = 10.0

	sx := &mockSXClient{}
	poly := &mockPolyClient{
		handler: func(idx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error) {
			// 实盘按当前 Poly 卖一 0.44 成交
			return "poly_ok_1", shares, 0.44, nil
		},
	}
	rec := &mockRecorder{}
	eng := NewEngine(sx, NewHedger(poly, rec), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	// 1. 推送健康的 Poly NO 盘口（凯尔特人卖一 0.44，深度 500 份）-> 自动挂出 SX YES 买单（湖人）
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)

	q, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatalf("expected active SX quote placed")
	}
	if len(sx.placed) != 1 || !sx.placed[0].PostOnly {
		t.Fatalf("expected 1 postOnly GTC order, got %+v", sx.placed)
	}
	// 滚球 margin=0.035, polyEff=0.45732 -> maxSx=0.50768 -> floor(0.0025)=0.5075
	if math.Abs(q.Price-0.5075) > 1e-6 {
		t.Fatalf("quote price=%.4f want 0.5075", q.Price)
	}

	// 2. SX 私有 WS 推送 Maker 成交（MATCHED）：19.7044 份 @ 0.5075，本金 $10
	fill := SXFillEvent{
		FillID:              "fill-001",
		OrderID:             q.OrderID,
		MarketHash:          "0xsx_lal",
		IsBettingOutcomeOne: true,
		IsMaker:             true,
		Status:              "MATCHED",
		StakeUSDC:           10.0,
		FillOdds:            0.5075,
		NetShares:           10.0 / 0.5075,
		AvgPrice:            0.5075,
		ReceivedAt:          now.Add(1 * time.Second),
	}
	res := eng.OnSXFill(ctx, fill)
	if !res.FullyHedged || res.Failed || res.LockedPnLUSDC <= 0 {
		t.Fatalf("expected profitable full hedge, got %+v", res)
	}
	if len(poly.calls) != 1 || poly.calls[0].tokenID != "poly_no_bos" {
		t.Fatalf("expected 1 poly hedge on poly_no_bos, got %+v", poly.calls)
	}
	if len(rec.rows) != 2 || rec.rows[0].IsSim != 0 || rec.rows[1].IsSim != 0 ||
		rec.rows[0].StrategyMode != persistententity.StrategyModeMakerArb ||
		rec.rows[0].StrategyType != persistententity.StrategyTypeBinaryYesNo {
		t.Fatalf("expected 2 live orders recorded with MAKER_ARB/BINARY_YES_NO, got %+v", rec.rows)
	}

	// 3. 同一笔 fill 随后收到 LOCKED 推送 -> 幂等去重，绝不重复对冲！
	fillLocked := fill
	fillLocked.Status = "LOCKED"
	res2 := eng.OnSXFill(ctx, fillLocked)
	if !res2.Duplicate || len(poly.calls) != 1 {
		t.Fatalf("expected duplicate ignored, got res=%+v calls=%d", res2, len(poly.calls))
	}
	if st := eng.Stat(); st.RealOrderCount != 1 {
		t.Fatalf("expected RealOrderCount=1, got %+v", st)
	}
}

// 场景 3 + 4：非对称免费改价 + 突发进球盘口拉宽急撤躲毒流
func TestEngineDangerRepriceAndGoalPull(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.SafeRepriceCooldownMs = 3000
	cfg.LiveJumpThreshold = 0.10 // 本用例测危险方向正常改价，不触发 3% 跳价熔断

	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	// 初始挂单
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	q1, _ := eng.ActiveQuoteFor("0xsx_lal", true)

	// 200ms 后 Poly 缓慢涨价（危险方向）：立刻撤旧单 + 挂更低价，不等冷却！
	t1 := now.Add(200 * time.Millisecond)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.47, BestBidSz: 500, BestAsk: 0.48, BestAskSz: 500, UpdatedAt: t1,
	}, t1)
	q2, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok || q2.Price >= q1.Price {
		t.Fatalf("expected lower repriced quote, old=%.4f new=%+v", q1.Price, q2)
	}
	if len(sx.cancelledIDs) != 1 || sx.cancelledIDs[0] != q1.OrderID {
		t.Fatalf("expected old quote %s cancelled before replace, got %+v", q1.OrderID, sx.cancelledIDs)
	}

	// 100ms 后突发进球：Poly 盘口瞬间拉宽到 0.20 / 0.80 -> 立刻急撤，场上不再留挂单！
	t2 := t1.Add(100 * time.Millisecond)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.20, BestBidSz: 500, BestAsk: 0.80, BestAskSz: 500, UpdatedAt: t2,
	}, t2)
	if _, stillActive := eng.ActiveQuoteFor("0xsx_lal", true); stillActive {
		t.Fatalf("expected quote cancelled immediately on wide spread (goal)")
	}
	if len(sx.cancelledIDs) != 2 || sx.cancelledIDs[1] != q2.OrderID {
		t.Fatalf("expected %s cancelled on goal, got %+v", q2.OrderID, sx.cancelledIDs)
	}
}

// 场景 5 + 6：部分成交 + Poly FAK 二次追价强平兜底
func TestEnginePartialFillAndRetryChaseHedge(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false

	sx := &mockSXClient{}
	poly := &mockPolyClient{
		handler: func(idx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error) {
			if idx == 0 {
				// 第一次只吃到 60%
				return "p1", shares * 0.6, 0.44, nil
			}
			// 第二次追价把剩余 40% 吃满（略微滑点到 0.46）
			return "p2", shares, 0.46, nil
		},
	}
	eng := NewEngine(sx, NewHedger(poly, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)

	// 部分成交 10 份
	res := eng.OnSXFill(ctx, SXFillEvent{
		FillID: "partial-1", OrderID: "0xsx_ord_1", MarketHash: "0xsx_lal",
		IsBettingOutcomeOne: true, IsMaker: true, Status: "MATCHED",
		StakeUSDC: 5.0, FillOdds: 0.50, NetShares: 10.0, AvgPrice: 0.50, ReceivedAt: now,
	})
	if !res.FullyHedged || len(poly.calls) != 2 {
		t.Fatalf("expected 2-step chase to fully hedge, res=%+v calls=%d", res, len(poly.calls))
	}
	if math.Abs(res.PolyShares-10.0) > 1e-6 {
		t.Fatalf("expected total poly shares 10.0, got %.4f", res.PolyShares)
	}
}

// 场景 7：连续对冲失败触发全局熔断 + 自动 CancelAllOrders + 拒绝新挂单
func TestEngineGlobalCircuitBreakerOnConsecutiveHedgeFails(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.MaxConsecutiveHedgeFail = 2

	sx := &mockSXClient{}
	poly := &mockPolyClient{
		handler: func(idx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error) {
			return "", 0, 0, errors.New("poly 502 error")
		},
	}
	eng := NewEngine(sx, NewHedger(poly, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)

	// 第 1 次失败：不触发全局熔断，仅单场冷却
	r1 := eng.OnSXFill(ctx, SXFillEvent{
		FillID: "f-fail-1", OrderID: "o1", MarketHash: "0xsx_lal",
		IsBettingOutcomeOne: true, IsMaker: true, Status: "MATCHED",
		StakeUSDC: 5, NetShares: 10, AvgPrice: 0.5, ReceivedAt: now,
	})
	if !r1.Failed || eng.Stat().GlobalTripped {
		t.Fatalf("first fail should not trip global breaker: r1=%+v stat=%+v", r1, eng.Stat())
	}

	// 第 2 次连续失败：立刻触发全局熔断 + CancelAllOrders
	r2 := eng.OnSXFill(ctx, SXFillEvent{
		FillID: "f-fail-2", OrderID: "o2", MarketHash: "0xsx_lal",
		IsBettingOutcomeOne: true, IsMaker: true, Status: "MATCHED",
		StakeUSDC: 5, NetShares: 10, AvgPrice: 0.5, ReceivedAt: now.Add(time.Second),
	})
	st := eng.Stat()
	if !r2.Failed || !st.GlobalTripped || sx.cancelAllCalls == 0 {
		t.Fatalf("second fail must trip global breaker & cancel all: stat=%+v cancelAll=%d", st, sx.cancelAllCalls)
	}

	// 熔断状态下盘口更新不会再挂新单
	placedBefore := len(sx.placed)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now.Add(5 * time.Minute),
	}, now.Add(5*time.Minute))
	if len(sx.placed) != placedBefore {
		t.Fatalf("should not place new orders while globally tripped")
	}
}

// 场景 8：max_order_count 实盘下单次数上限保护（与 strategy_entry 同语义）
func TestEngineMaxOrderCountStopsLiveQuoting(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.MaxOrderCount = 2

	sx := &mockSXClient{}
	poly := &mockPolyClient{
		handler: func(idx int, tokenID string, limitPrice, shares float64) (string, float64, float64, error) {
			if idx >= 1 {
				sx.mu.Lock()
				cancelled := sx.cancelAllCalls
				sx.mu.Unlock()
				if cancelled == 0 {
					t.Errorf("cap must cancel SX quotes before the hedge that reaches max_order_count")
				}
			}
			return fmt.Sprintf("p_%d", idx), shares, 0.44, nil
		},
	}
	eng := NewEngine(sx, NewHedger(poly, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)

	// 成交 2 笔到达 max_order_count=2
	for i := 1; i <= 2; i++ {
		eng.OnSXFill(ctx, SXFillEvent{
			FillID: fmt.Sprintf("cap-%d", i), OrderID: "o1", MarketHash: "0xsx_lal",
			IsBettingOutcomeOne: true, IsMaker: true, Status: "MATCHED",
			StakeUSDC: 5, NetShares: 10, AvgPrice: 0.5, ReceivedAt: now,
		})
	}
	st := eng.Stat()
	if sx.cancelAllCalls == 0 || st.ActiveQuotes != 0 || !st.GlobalTripped || st.GlobalTripReason != "max_order_count_reached" {
		t.Fatalf("reaching max_order_count must pause and cancel all active quotes: cancelAll=%d stat=%+v", sx.cancelAllCalls, st)
	}

	// 达限后再来健康盘口也不应发实盘挂单
	placedBefore := len(sx.placed)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now.Add(time.Second),
	}, now.Add(time.Second))
	if len(sx.placed) != placedBefore {
		t.Fatalf("should not place live quote after max_order_count reached")
	}
}

// 场景 9：模拟盘（strategy_sim_orders_enabled = 1）全流程零实盘调用 + 落库 is_sim=1
func TestEngineSimulationModeFullLoop(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = true
	cfg.MaxOrderCount = 1 // 模拟盘不应消耗实盘配额

	sx := &mockSXClient{}
	poly := &mockPolyClient{}
	rec := &mockRecorder{}
	eng := NewEngine(sx, NewHedger(poly, rec), cfg)
	// 故意不设实盘凭据，验证模拟盘也能独立完整运行
	eng.SetPairs(ctx, []QuotePair{samplePair(now, false)})

	// 推送双边 Poly 盘口 -> 同时挂出左摊位（BuyYes）与右摊位（BuyNo）
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_yes_lal", BestBid: 0.56, BestBidSz: 500, BestAsk: 0.57, BestAskSz: 500, UpdatedAt: now,
	}, now)

	if eng.Stat().ActiveQuotes != 2 {
		t.Fatalf("expected 2-sided sim quotes, got %d", eng.Stat().ActiveQuotes)
	}
	if len(sx.placed) != 0 || len(poly.calls) != 0 {
		t.Fatalf("sim mode must NEVER hit real exchanges")
	}

	// 模拟左摊位全额成交 -> 自动走模拟对冲 + 落库 is_sim=1
	out, err := eng.SimulateFill(ctx, "0xsx_lal", true, 0, now.Add(time.Second))
	if err != nil {
		t.Fatalf("SimulateFill err: %v", err)
	}
	if !out.SimOrder || !out.FullyHedged || out.LockedPnLUSDC <= 0 {
		t.Fatalf("unexpected sim hedge outcome: %+v", out)
	}
	if len(rec.rows) != 2 || rec.rows[0].IsSim != 1 || rec.rows[1].IsSim != 1 {
		t.Fatalf("expected 2 sim order rows (is_sim=1), got %+v", rec.rows)
	}
	if st := eng.Stat(); st.SimOrderCount != 1 || st.RealOrderCount != 0 {
		t.Fatalf("expected SimOrderCount=1 RealOrderCount=0, got %+v", st)
	}
}

// 场景 10 + 11：WS 超时 Watchdog、MARKET_HALTED 封盘冷却、POST_ONLY_WOULD_CROSS、赛前/滚球开关、敞口上限与 Shutdown
func TestEngineWatchdogHaltPostOnlyAndShutdown(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.PolyStaleMs = 1500
	cfg.MaxMarketExposureUSDC = 12.0

	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	// 1. POST_ONLY_WOULD_CROSS 拒单不记入活跃挂单
	sx.forcePostReject = true
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if eng.Stat().ActiveQuotes != 0 {
		t.Fatalf("POST_ONLY_WOULD_CROSS must not keep active quote")
	}
	sx.forcePostReject = false

	// 2. 正常挂单后盘口安静 2s：不撤，继续挂着
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("expected 1 active quote")
	}
	eng.TickWatchdog(ctx, now.Add(2*time.Second))
	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("quiet book must keep resting quote")
	}

	// 3. 重新挂单后收到 MARKET_HALTED -> 自动清理并进入冷却
	t3 := now.Add(3 * time.Second)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: t3,
	}, t3)
	q, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatalf("expected re-placed quote")
	}
	eng.OnSXOrderUpdate(ctx, SXOrderEvent{
		OrderID: q.OrderID, MarketHash: "0xsx_lal", Status: "INACTIVE", InactiveReason: "MARKET_HALTED",
	}, t3)
	if eng.Stat().ActiveQuotes != 0 {
		t.Fatalf("MARKET_HALTED must clear active quote")
	}
	// 冷却期内即使再来盘口也不重挂
	placedCount := len(sx.placed)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: t3.Add(5 * time.Second),
	}, t3.Add(5*time.Second))
	if len(sx.placed) != placedCount {
		t.Fatalf("should stay in cooldown after MARKET_HALTED")
	}

	// 4. 优雅 Shutdown -> 全撤 + 关闭 Heartbeat(0)
	eng.Shutdown(ctx)
	if sx.cancelAllCalls == 0 || len(sx.heartbeats) == 0 || sx.heartbeats[len(sx.heartbeats)-1] != 0 {
		t.Fatalf("Shutdown must cancel all & disarm heartbeat(0): cancelAll=%d hb=%+v", sx.cancelAllCalls, sx.heartbeats)
	}
}

// 安静盘口继续挂着；PONG/其它消息刷新连接后也不撤。连接真的没消息超过下限才撤。
func TestQuietBookRestsUntilFeedDown(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.PolyStaleMs = 1500

	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("expected 1 active quote")
	}

	eng.TickWatchdog(ctx, now.Add(2*time.Second))
	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("quiet book must keep resting quote")
	}

	eng.TouchPolyFeed([]string{"poly_no_bos"}, now.Add(25*time.Second))
	eng.TickWatchdog(ctx, now.Add(50*time.Second))
	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("feed touch must keep quote resting")
	}

	eng.TickWatchdog(ctx, now.Add(50*time.Second+polyFeedDownMin+time.Second))
	if eng.Stat().ActiveQuotes != 0 {
		t.Fatalf("watchdog must cancel when poly feed is down")
	}
}

// 场景 12：高并发盘口轰炸同一摊位 + 慢速网络下单 -> 严禁并发双挂单，且最终收敛到最新价格
func TestEngineConcurrentBookUpdatesNoDoubleQuote(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.LiveTargetMargin = 0.035
	cfg.LiveJumpThreshold = 0.10 // 本用例测并发盘口最终收敛到 0.48，不触发 3% 跳价熔断

	sx := &mockSXClient{
		onPlaceHook: func(httpentity.SxbetPlaceOrderReq) {
			time.Sleep(15 * time.Millisecond)
		},
	}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	var wg sync.WaitGroup
	// 30 个并发协程猛推同一个 token 的盘口（从 0.44 逐步上移到 0.48，模拟危险方向连续跳价）
	for i := 0; i < 30; i++ {
		wg.Add(1)
		ask := 0.44
		if i == 29 {
			ask = 0.48
		}
		go func(a float64) {
			defer wg.Done()
			eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
				TokenID: "poly_no_bos", BestBid: a - 0.01, BestBidSz: 500, BestAsk: a, BestAskSz: 500, UpdatedAt: now,
			}, now)
		}(ask)
	}
	wg.Wait()

	// 再发一次确定的终态盘口确保收敛到 0.48
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.47, BestBidSz: 500, BestAsk: 0.48, BestAskSz: 500, UpdatedAt: now,
	}, now)

	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("expected exactly 1 active quote after concurrent flood, got %d", eng.Stat().ActiveQuotes)
	}
	sx.mu.Lock()
	placedN := len(sx.placed)
	cancelledN := len(sx.cancelledIDs)
	sx.mu.Unlock()
	// 所有之前挂的单，除了当前留在簿上的唯一 1 笔，其余必须全部被撤掉（零孤儿挂单！）
	if placedN-cancelledN != 1 {
		t.Fatalf("orphan order leak detected! placed=%d cancelled=%d (diff must be 1)", placedN, cancelledN)
	}
	q, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok || math.Abs(q.Price-0.4675) > 1e-6 {
		t.Fatalf("expected final converged price 0.4675 for ask=0.48, got %+v", q)
	}
}

// 场景 13：下单网络 I/O 途中发生 Shutdown/CancelAllActive -> 迟到落簿单立刻自动撤掉，绝不留孤儿单
func TestEngineCancelAllWhilePlaceInFlightAbortsOrphan(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false

	entered := make(chan struct{})
	release := make(chan struct{})
	sx := &mockSXClient{
		onPlaceHook: func(httpentity.SxbetPlaceOrderReq) {
			close(entered)
			<-release
		},
	}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	done := make(chan struct{})
	go func() {
		eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
			TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
		}, now)
		close(done)
	}()

	<-entered
	// 正在发单途中运维紧急停机（或关闭 enabled）
	eng.CancelAllActive(ctx, "emergency_stop")
	close(release)
	<-done

	if eng.Stat().ActiveQuotes != 0 {
		t.Fatalf("expected 0 active quotes after in-flight cancel, got %d", eng.Stat().ActiveQuotes)
	}
	sx.mu.Lock()
	defer sx.mu.Unlock()
	if len(sx.placed) != 1 || len(sx.cancelledIDs) != 1 || sx.cancelledIDs[0] != "0xsx_ord_1" {
		t.Fatalf("late in-flight order must be immediately cancelled! placed=%d cancelled=%+v", len(sx.placed), sx.cancelledIDs)
	}
}

// 场景 14：热切换模拟盘/实盘模式 -> 立刻撤光原模式全部挂单
func TestEngineHotSwitchSimAndLiveCancelsAll(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("expected 1 live quote")
	}

	// 热切到模拟盘 -> 必须立刻触发 CancelAllOrders 清光交易所实盘单
	simCfg := cfg
	simCfg.SimOrdersEnabled = true
	eng.UpdateConfig(ctx, simCfg)
	if eng.Stat().ActiveQuotes != 0 || sx.cancelAllCalls != 1 {
		t.Fatalf("switching live->sim must cancel all live orders: active=%d cancelAll=%d", eng.Stat().ActiveQuotes, sx.cancelAllCalls)
	}

	// 模拟盘下挂出虚拟单，再热切回实盘 -> 必须清光虚拟单
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("expected 1 sim quote")
	}
	eng.UpdateConfig(ctx, cfg)
	if eng.Stat().ActiveQuotes != 0 {
		t.Fatalf("switching sim->live must clear sim quotes")
	}
}

// 场景 15：场次刚被移出监控但撤单途中已被吃掉 -> 通过 knownPairsByHash 依然 100% 完成对冲！
func TestEngineFillAfterPairRemovedStillHedges(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	sx := &mockSXClient{}
	poly := &mockPolyClient{}
	rec := &mockRecorder{}
	eng := NewEngine(sx, NewHedger(poly, rec), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	q, _ := eng.ActiveQuoteFor("0xsx_lal", true)

	// 场次刷新被移出 pairsByHash
	eng.SetPairs(ctx, nil)
	if eng.Stat().ActiveQuotes != 0 {
		t.Fatalf("pair removal should cancel active quote")
	}

	// 撤单途中旧单已被吃掉，推来成交事件 -> 绝不能拒绝对冲！
	out := eng.OnSXFill(ctx, SXFillEvent{
		FillID:              "late-fill-after-remove",
		OrderID:             q.OrderID,
		MarketHash:          "0xsx_lal",
		IsBettingOutcomeOne: true,
		IsMaker:             true,
		Status:              "MATCHED",
		StakeUSDC:           5.0,
		FillOdds:            0.50,
		NetShares:           10.0,
		AvgPrice:            0.50,
		ReceivedAt:          now,
	})
	if !out.FullyHedged || len(poly.calls) != 1 || len(rec.rows) != 2 {
		t.Fatalf("late fill after pair removal MUST still hedge! out=%+v polyCalls=%d rows=%d", out, len(poly.calls), len(rec.rows))
	}
}

// 场景 16：部分成交 ACTIVE 订单推送同步剩余挂单量
func TestEnginePartialOrderUpdateSyncsRemainingSize(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	q, _ := eng.ActiveQuoteFor("0xsx_lal", true)

	eng.OnSXOrderUpdate(ctx, SXOrderEvent{
		OrderID:       q.OrderID,
		MarketHash:    "0xsx_lal",
		Status:        "ACTIVE",
		TotalBetUSDC:  10.0,
		RemainingUSDC: 4.0,
	}, now)

	updated, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok || math.Abs(updated.StakeUSDC-4.0) > 1e-6 || math.Abs(updated.Shares-(4.0/updated.Price)) > 1e-4 {
		t.Fatalf("expected remaining stake=4.0 synced, got %+v", updated)
	}
}

// 场景 17：实盘对账（清理孤儿挂单 + 补偿漏推成交 + 已对冲过不重复补单）
func TestEngineReconcileExchangeOrdersOrphansAndMissingFills(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	sx := &mockSXClient{}
	poly := &mockPolyClient{}
	rec := &mockRecorder{}
	hedger := NewHedger(poly, rec)
	eng := NewEngine(sx, hedger, cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	// 挂出左右双边单：0xsx_ord_1 (BuyYes=true) 与 0xsx_ord_2 (BuyYes=false)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_yes_lal", BestBid: 0.56, BestBidSz: 500, BestAsk: 0.57, BestAskSz: 500, UpdatedAt: now,
	}, now)
	q1, _ := eng.ActiveQuoteFor("0xsx_lal", true)
	q2, _ := eng.ActiveQuoteFor("0xsx_lal", false)

	// 假设 q1 通过私有 WS 已经正常成交并对冲过 10 份，只是 INACTIVE 事件还没到
	eng.OnSXFill(ctx, SXFillEvent{
		FillID: "ws-fill-q1", OrderID: q1.OrderID, MarketHash: "0xsx_lal",
		IsBettingOutcomeOne: true, IsMaker: true, Status: "MATCHED",
		StakeUSDC: 5.0, NetShares: 10.0, AvgPrice: 0.50, ReceivedAt: now,
	})

	// 此时交易所返回：q1 和 q2 都已不在活跃单中，反而多了一笔本地不知道的孤儿单 "0xorphan_999"
	orphans, missing := eng.ReconcileExchangeOrders(ctx, []httpentity.SxbetOrderView{
		{ID: "0xorphan_999", MarketHash: "0xsx_lal", Status: "ACTIVE"},
	}, func(_ context.Context, q *ActiveQuote) []SXFillEvent {
		// 模拟交易所 REST GetFillsByOrderID：q1 总成交 10 份（已对冲过 10 份，delta=0），q2 漏推了 8 份（delta=8）
		total := 10.0
		if q.OrderID == q2.OrderID {
			total = 8.0
		}
		delta := total - hedger.HedgedSharesForOrder(q.OrderID)
		if delta <= 0.01 {
			return nil
		}
		return []SXFillEvent{{
			FillID: "reconcile:" + q.OrderID, OrderID: q.OrderID, MarketHash: q.MarketHash,
			IsBettingOutcomeOne: q.BuyYes, IsMaker: true, Status: "MATCHED",
			StakeUSDC: delta * q.Price, NetShares: delta, AvgPrice: q.Price, ReceivedAt: now,
		}}
	})

	if orphans != 1 || missing != 2 {
		t.Fatalf("expected orphans=1 missing=2, got orphans=%d missing=%d", orphans, missing)
	}
	sx.mu.Lock()
	cancelled := append([]string(nil), sx.cancelledIDs...)
	sx.mu.Unlock()
	foundOrphan := false
	for _, id := range cancelled {
		if id == "0xorphan_999" {
			foundOrphan = true
		}
	}
	if !foundOrphan || len(cancelled) != 3 {
		t.Fatalf("missing local orders must be cancelled together with the orphan, got %+v", cancelled)
	}
	// Poly 总共只应被调用 2 次（q1 一次 + q2 补对冲一次），绝不能对 q1 双重对冲！
	if len(poly.calls) != 2 {
		t.Fatalf("expected exactly 2 poly hedge calls (no double hedge on q1), got %d", len(poly.calls))
	}
}

// 名单没带回本地挂单时，必须先撤交易所上的那张，撤不掉就不能再挂第二张。
func TestReconcileMissingOrderCancelledBeforeNewPlace(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})
	book := PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}
	eng.OnPolyBookUpdate(ctx, book, now)
	q, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatal("expected first quote")
	}

	sx.forceCancelErr = errors.New("sx cancel down")
	if _, missing := eng.ReconcileExchangeOrders(ctx, nil, nil); missing != 0 || eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("failed cancel must keep the local quote, missing/active=%d/%d", missing, eng.Stat().ActiveQuotes)
	}
	eng.OnPolyBookUpdate(ctx, book, now.Add(time.Second))
	sx.mu.Lock()
	placedWhileCancelDown := len(sx.placed)
	sx.mu.Unlock()
	if placedWhileCancelDown != 1 {
		t.Fatalf("must not stack a second order while the first is still up, placed=%d", placedWhileCancelDown)
	}

	sx.forceCancelErr = nil
	if _, missing := eng.ReconcileExchangeOrders(ctx, nil, nil); missing != 1 || eng.Stat().ActiveQuotes != 0 {
		t.Fatalf("successful cancel of a missing order should drop it, missing/active=%d/%d", missing, eng.Stat().ActiveQuotes)
	}
	sx.mu.Lock()
	cancelled := append([]string(nil), sx.cancelledIDs...)
	sx.mu.Unlock()
	found := false
	for _, id := range cancelled {
		if id == q.OrderID {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing order %s must be cancelled, got %+v", q.OrderID, cancelled)
	}
	eng.OnPolyBookUpdate(ctx, book, now.Add(2*time.Second))
	if eng.Stat().ActiveQuotes != 1 {
		t.Fatalf("after the old order is cancelled, one new quote is allowed")
	}
	sx.mu.Lock()
	placed := len(sx.placed)
	sx.mu.Unlock()
	if placed != 2 {
		t.Fatalf("expected exactly one replacement, placed=%d", placed)
	}
}

// 场景 18：模拟盘公共盘口触发自动撮合 + Poly tick 对齐与 FAK 400 错误单号解析
func TestEngineSimModePublicBookAutoFillAndPolyHelpers(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = true
	cfg.LiveTargetMargin = 0.035

	rec := &mockRecorder{}
	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, rec), cfg)
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	q, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatalf("expected active sim quote")
	}

	// SX 公共卖一高于我方买价 -> 不触发模拟成交
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", q.Price+0.02, 50, 0.90, 50, now)
	if eng.Stat().SimOrderCount != 0 {
		t.Fatalf("should NOT fill when SX bestAsk > quote price")
	}

	// SX 公共卖一跌穿我方买价 -> 自动触发模拟成交 + 写库 is_sim=1
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", q.Price, 50, 0.90, 50, now)
	if eng.Stat().SimOrderCount != 1 || len(rec.rows) != 2 || rec.rows[0].IsSim != 1 {
		t.Fatalf("expected auto sim fill on cross: stat=%+v rows=%d", eng.Stat(), len(rec.rows))
	}

	// 验证 Poly tick 对齐与错误体单号解析
	if got := alignPolyBuyPrice(0.4725); math.Abs(got-0.48) > 1e-9 {
		t.Fatalf("alignPolyBuyPrice(0.4725) = %v, want 0.48", got)
	}
	if got := alignPolyBuyPrice(0.47); math.Abs(got-0.47) > 1e-9 {
		t.Fatalf("alignPolyBuyPrice(0.47) = %v, want 0.47", got)
	}
	if got := alignPolyBuyPrice(0.999); math.Abs(got-0.99) > 1e-9 {
		t.Fatalf("alignPolyBuyPrice(0.999) = %v, want 0.99", got)
	}
	if got := alignPolySize(19.704433); math.Abs(got-19.70) > 1e-9 {
		t.Fatalf("alignPolySize(19.704433) = %v, want 19.70", got)
	}
	if oid := extractPolyOrderIDFromErr(`http 400: {"error":"no match","orderID":"0xpoly_abc123"}`); oid != "0xpoly_abc123" {
		t.Fatalf("extractPolyOrderIDFromErr = %q, want 0xpoly_abc123", oid)
	}
}

// 场景 18B（仅模拟盘增强）：
// 1. 场景 4：SX 公共盘口对手卖一深度 < 我方模拟挂单量 -> 触发部分成交并保留残余挂单（1s 内防重复切单）；
// 2. 场景 5：滚球 1s 延迟窗口内 Poly 卖一跳涨穿破滑点上限 -> 首次 FAK 吃空 -> 二次追单高价止损亏损并触发单场冷却；
// 3. 实盘模式下 OnSXPublicBookUpdate 彻底空操作，绝不影响实盘。
func TestEngineSimEnhancedPartialFillAndLiveDelaySlippageLoss(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = true
	cfg.MaxQuoteShares = 20
	cfg.MinQuoteShares = 5
	cfg.LiveTargetMargin = 0.035
	cfg.LiveMaxPolyDelaySec = 1 // 本用例专门验证 1 秒滚球延迟模拟对冲
	cfg.HedgeMaxSlippage = 0.03
	cfg.HedgeFailCooldownSec = 120

	rec := &mockRecorder{}
	hedger := NewHedger(&mockPolyClient{}, rec)
	eng := NewEngine(&mockSXClient{}, hedger, cfg)

	pair := samplePair(now, true) // IsLive=true
	pair.PolyDelaySec = 1         // 足球滚球 1 秒延迟
	eng.SetPairs(ctx, []QuotePair{pair})

	// 初始 Poly 卖一 0.44，SX 模拟盘自动挂单
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	q0, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatalf("expected active sim quote")
	}
	origShares := q0.Shares

	// --- 场景 4：SX 对手卖一深度只有 8 份（< origShares）-> 触发部分成交 ---
	hedger.SetSimDelayWait(func(context.Context, time.Duration) {}) // 首次正常对冲不跳价
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", q0.Price, 8.0, 0.90, 50, now)
	if eng.Stat().SimOrderCount != 1 {
		t.Fatalf("expected 1 partial sim fill, got %d", eng.Stat().SimOrderCount)
	}
	qAfterPartial, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatalf("remaining sim quote should stay active after partial fill")
	}
	if math.Abs(qAfterPartial.Shares-(origShares-8.0)) > 1e-6 {
		t.Fatalf("expected remaining shares=%.4f, got %.4f", origShares-8.0, qAfterPartial.Shares)
	}
	// 1 秒防抖窗口内相同快照不得重复切单
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", q0.Price, 8.0, 0.90, 50, now.Add(300*time.Millisecond))
	if eng.Stat().SimOrderCount != 1 {
		t.Fatalf("partial fill debounce within 1s failed: count=%d", eng.Stat().SimOrderCount)
	}

	// --- 场景 5：1.2s 后模拟成交残余份数，但在 1s Poly 滚球延迟期间场上造点球，Poly 卖一暴涨到 0.54 ---
	delayCalls := 0
	hedger.SetSimDelayWait(func(_ context.Context, _ time.Duration) {
		delayCalls++
		if delayCalls == 1 {
			// 在首次等待 1s 期间，Poly 价格从 0.44 跳涨到 0.54（穿破 limit1 = 0.44+0.03 = 0.47）
			eng.mu.Lock()
			eng.polyBooks["poly_no_bos"] = PolyBookSnapshot{
				TokenID: "poly_no_bos", BestBid: 0.52, BestBidSz: 200, BestAsk: 0.54, BestAskSz: 200, UpdatedAt: now.Add(2 * time.Second),
			}
			eng.mu.Unlock()
		}
	})
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", q0.Price, 100.0, 0.90, 50, now.Add(1200*time.Millisecond))
	if delayCalls != 2 {
		t.Fatalf("expected 2 delay waits (initial FAK slipped + chase retry), got %d", delayCalls)
	}
	if eng.Stat().SimOrderCount != 2 {
		t.Fatalf("expected 2 sim fills total, got %d", eng.Stat().SimOrderCount)
	}
	// 最后一条落库模拟单应当真实记录二次追单高价（0.54）以及止损亏损（并触发单场冷却）
	lastPolyOrder := rec.rows[len(rec.rows)-1]
	if gotPx := lastPolyOrder.TradePrice.InexactFloat64(); math.Abs(gotPx-0.54) > 1e-6 {
		t.Fatalf("expected sim chase hedge price 0.54, got %.4f", gotPx)
	}
	eng.mu.Lock()
	cooldownUntil := eng.marketCooldownUntil[pair.MapKey]
	eng.mu.Unlock()
	if !cooldownUntil.After(now.Add(time.Minute)) {
		t.Fatalf("expected market cooldown triggered on sim slippage loss, got %v", cooldownUntil)
	}

	// --- 验证实盘模式下 OnSXPublicBookUpdate 不触发成交（仍可写入盘口供 PostOnly 校验）---
	liveCfg := cfg
	liveCfg.SimOrdersEnabled = false
	eng.UpdateConfig(ctx, liveCfg)
	prevReal := eng.Stat().RealOrderCount
	prevSim := eng.Stat().SimOrderCount
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", 0.10, 100, 0.10, 100, now.Add(5*time.Second))
	if eng.Stat().RealOrderCount != prevReal || eng.Stat().SimOrderCount != prevSim {
		t.Fatalf("live mode must not sim-fill on SX public book update")
	}
	eng.mu.Lock()
	liveAsk := eng.sxBooks["0xsx_lal"].BestYesAsk
	eng.mu.Unlock()
	if math.Abs(liveAsk-0.10) > 1e-9 {
		t.Fatalf("live mode should still cache SX top for PostOnly, got %.4f", liveAsk)
	}

	// 验证：实盘 5 项限制（min/max_quote_shares、max_market/total_exposure_usdc、max_order_count）对模拟盘均不限制！
	cfgSimUnbounded := DefaultConfig()
	cfgSimUnbounded.SimOrdersEnabled = true
	cfgSimUnbounded.MinQuoteShares = 5
	cfgSimUnbounded.MaxQuoteShares = 1.2
	cfgSimUnbounded.MaxMarketExposureUSDC = 1.0
	cfgSimUnbounded.MaxTotalExposureUSDC = 1.0
	cfgSimUnbounded.MaxOrderCount = 1
	engSim := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfgSimUnbounded)
	engSim.SetPairs(ctx, []QuotePair{samplePair(now, false)})
	for i := 0; i < 3; i++ {
		tNow := now.Add(time.Duration(i) * 5 * time.Second)
		engSim.OnPolyBookUpdate(ctx, PolyBookSnapshot{
			TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: tNow,
		}, tNow)
		if _, ok := engSim.ActiveQuoteFor("0xsx_lal", true); !ok {
			t.Fatalf("round %d: sim mode must NOT be blocked by live 5 limits", i)
		}
		if _, err := engSim.SimulateFill(ctx, "0xsx_lal", true, 0, tNow); err != nil {
			t.Fatalf("round %d: SimulateFill err: %v", i, err)
		}
	}
	if st := engSim.Stat(); st.SimOrderCount != 3 || st.RealOrderCount != 0 || st.TotalExposureUSDC != 0 {
		t.Fatalf("sim mode must run unbounded without consuming live exposure: %+v", st)
	}
	// 同样的极限配置（max_quote_size=1.2）切到实盘则必须被严格拦截！
	cfgLiveStrict := cfgSimUnbounded
	cfgLiveStrict.SimOrdersEnabled = false
	if q := ComputeDesiredQuote(PolyBookSnapshot{BestBid: 0.43, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now}, false, 1.2, cfgLiveStrict); q.Valid {
		t.Fatalf("live mode MUST still enforce strict limits, got valid quote: %+v", q)
	}
}

// 场景 19：BotEntry 调度器适配（Run 幂等不重复启 + Stop 优雅停机 + run_platform=["ALL"] 节点过滤）
func TestBotEntryRunIdempotentAndStop(t *testing.T) {
	entry := NewBotEntry(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	entry.Run(context.Background())
	entry.Run(context.Background()) // 第二次必须幂等不重启
	time.Sleep(30 * time.Millisecond)
	if !entry.IsRunning() {
		t.Fatalf("expected BotEntry running")
	}
	entry.Stop()
	if entry.IsRunning() {
		t.Fatalf("expected BotEntry stopped")
	}
	// Stop 后支持再次 Run 热重启（对应 bot_schedule_config 重新启用）
	entry.Run(context.Background())
	time.Sleep(30 * time.Millisecond)
	if !entry.IsRunning() {
		t.Fatalf("expected BotEntry restarted after Stop")
	}
	entry.Stop()

	// 验证 run_platform=["ALL"] 只在 ALL 节点运行，不在 POLY/PRED 单节点误启
	row := persistententity.BotScheduleConfig{
		Module:      "less_one",
		TaskName:    TaskName,
		RunPlatform: `["ALL"]`,
	}
	if !row.RunsOnNode("ALL") || !row.RunsOnNode("") {
		t.Fatalf("expected RunsOnNode(ALL)=true")
	}
	if row.RunsOnNode("POLY") || row.RunsOnNode("PRED") {
		t.Fatalf("expected RunsOnNode(POLY/PRED)=false for [\"ALL\"]")
	}
}

// 场景 20：PostOnly 交叉拦截 + 模拟残余深度防同档连打
func TestEnginePostOnlyGuardAndSimDepthResidual(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = true
	cfg.LiveTargetMargin = 0.035
	cfg.PreTargetMargin = 0.025

	rec := &mockRecorder{}
	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, rec), cfg)
	eng.SetPairs(ctx, []QuotePair{samplePair(now, false)})

	polySnap := PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}

	// 1) 先有 SX 卖一 0.50：按 Poly 算出的 Maker 买价约 0.5075，会交叉 → 不得挂单
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", 0.50, 100, 0.90, 50, now)
	eng.OnPolyBookUpdate(ctx, polySnap, now)
	if _, ok := eng.ActiveQuoteFor("0xsx_lal", true); ok {
		t.Fatalf("PostOnly must block place when desired bid >= SX best ask")
	}

	// 2) 卖一抬到 0.55：买价低于卖一 → 允许挂单
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", 0.55, 100, 0.90, 50, now.Add(time.Second))
	eng.OnPolyBookUpdate(ctx, polySnap, now.Add(time.Second))
	q, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatalf("expected quote when bid is safely below ask")
	}
	if q.Price >= 0.55-1e-12 {
		t.Fatalf("placed price %.4f must stay below ask 0.55", q.Price)
	}

	// 3) 卖一跌穿挂单价且深度 12：吃掉 10 份后残余深度=2
	fillAt := now.Add(2 * time.Second)
	placedShares := q.Shares
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", q.Price, 12, 0.90, 50, fillAt)
	if eng.Stat().SimOrderCount != 1 {
		t.Fatalf("expected 1 sim fill, got %d", eng.Stat().SimOrderCount)
	}
	eng.mu.Lock()
	residual := eng.sxBooks["0xsx_lal"].ResidualYes
	eng.mu.Unlock()
	wantResidual := math.Max(0, 12-placedShares)
	if math.Abs(residual-wantResidual) > 1e-6 {
		t.Fatalf("residual=%.4f want %.4f (askSz=12 shares=%.4f)", residual, wantResidual, placedShares)
	}

	// 4) 同价位重复快照不得灌回深度；PostOnly 也会挡住 bid>=ask 的重挂 → 不得连打第 2 笔
	eng.OnPolyBookUpdate(ctx, polySnap, fillAt.Add(50*time.Millisecond))
	eng.OnSXPublicBookUpdate(ctx, "0xsx_lal", q.Price, 12, 0.90, 50, fillAt.Add(100*time.Millisecond))
	if eng.Stat().SimOrderCount != 1 {
		t.Fatalf("must prevent burst re-fill on same ask level, got count=%d", eng.Stat().SimOrderCount)
	}
	if _, ok := eng.ActiveQuoteFor("0xsx_lal", true); ok {
		t.Fatalf("must not re-place crossing quote on same ask")
	}
}

func TestFlippedPairWatchesHedgeToken(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	eng := NewEngine(&mockSXClient{}, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	pair := samplePair(now, true)
	pair.PolyFlipped = true
	eng.SetPairs(ctx, []QuotePair{pair})

	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if _, ok := eng.ActiveQuoteFor("0xsx_lal", true); ok {
		t.Fatal("flipped market must not quote BuyYes off the NO token")
	}

	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_yes_lal", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	if _, ok := eng.ActiveQuoteFor("0xsx_lal", true); !ok {
		t.Fatal("flipped market must quote BuyYes off the YES token")
	}
}

func TestCancelRejectKeepsQuote(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	q, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatal("expected quote")
	}
	sx.mu.Lock()
	sx.rejectCancel = true
	placed := len(sx.placed)
	sx.mu.Unlock()

	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 1, BestAsk: 0.44, BestAskSz: 1, UpdatedAt: now.Add(time.Second),
	}, now.Add(time.Second))
	kept, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok || kept.OrderID != q.OrderID {
		t.Fatal("unconfirmed cancel must keep the same quote")
	}
	sx.mu.Lock()
	defer sx.mu.Unlock()
	if len(sx.placed) != placed {
		t.Fatalf("must not place another order, placed=%d", len(sx.placed))
	}
}

func TestCancelAllKeepsOrderStillOnBook(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	q, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok {
		t.Fatal("expected quote")
	}
	sx.mu.Lock()
	sx.rejectCancel = true
	sx.activeAfterCancelAll = []httpentity.SxbetOrderView{{ID: q.OrderID, Status: "ACTIVE"}}
	sx.mu.Unlock()

	eng.CancelAllActive(ctx, "test")
	kept, ok := eng.ActiveQuoteFor("0xsx_lal", true)
	if !ok || kept.OrderID != q.OrderID {
		t.Fatal("order still on the book must stay tracked after cancel-all")
	}
}

func TestHedgeDoesNotChaseDelayedOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	poly := &mockPolyClient{
		handler: func(int, string, float64, float64) (string, float64, float64, error) {
			return "0xdelayed", 0, 0.42, errPolyFAKUnconfirmed
		},
	}
	h := NewHedger(poly, &mockRecorder{})
	out := h.HedgeFill(ctx, samplePair(now, true), SXFillEvent{
		FillID: "f-delayed", OrderID: "sx1", MarketHash: "0xsx_lal",
		IsBettingOutcomeOne: true, IsMaker: true, Status: "MATCHED",
		StakeUSDC: 3, NetShares: 6, AvgPrice: 0.52, ReceivedAt: now,
	}, sampleLiveCreds().Poly, true, func(string) (PolyBookSnapshot, bool) {
		return PolyBookSnapshot{BestAsk: 0.42, BestAskSz: 100}, true
	}, DefaultConfig(), false, now)
	if len(poly.calls) != 1 {
		t.Fatalf("delayed order must not send a second FAK, calls=%d", len(poly.calls))
	}
	if !out.Failed || out.PolyOrderID != "0xdelayed" {
		t.Fatalf("outcome=%+v", out)
	}
}

func TestHedgeChasesConfirmedZeroFill(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	poly := &mockPolyClient{
		handler: func(idx int, _ string, limitPrice, shares float64) (string, float64, float64, error) {
			if idx == 0 {
				return "0xmiss", 0, limitPrice, nil
			}
			return "0xchase", shares, limitPrice, nil
		},
	}
	h := NewHedger(poly, &mockRecorder{})
	out := h.HedgeFill(ctx, samplePair(now, true), SXFillEvent{
		FillID: "f-miss", OrderID: "sx1", MarketHash: "0xsx_lal",
		IsBettingOutcomeOne: true, IsMaker: true, Status: "MATCHED",
		StakeUSDC: 3, NetShares: 6, AvgPrice: 0.52, ReceivedAt: now,
	}, sampleLiveCreds().Poly, true, func(string) (PolyBookSnapshot, bool) {
		return PolyBookSnapshot{BestAsk: 0.42, BestAskSz: 100}, true
	}, DefaultConfig(), false, now)
	if len(poly.calls) != 2 {
		t.Fatalf("confirmed zero fill may chase once, calls=%d", len(poly.calls))
	}
	if !out.FullyHedged || out.PolyOrderID != "0xchase" {
		t.Fatalf("chase should hedge on the filled order, outcome=%+v", out)
	}
}
