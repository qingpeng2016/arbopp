package makerarb

import (
	"context"
	"sync"
	"testing"
	"time"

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
