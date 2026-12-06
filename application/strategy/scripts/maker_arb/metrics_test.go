package makerarb

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

type stubOrderRepo struct {
	persistentrepo.ArbBinaryOrderRepo
	mu      sync.Mutex
	batches int
	rows    int
	delay   time.Duration
}

func (s *stubOrderRepo) BatchCreate(_ context.Context, _ *gorm.DB, rows []*persistententity.ArbBinaryOrder) error {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	s.batches++
	s.rows += len(rows)
	s.mu.Unlock()
	return nil
}

func TestAsyncOrderRecorderNonBlockingAndDrain(t *testing.T) {
	repo := &stubOrderRepo{delay: 5 * time.Millisecond}
	rec := StartAsyncOrderRecorder(repo, 16)

	start := time.Now()
	for i := 0; i < 10; i++ {
		_ = rec.RecordOrders(context.Background(), []*persistententity.ArbBinaryOrder{
			{StrategyType: TaskName, MapKey: "mk", SideNo: 1},
			{StrategyType: TaskName, MapKey: "mk", SideNo: 2},
		})
	}
	// 10 批入队必须几乎 0 阻塞（远小于 10*5ms=50ms）
	if elapsed := time.Since(start); elapsed > 10*time.Millisecond {
		t.Fatalf("RecordOrders blocked hot path: took %v", elapsed)
	}

	rec.Stop()
	if rec.Written() != 20 || rec.Dropped() != 0 {
		t.Fatalf("expected 20 written & 0 dropped after Stop drain, got written=%d dropped=%d", rec.Written(), rec.Dropped())
	}
}

func TestMetricsRecorderAggregationInEngine(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	m := StartMetricsRecorder(128)
	defer m.Stop()

	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = false
	cfg.LiveJumpThreshold = 0.10 // 本用例测危险方向改价指标汇总
	sx := &mockSXClient{}
	eng := NewEngine(sx, NewHedger(&mockPolyClient{}, &mockRecorder{}), cfg)
	eng.SetMetrics(m)
	eng.UpdateCreds(sampleLiveCreds())
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	// 1. 首次挂单
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}, now)
	// 2. 危险方向涨价 -> urgent replace（触发 urgent_cancel + sx_cancel + sx_place）
	eng.OnPolyBookUpdate(ctx, PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.47, BestBidSz: 500, BestAsk: 0.48, BestAskSz: 500, UpdatedAt: now.Add(50 * time.Millisecond),
	}, now.Add(50*time.Millisecond))
	// 3. 收到成交 -> hedge
	q, _ := eng.ActiveQuoteFor("0xsx_lal", true)
	eng.OnSXFill(ctx, SXFillEvent{
		FillID: "m-fill-1", OrderID: q.OrderID, MarketHash: "0xsx_lal",
		IsBettingOutcomeOne: true, IsMaker: true, Status: "MATCHED",
		StakeUSDC: 10, NetShares: 20, AvgPrice: 0.5, ReceivedAt: now,
	})

	m.Stop()
	snap := m.Snapshot()
	if snap.EvalCount < 2 || snap.SXPlaceCount != 2 || snap.SXCancelCount != 1 || snap.UrgentCancelCount != 1 || snap.HedgeCount != 1 {
		t.Fatalf("unexpected metrics snapshot: %+v", snap)
	}
}

func BenchmarkHotPathEvaluateMemoryOnly(b *testing.B) {
	ctx := context.Background()
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.SimOrdersEnabled = true

	m := StartMetricsRecorder(4096)
	defer m.Stop()

	eng := NewEngine(nil, NewHedger(nil, nil), cfg)
	eng.SetMetrics(m)
	eng.SetPairs(ctx, []QuotePair{samplePair(now, true)})

	snap := PolyBookSnapshot{
		TokenID: "poly_no_bos", BestBid: 0.43, BestBidSz: 500, BestAsk: 0.44, BestAskSz: 500, UpdatedAt: now,
	}
	// 先热身挂出一笔，后续测纯内存判定+风控+改价决策耗时
	eng.OnPolyBookUpdate(ctx, snap, now)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eng.OnPolyBookUpdate(ctx, snap, now)
	}
}

type mockWSBookQueue struct {
	mu   sync.Mutex
	rows []*persistententity.OrderBookWS
}

func (m *mockWSBookQueue) Push(_ context.Context, row *persistententity.OrderBookWS) error {
	m.mu.Lock()
	m.rows = append(m.rows, row)
	m.mu.Unlock()
	return nil
}

func TestAsyncWSBookPusherRateLimitAndFormat(t *testing.T) {
	q := &mockWSBookQueue{}
	pusher := StartAsyncWSBookPusher(q, 64, time.Second)

	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	pair := &QuotePair{
		MapKey:          "v1|NBA|nba-lal-bos-2026-12-04",
		Category:        "Sports",
		SubCategory:     "Basketball",
		SXMarketHash:    "0xsx_lal",
		SXMarketRowID:   10,
		PolyConditionID: "0xpoly_cond",
		PolyMarketRowID: 20,
		MarketName:      "Lakers vs Celtics",
		OutcomeName:     "Lakers",
	}

	// 1. Poly 盘口：同 token 1s 内第 2 次必须被限速过滤，1s 后放行
	polyRow := buildPolyOrderBookWS(pair, PolyBookSnapshot{
		TokenID: "tok_no", BestBid: 0.43, BestBidSz: 100, BestAsk: 0.44, BestAskSz: 200, UpdatedAt: now,
	})
	if !pusher.Enqueue(polyRow, now) {
		t.Fatalf("first poly enqueue should succeed")
	}
	if pusher.Enqueue(polyRow, now.Add(200*time.Millisecond)) {
		t.Fatalf("second poly enqueue within 1s must be rate-limited")
	}
	if !pusher.Enqueue(polyRow, now.Add(1100*time.Millisecond)) {
		t.Fatalf("poly enqueue after 1s should succeed")
	}

	// 2. SX 盘口：同时生成 YES（hash）与 NO（hash:no）两条，档位 JSON 与 strategy_entry 一致
	sxRows := buildSXOrderBookWSRows(pair, "0xsx_lal",
		[]book.Level{{Price: 0.5, Size: 20}},
		[]book.Level{{Price: 0.52, Size: 30}},
		[]book.Level{{Price: 0.49, Size: 40}},
		now,
	)
	if len(sxRows) != 2 || sxRows[0].TokenID != "0xsx_lal" || sxRows[1].TokenID != "0xsx_lal:no" {
		t.Fatalf("unexpected sx ws rows: %+v", sxRows)
	}
	if sxRows[1].OrderBookAsks != `[["0.49","40"]]` {
		t.Fatalf("sx NO asks JSON mismatch: got %s", sxRows[1].OrderBookAsks)
	}
	for _, r := range sxRows {
		if !pusher.Enqueue(r, now) {
			t.Fatalf("sx enqueue failed for %s", r.TokenID)
		}
	}

	time.Sleep(40 * time.Millisecond)
	pusher.Stop()

	if pusher.Pushed() != 4 || pusher.Dropped() != 0 {
		t.Fatalf("expected 4 pushed & 0 dropped, got pushed=%d dropped=%d", pusher.Pushed(), pusher.Dropped())
	}
	if polyRow.OrderBookAsks != `[["0.44","200"]]` || polyRow.OrderBookBids != `[["0.43","100"]]` {
		t.Fatalf("poly book JSON mismatch: bids=%s asks=%s", polyRow.OrderBookBids, polyRow.OrderBookAsks)
	}
}
