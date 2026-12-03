package strategyentry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	sxbetws "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ws/sxbet"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"go.uber.org/zap"
)

const (
	httpBookPollInterval = 500 * time.Millisecond
	httpBookPollTimeout  = 1500 * time.Millisecond
)

type httpBookSource struct {
	platform string
	kind     string
	targets  map[*watch][]string
	ids      []string
}

var httpBookKinds = map[string]string{
	appcommon.PlatformPolymarket: "poly_all_book",
	appcommon.PlatformPredict:    "predict_all_book",
	appcommon.PlatformKalshi:     "kalshi_all_book",
	appcommon.PlatformSxbet:      "sxbet_all_book",
}

func (e *Entry) pollStrategyHTTP(ctx context.Context) {
	ticker := time.NewTicker(httpBookPollInterval)
	defer ticker.Stop()
	lastWarn := make(map[string]time.Time)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if e.httpFeed.Load() {
				e.refreshHTTPBooks(ctx, lastWarn)
			}
		}
	}
}

func (e *Entry) httpBookSources() []httpBookSource {
	e.mu.Lock()
	defer e.mu.Unlock()
	var sources []httpBookSource
	profile := e.NodeProfile()
	for platform, kind := range httpBookKinds {
		if profile != nil && !profile.IsLocalPlatform(platform) {
			continue
		}
		source := httpBookSource{platform: platform, kind: kind, targets: make(map[*watch][]string)}
		seen := make(map[string]struct{})
		for _, running := range e.watches {
			w := running.ws
			if w == nil || !w.httpFeed || !w.feedActive() {
				continue
			}
			var ids []string
			switch platform {
			case appcommon.PlatformPolymarket:
				ids = slices.Sorted(maps.Keys(w.ByToken))
			case appcommon.PlatformPredict:
				ids = slices.Sorted(maps.Keys(w.ByPredict))
			case appcommon.PlatformKalshi:
				ids = slices.Sorted(maps.Keys(w.ByTicker))
			case appcommon.PlatformSxbet:
				ids = slices.Sorted(maps.Keys(w.BySxbet))
			}
			if len(ids) == 0 {
				continue
			}
			source.targets[w] = ids
			for _, id := range ids {
				if _, ok := seen[id]; !ok {
					seen[id] = struct{}{}
					source.ids = append(source.ids, id)
				}
			}
		}
		if len(source.ids) != 0 {
			slices.Sort(source.ids)
			sources = append(sources, source)
		}
	}
	return sources
}

func (e *Entry) refreshHTTPBooks(ctx context.Context, lastWarn map[string]time.Time) {
	sources := e.httpBookSources()
	if len(sources) == 0 {
		return
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, httpBookPollTimeout)
	defer cancel()
	type watchRound struct {
		pending int
		books   map[string][]event
	}
	rounds := make(map[*watch]*watchRound)
	for _, source := range sources {
		for w := range source.targets {
			round := rounds[w]
			if round == nil {
				round = &watchRound{books: make(map[string][]event)}
				rounds[w] = round
			}
			round.pending++
		}
	}
	type result struct {
		source httpBookSource
		books  map[string]event
		err    error
	}
	results := make(chan result, len(sources))
	for _, source := range sources {
		go func() {
			books, err := e.fetchHTTPBooks(ctx, source.platform, source.ids)
			results <- result{source: source, books: books, err: err}
		}()
	}
	for range sources {
		res := <-results
		source := res.source
		deferred := errors.Is(res.err, httprepo.ErrPredictQuotesDeferred)
		if res.err != nil && !deferred && e.httpFeed.Load() && time.Since(lastWarn[source.platform]) > 30*time.Second {
			lastWarn[source.platform] = time.Now()
			if log := logger.GetLogger(); log != nil {
				log.Warn("strategy_entry-http-books-failed", zap.String("platform", source.platform), zap.Error(res.err))
			}
		}
		for w, ids := range source.targets {
			events := make([]event, 0, len(ids))
			for _, id := range ids {
				key := id
				if source.platform == appcommon.PlatformSxbet {
					key = strings.ToLower(id)
				}
				if ev, ok := res.books[key]; ok {
					ev.Platform, ev.Kind, ev.ID = source.platform, source.kind, id
					events = append(events, ev)
				}
			}
			round := rounds[w]
			if !deferred {
				round.books[source.platform] = events
			}
			round.pending--
			if round.pending == 0 {
				w.finishHTTPBookRound(round.books, start)
			}
		}
	}
}

func (w *watch) finishHTTPBookRound(batch map[string][]event, start time.Time) {
	if !w.applyHTTPBooks(batch) {
		return
	}
	// 相关平台都已回包；其他场次的慢请求不挡本场试算。
	for _, events := range batch {
		if len(events) != 0 {
			w.scanOutcomeGroups(start)
			break
		}
	}
	w.publishHTTPBooks(batch, start)
	for _, events := range batch {
		for _, ev := range events {
			for _, row := range w.orderBookRowsFromEvent(ev) {
				w.enrichBookRow(row)
				w.entry.flush.Book(row)
			}
		}
	}
}

// applyHTTPBooks atomically replaces each platform included in a round. A failed
// or incomplete response leaves the omitted books unavailable.
func (w *watch) applyHTTPBooks(batch map[string][]event) bool {
	return w.ApplyBookEvent(func() bool {
		if !w.httpFeed || !w.feedActive() {
			return false
		}
		for platform, events := range batch {
			w.Books.PausePlatform(platform)
			if len(events) == 0 {
				w.markWSPause(platform)
				continue
			}
			for _, ev := range events {
				w.applyBookEvent(ev)
			}
			w.touchWS(platform)
		}
		return true
	})
}

func (e *Entry) fetchHTTPBooks(ctx context.Context, platform string, ids []string) (map[string]event, error) {
	out := make(map[string]event, len(ids))
	switch platform {
	case appcommon.PlatformPolymarket:
		if e.poly == nil {
			break
		}
		for chunk := range slices.Chunk(ids, 500) {
			req := httpentity.BatchGetOrderBooksRequest{}
			for _, id := range chunk {
				req.Items = append(req.Items, httpentity.BatchGetOrderBooksRequestItem{TokenID: id})
			}
			observed := time.Now()
			resp, err := e.poly.BatchGetOrderBooks(ctx, req)
			if err != nil {
				return out, err
			}
			if resp == nil {
				continue
			}
			for _, row := range resp.OrderBooks {
				out[strings.TrimSpace(row.AssetID)] = event{
					Bids: polyHTTPLevels(row.Bids), Asks: polyHTTPLevels(row.Asks),
					Tick: book.ParseNum(row.TickSize), MinSize: book.ParseNum(row.MinOrderSize), TS: observed,
				}
			}
		}
		return out, nil
	case appcommon.PlatformPredict:
		if e.predict == nil {
			break
		}
		observed := time.Now()
		rows, err := e.predict.GetQuotes(ctx, ids)
		for _, row := range rows {
			out[strconv.FormatInt(row.MarketID, 10)] = event{
				Bids: predictHTTPLevels(row.BestBid), Asks: predictHTTPLevels(row.BestAsk), TS: observed,
			}
		}
		return out, err
	case appcommon.PlatformKalshi:
		if e.kalshi == nil {
			break
		}
		for chunk := range slices.Chunk(ids, 100) {
			observed := time.Now()
			rows, err := e.kalshi.GetOrderbooks(ctx, chunk)
			if err != nil {
				return out, err
			}
			for ticker, row := range rows {
				if row != nil {
					out[ticker] = event{Bids: kalshiHTTPLevels(row.Yes), NoBids: kalshiHTTPLevels(row.No), TS: observed}
				}
			}
		}
		return out, nil
	case appcommon.PlatformSxbet:
		if e.sxbet != nil {
			return e.fetchSxbetHTTPBooks(ctx, ids)
		}
	}
	return nil, fmt.Errorf("%s REST 盘口客户端未配置", platform)
}

func (e *Entry) fetchSxbetHTTPBooks(ctx context.Context, ids []string) (map[string]event, error) {
	out := make(map[string]event, len(ids))
	for chunk := range slices.Chunk(ids, 100) {
		observed := time.Now()
		rows, err := e.sxbet.GetBestOdds(ctx, chunk)
		if err != nil {
			return out, err
		}
		for _, row := range rows {
			hash := strings.ToLower(strings.TrimSpace(row.MarketHash))
			if hash == "" {
				continue
			}
			one, two := sxbetHTTPLevels(row.OutcomeOne), sxbetHTTPLevels(row.OutcomeTwo)
			bids, asks := sxbetws.LevelsToYesBook(one, two)
			out[hash] = event{Bids: bids, Asks: asks, NotAsks: sxbetws.LevelsToNotAsks(one), TS: observed}
		}
	}
	return out, nil
}

func sxbetHTTPLevels(level *httpentity.SxbetBookLevel) []httpentity.SxbetBookLevel {
	if level == nil {
		return nil
	}
	return []httpentity.SxbetBookLevel{*level}
}

func predictHTTPLevels(level *httpentity.PredictQuoteLevel) []book.Level {
	if level == nil {
		return nil
	}
	return []book.Level{{Price: level.Price, Size: level.Size}}
}

func polyHTTPLevels(rows []httpentity.OrderBookEntry) []book.Level {
	out := make([]book.Level, 0, len(rows))
	for _, row := range rows {
		out = append(out, book.Level{Price: book.ParsePrice(row.Price), Size: book.ParseNum(row.Size)})
	}
	return out
}

func kalshiHTTPLevels(rows [][]string) []book.Level {
	out := make([]book.Level, 0, len(rows))
	for _, row := range rows {
		if len(row) >= 2 {
			out = append(out, book.Level{Price: book.ParsePrice(row[0]), Size: book.ParseNum(row[1])})
		}
	}
	return out
}
