package makerarb

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/wsbookqueue"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

const defaultWSBookMinInterval = time.Second

// WSBookQueuePusher 抽象 wsbookqueue.Queue.Push（便于单测 mock）。
type WSBookQueuePusher interface {
	Push(ctx context.Context, row *persistententity.OrderBookWS) error
}

// AsyncWSBookPusher 非阻塞 WS 盘口异步推入 Redis ob:ws:mysql_queue（由 ws_book_flush 批量落库）。
// 特点：
//   - 热路径仅做内存限速（同 platform|token 最小间隔 1s）+ select/case 入队，0 Redis 阻塞；
//   - 单后台协程串行 RPUSH，不暴增 goroutine；
//   - 与 strategy_entry 写入 market_order_book_ws 的字段及 JSON 档位格式完全一致。
type AsyncWSBookPusher struct {
	queue       WSBookQueuePusher
	minInterval time.Duration
	ch          chan *persistententity.OrderBookWS
	stop        chan struct{}
	done        chan struct{}
	once        sync.Once

	mu       sync.Mutex
	lastPush map[string]time.Time

	pushed  atomic.Int64
	dropped atomic.Int64
}

func StartAsyncWSBookPusher(q WSBookQueuePusher, bufSize int, minInterval time.Duration) *AsyncWSBookPusher {
	if q == nil {
		return nil
	}
	if bufSize <= 0 {
		bufSize = 1024
	}
	if minInterval <= 0 {
		minInterval = defaultWSBookMinInterval
	}
	p := &AsyncWSBookPusher{
		queue:       q,
		minInterval: minInterval,
		ch:          make(chan *persistententity.OrderBookWS, bufSize),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
		lastPush:    make(map[string]time.Time),
	}
	go p.loop()
	return p
}

// Enqueue 热路径非阻塞入队（select/case），同 platform|token 按 minInterval 限速。
func (p *AsyncWSBookPusher) Enqueue(row *persistententity.OrderBookWS, now time.Time) bool {
	if p == nil || row == nil {
		return false
	}
	key := strings.ToUpper(strings.TrimSpace(row.Platform)) + "|" + strings.TrimSpace(row.TokenID)
	p.mu.Lock()
	if prev, ok := p.lastPush[key]; ok && now.Sub(prev) < p.minInterval {
		p.mu.Unlock()
		return false
	}
	if len(p.lastPush) > 20000 {
		cutoff := now.Add(-10 * time.Minute)
		for k, ts := range p.lastPush {
			if ts.Before(cutoff) {
				delete(p.lastPush, k)
			}
		}
	}
	p.lastPush[key] = now
	p.mu.Unlock()

	select {
	case p.ch <- row:
		return true
	default:
		p.dropped.Add(1)
		return false
	}
}

func (p *AsyncWSBookPusher) loop() {
	defer close(p.done)
	for {
		select {
		case <-p.stop:
			return
		case row := <-p.ch:
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err := p.queue.Push(ctx, row)
			cancel()
			if err != nil {
				logger.WarnZ(context.Background(), "maker_arb-ws-book-redis-push-err",
					zap.String("platform", row.Platform),
					zap.String("token_id", row.TokenID),
					zap.Error(err))
				continue
			}
			p.pushed.Add(1)
		}
	}
}

func (p *AsyncWSBookPusher) Stop() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		close(p.stop)
		<-p.done
	})
}

func (p *AsyncWSBookPusher) Pushed() int64 {
	if p == nil {
		return 0
	}
	return p.pushed.Load()
}

func (p *AsyncWSBookPusher) Dropped() int64 {
	if p == nil {
		return 0
	}
	return p.dropped.Load()
}

// --- 构建与 strategy_entry 同格式的 OrderBookWS 快照行 ---

func buildPolyOrderBookWS(pair *QuotePair, snap PolyBookSnapshot) *persistententity.OrderBookWS {
	bids := make([]book.Level, 0, 1)
	if snap.BestBid > 0 && snap.BestBidSz > 0 {
		bids = append(bids, book.Level{Price: snap.BestBid, Size: snap.BestBidSz})
	}
	asks := make([]book.Level, 0, len(snap.Asks)+1)
	if len(snap.Asks) > 0 {
		for _, lv := range snap.Asks {
			if lv.Price > 0 && lv.Size > 0 {
				asks = append(asks, book.Level{Price: lv.Price, Size: lv.Size})
			}
		}
	} else if snap.BestAsk > 0 && snap.BestAskSz > 0 {
		asks = append(asks, book.Level{Price: snap.BestAsk, Size: snap.BestAskSz})
	}
	row := &persistententity.OrderBookWS{
		Platform:      appcommon.PlatformPolymarket,
		TokenID:       strings.TrimSpace(snap.TokenID),
		OrderBookBids: formatBookLevelsJSON(bids),
		OrderBookAsks: formatBookLevelsJSON(asks),
		SnapshotAtMs:  snap.UpdatedAt.UnixMilli(),
	}
	if pair != nil {
		mk := pair.MapKey
		cat := pair.Category
		sub := pair.SubCategory
		row.MapKey = &mk
		row.Category = &cat
		row.SubCategory = &sub
		row.MarketRowID = pair.PolyMarketRowID
		row.PlatformMarketOutcomeID = pair.PolyConditionID
		if pair.MarketName != "" {
			mn := pair.MarketName
			row.MarketName = &mn
		}
		if pair.OutcomeName != "" {
			on := pair.OutcomeName
			row.OutcomeName = &on
		}
	}
	return row
}

func buildSXOrderBookWSRows(pair *QuotePair, marketHash string, bids, asks, notAsks []book.Level, ts time.Time) []*persistententity.OrderBookWS {
	marketHash = strings.TrimSpace(marketHash)
	if marketHash == "" {
		return nil
	}
	mkRow := func(tokenID string, b, a []book.Level) *persistententity.OrderBookWS {
		row := &persistententity.OrderBookWS{
			Platform:                appcommon.PlatformSxbet,
			PlatformMarketOutcomeID: marketHash,
			TokenID:                 tokenID,
			OrderBookBids:           formatBookLevelsJSON(b),
			OrderBookAsks:           formatBookLevelsJSON(a),
			SnapshotAtMs:            ts.UnixMilli(),
		}
		if pair != nil {
			mk := pair.MapKey
			cat := pair.Category
			sub := pair.SubCategory
			row.MapKey = &mk
			row.Category = &cat
			row.SubCategory = &sub
			row.MarketRowID = pair.SXMarketRowID
			if pair.MarketName != "" {
				mn := pair.MarketName
				row.MarketName = &mn
			}
			if pair.OutcomeName != "" {
				on := pair.OutcomeName
				row.OutcomeName = &on
			}
		}
		return row
	}

	out := make([]*persistententity.OrderBookWS, 0, 2)
	if len(bids) > 0 || len(asks) > 0 {
		out = append(out, mkRow(marketHash, bids, asks))
	}
	if len(notAsks) > 0 {
		// 与 strategy_entry 一致：SX NO 盘口用 marketHash+":no" 存档
		out = append(out, mkRow(marketHash+":no", nil, notAsks))
	}
	return out
}

func formatBookLevelsJSON(ls []book.Level) string {
	if len(ls) == 0 {
		return "[]"
	}
	// 仅保留前 5 档减少 Redis 体积
	limit := len(ls)
	if limit > 5 {
		limit = 5
	}
	rows := make([][]string, 0, limit)
	for i := 0; i < limit; i++ {
		rows = append(rows, []string{
			strconv.FormatFloat(ls[i].Price, 'f', -1, 64),
			strconv.FormatFloat(ls[i].Size, 'f', -1, 64),
		})
	}
	b, err := json.Marshal(rows)
	if err != nil || len(b) == 0 {
		return "[]"
	}
	return string(b)
}

// 确保 *wsbookqueue.Queue 满足 WSBookQueuePusher 接口。
var _ WSBookQueuePusher = (*wsbookqueue.Queue)(nil)
