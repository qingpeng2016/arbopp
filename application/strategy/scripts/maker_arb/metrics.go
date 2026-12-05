package makerarb

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
)

// AsyncOrderRecorder 非阻塞异步订单落库器（select/case 投递，绝不阻塞对冲热路径，停机自动 drain）。
type AsyncOrderRecorder struct {
	repo       persistentrepo.ArbBinaryOrderRepo
	profitRepo persistentrepo.MakerArbProfitRepo
	ch         chan []*persistententity.ArbBinaryOrder
	profitCh   chan *persistententity.MakerArbProfit
	stop       chan struct{}
	done       chan struct{}
	dropped    atomic.Int64
	written    atomic.Int64
	once       sync.Once
}

func StartAsyncOrderRecorder(repo persistentrepo.ArbBinaryOrderRepo, bufSize int) *AsyncOrderRecorder {
	if bufSize <= 0 {
		bufSize = 256
	}
	r := &AsyncOrderRecorder{
		repo:     repo,
		ch:       make(chan []*persistententity.ArbBinaryOrder, bufSize),
		profitCh: make(chan *persistententity.MakerArbProfit, bufSize),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go r.loop()
	return r
}

// RecordOrders 热路径非阻塞入队（select/case），纳秒级返回。
func (r *AsyncOrderRecorder) RecordOrders(_ context.Context, rows []*persistententity.ArbBinaryOrder) error {
	if r == nil || len(rows) == 0 {
		return nil
	}
	cp := append([]*persistententity.ArbBinaryOrder(nil), rows...)
	select {
	case r.ch <- cp:
	default:
		r.dropped.Add(1)
		logger.WarnZ(context.Background(), "maker_arb-async-order-recorder-dropped", zap.Int("rows", len(cp)))
	}
	return nil
}

func (r *AsyncOrderRecorder) SetProfitRepo(repo persistentrepo.MakerArbProfitRepo) {
	if r == nil {
		return
	}
	r.profitRepo = repo
}

func (r *AsyncOrderRecorder) RecordProfit(_ context.Context, row *persistententity.MakerArbProfit) error {
	if r == nil || row == nil {
		return nil
	}
	select {
	case r.profitCh <- row:
	default:
		r.dropped.Add(1)
		logger.WarnZ(context.Background(), "maker_arb-async-profit-dropped", zap.String("opp", row.ArbOppNo))
	}
	return nil
}

func (r *AsyncOrderRecorder) loop() {
	defer close(r.done)
	for {
		select {
		case <-r.stop:
			r.drain()
			return
		case rows := <-r.ch:
			r.writeBatch(rows)
		case row := <-r.profitCh:
			r.writeProfit(row)
		}
	}
}

func (r *AsyncOrderRecorder) drain() {
	for {
		select {
		case rows := <-r.ch:
			r.writeBatch(rows)
		case row := <-r.profitCh:
			r.writeProfit(row)
		default:
			return
		}
	}
}

func (r *AsyncOrderRecorder) writeProfit(row *persistententity.MakerArbProfit) {
	if r.profitRepo == nil || row == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.profitRepo.Create(ctx, nil, row); err != nil {
		logger.WarnZ(ctx, "maker_arb-async-profit-write-err", zap.String("opp", row.ArbOppNo), zap.Error(err))
	}
}

func (r *AsyncOrderRecorder) writeBatch(rows []*persistententity.ArbBinaryOrder) {
	if r.repo == nil || len(rows) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.repo.BatchCreate(ctx, nil, rows); err != nil {
		logger.WarnZ(ctx, "maker_arb-async-order-write-err", zap.Int("rows", len(rows)), zap.Error(err))
		return
	}
	r.written.Add(int64(len(rows)))
}

// Stop 优雅关闭并刷完队列内所有未落库订单。
func (r *AsyncOrderRecorder) Stop() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		close(r.stop)
		<-r.done
	})
}

func (r *AsyncOrderRecorder) Dropped() int64 {
	if r == nil {
		return 0
	}
	return r.dropped.Load()
}

func (r *AsyncOrderRecorder) Written() int64 {
	if r == nil {
		return 0
	}
	return r.written.Load()
}

// --- 热路径非阻塞耗时与事件统计（全部通过 select/case 投递，后台单协程聚合） ---

type metricKind uint8

const (
	metricEval metricKind = iota + 1
	metricSXPlace
	metricSXCancel
	metricHedge
	metricUrgentCancel
	metricSafeReprice
)

type metricSample struct {
	kind metricKind
	dur  time.Duration
}

type latencyAgg struct {
	count int64
	sumNs int64
	maxNs int64
}

func (a *latencyAgg) add(d time.Duration) {
	ns := d.Nanoseconds()
	if ns < 0 {
		ns = 0
	}
	a.count++
	a.sumNs += ns
	if ns > a.maxNs {
		a.maxNs = ns
	}
}

// MetricsSnapshot 运行期关键耗时与动作指标快照。
type MetricsSnapshot struct {
	EvalCount           int64   `json:"eval_count"`
	EvalAvgUs           float64 `json:"eval_avg_us"`
	EvalMaxUs           float64 `json:"eval_max_us"`
	SXPlaceCount        int64   `json:"sx_place_count"`
	SXPlaceAvgMs        float64 `json:"sx_place_avg_ms"`
	SXPlaceMaxMs        float64 `json:"sx_place_max_ms"`
	SXCancelCount       int64   `json:"sx_cancel_count"`
	SXCancelAvgMs       float64 `json:"sx_cancel_avg_ms"`
	SXCancelMaxMs       float64 `json:"sx_cancel_max_ms"`
	HedgeCount          int64   `json:"hedge_count"`
	HedgeAvgMs          float64 `json:"hedge_avg_ms"`
	HedgeMaxMs          float64 `json:"hedge_max_ms"`
	UrgentCancelCount   int64   `json:"urgent_cancel_count"`
	SafeRepriceCount    int64   `json:"safe_reprice_count"`
	PolyUpdatesReceived int64   `json:"poly_updates_received"`
	PolyUpdatesDropped  int64   `json:"poly_updates_dropped"`
	MetricsDropped      int64   `json:"metrics_dropped"`
}

// MetricsRecorder 非阻塞统计聚合器（select/case 采集，不持锁干扰热路径）。
type MetricsRecorder struct {
	ch   chan metricSample
	stop chan struct{}
	done chan struct{}
	once sync.Once

	polyRecv atomic.Int64
	polyDrop atomic.Int64
	dropped  atomic.Int64

	mu           sync.RWMutex
	evalAgg      latencyAgg
	sxPlaceAgg   latencyAgg
	sxCancelAgg  latencyAgg
	hedgeAgg     latencyAgg
	urgentCancel int64
	safeReprice  int64
}

func StartMetricsRecorder(bufSize int) *MetricsRecorder {
	if bufSize <= 0 {
		bufSize = 2048
	}
	m := &MetricsRecorder{
		ch:   make(chan metricSample, bufSize),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go m.loop()
	return m
}

func (m *MetricsRecorder) record(kind metricKind, d time.Duration) {
	if m == nil {
		return
	}
	select {
	case m.ch <- metricSample{kind: kind, dur: d}:
	default:
		m.dropped.Add(1)
	}
}

func (m *MetricsRecorder) RecordEval(d time.Duration)      { m.record(metricEval, d) }
func (m *MetricsRecorder) RecordSXPlace(d time.Duration)   { m.record(metricSXPlace, d) }
func (m *MetricsRecorder) RecordSXCancel(d time.Duration)  { m.record(metricSXCancel, d) }
func (m *MetricsRecorder) RecordHedge(d time.Duration)     { m.record(metricHedge, d) }
func (m *MetricsRecorder) RecordUrgentCancel()             { m.record(metricUrgentCancel, 0) }
func (m *MetricsRecorder) RecordSafeReprice()              { m.record(metricSafeReprice, 0) }
func (m *MetricsRecorder) IncPolyRecv()                    { if m != nil { m.polyRecv.Add(1) } }
func (m *MetricsRecorder) IncPolyDrop()                    { if m != nil { m.polyDrop.Add(1) } }

func (m *MetricsRecorder) loop() {
	defer close(m.done)
	for {
		select {
		case <-m.stop:
			for {
				select {
				case s := <-m.ch:
					m.apply(s)
				default:
					return
				}
			}
		case s := <-m.ch:
			m.apply(s)
		}
	}
}

func (m *MetricsRecorder) apply(s metricSample) {
	m.mu.Lock()
	switch s.kind {
	case metricEval:
		m.evalAgg.add(s.dur)
	case metricSXPlace:
		m.sxPlaceAgg.add(s.dur)
	case metricSXCancel:
		m.sxCancelAgg.add(s.dur)
	case metricHedge:
		m.hedgeAgg.add(s.dur)
	case metricUrgentCancel:
		m.urgentCancel++
	case metricSafeReprice:
		m.safeReprice++
	}
	m.mu.Unlock()
}

func (m *MetricsRecorder) Snapshot() MetricsSnapshot {
	if m == nil {
		return MetricsSnapshot{}
	}
	m.mu.RLock()
	eval := m.evalAgg
	place := m.sxPlaceAgg
	cancel := m.sxCancelAgg
	hedge := m.hedgeAgg
	urgent := m.urgentCancel
	safe := m.safeReprice
	m.mu.RUnlock()

	avgUs := func(a latencyAgg) float64 {
		if a.count == 0 {
			return 0
		}
		return float64(a.sumNs) / float64(a.count) / 1e3
	}
	avgMs := func(a latencyAgg) float64 {
		if a.count == 0 {
			return 0
		}
		return float64(a.sumNs) / float64(a.count) / 1e6
	}
	return MetricsSnapshot{
		EvalCount:           eval.count,
		EvalAvgUs:           avgUs(eval),
		EvalMaxUs:           float64(eval.maxNs) / 1e3,
		SXPlaceCount:        place.count,
		SXPlaceAvgMs:        avgMs(place),
		SXPlaceMaxMs:        float64(place.maxNs) / 1e6,
		SXCancelCount:       cancel.count,
		SXCancelAvgMs:       avgMs(cancel),
		SXCancelMaxMs:       float64(cancel.maxNs) / 1e6,
		HedgeCount:          hedge.count,
		HedgeAvgMs:          avgMs(hedge),
		HedgeMaxMs:          float64(hedge.maxNs) / 1e6,
		UrgentCancelCount:   urgent,
		SafeRepriceCount:    safe,
		PolyUpdatesReceived: m.polyRecv.Load(),
		PolyUpdatesDropped:  m.polyDrop.Load(),
		MetricsDropped:      m.dropped.Load(),
	}
}

func (m *MetricsRecorder) Stop() {
	if m == nil {
		return
	}
	m.once.Do(func() {
		close(m.stop)
		<-m.done
	})
}
