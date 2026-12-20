package strategyentry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"go.uber.org/zap"
)

const (
	fbPollInterval     = 3 * time.Second
	fbMatchEndInterval = 20 * time.Second
	fbPollSelections   = 18
	fbPollTimeout      = 12 * time.Second
	fbDetailBatchSize  = 3
)

type fbWatchSelection struct {
	id        uint
	bookID    string
	selection httpentity.FBSelection
}

type fbQuoteKey struct {
	market    int64
	selection int
}

type fbQuoteUpdate struct {
	fbWatchSelection
	asks      []book.Level
	minQty    float64
	priceOnly bool
}

func (e *Entry) pollFB(ctx context.Context) {
	cursor := 0
	for sleepCtx(ctx, fbPollInterval) {
		watches := e.fbQuoteWatches()
		if len(watches) == 0 {
			cursor = 0
			continue
		}
		cursor %= len(watches)
		var batch []*watch
		var selections []httpentity.FBSelection
		batchSize := len(watches)
		if !e.fb.HasQuoteCurrency() {
			batchSize = min(batchSize, fbDetailBatchSize)
		}
		for len(batch) < batchSize {
			w := watches[cursor]
			if len(selections)+len(w.fbSelections) > fbPollSelections {
				break
			}
			for _, s := range w.fbSelections {
				selections = append(selections, s.selection)
			}
			batch = append(batch, w)
			cursor = (cursor + 1) % len(watches)
		}
		if err := e.refreshFBQuotes(ctx, batch, selections); err != nil && ctx.Err() == nil &&
			!errors.Is(err, httprepo.ErrFBRateLimited) {
			logger.WarnZ(ctx, "strategy_entry-fb-quotes-failed", zap.Error(err))
		}
	}
}

func (e *Entry) fbQuoteWatches() []*watch {
	if e.distributed != nil && !e.distributed.MayInitiate("") {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*watch
	for _, rw := range e.watches {
		if w := rw.ws; w != nil && len(w.fbSelections) > 0 && w.Ctx.Err() == nil {
			out = append(out, w)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MapKey < out[j].MapKey })
	return out
}

func (e *Entry) refreshFBQuotes(ctx context.Context, watches []*watch, selections []httpentity.FBSelection) error {
	ctx, cancel := context.WithTimeout(ctx, fbPollTimeout)
	defer cancel()
	session, err := e.fb.GetSession(ctx)
	if err != nil {
		for _, w := range watches {
			w.recordFBFailure(err)
		}
		return err
	}
	if !e.fb.HasQuoteCurrency() {
		return e.refreshFBDetails(ctx, session, watches)
	}
	// Count round trip time against the freshness window.
	observed := time.Now()
	rows, err := e.fb.GetSelectionQuotes(ctx, session, selections)
	if err != nil {
		for _, w := range watches {
			w.recordFBFailure(err)
		}
		return err
	}
	for _, w := range watches {
		w.applyFBUpdates(fbUpdates(w.fbSelections, rows), observed)
	}
	return nil
}

// In batched quote mode the match details are only needed to retire ended watches.
func (e *Entry) pollEndedFBMatches(ctx context.Context) {
	for sleepCtx(ctx, fbMatchEndInterval) {
		for _, w := range e.fbQuoteWatches() {
			if ctx.Err() != nil {
				return
			}
			if w.Ctx.Err() == nil {
				e.fbWatchEnded(ctx, w)
			}
		}
	}
}

func (e *Entry) refreshFBDetails(ctx context.Context, session httpentity.FBSession, watches []*watch) error {
	errs := make([]error, len(watches))
	var wg sync.WaitGroup
	for i, w := range watches {
		wg.Go(func() {
			if w.Ctx.Err() != nil {
				return
			}
			matchID := w.fbSelections[0].selection.MatchID
			observed := time.Now()
			detail, err := e.fb.GetMatchDetail(ctx, session, matchID)
			if err == nil && detail.ID == matchID && fbStatusEnded(detail.MatchStatus) {
				e.dropEndedFBMatch(w, matchID)
				return
			}
			if err == nil && (detail.ID != matchID || detail.Groups == nil) {
				err = errors.New("FB 赛事详情响应不完整或赛事 ID 不符")
			}
			if err != nil {
				w.recordFBFailure(err)
				errs[i] = fmt.Errorf("FB 赛事 %d: %w", matchID, err)
				return
			}
			w.applyFBUpdates(fbDetailUpdates(w.fbSelections, detail), observed)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *watch) applyFBLiveQuotes(rows []broker.FBLiveQuote, observed time.Time) {
	if w == nil || w.Books == nil || len(rows) == 0 {
		return
	}
	quotes := make([]httpentity.FBSelectionQuote, 0, len(rows))
	for _, row := range rows {
		ss := row.SaleStatus
		q := httpentity.FBSelectionQuote{MarketID: row.MarketID, SaleStatus: &ss}
		if row.Odds > 1 {
			q.Option = &httpentity.FBOption{
				Type: row.Type,
				Odds: json.Number(strconv.FormatFloat(row.Odds, 'f', -1, 64)),
			}
		}
		if row.MinStake > 0 {
			q.MinStake = json.Number(strconv.FormatFloat(row.MinStake, 'f', -1, 64))
		}
		if row.MaxStake > 0 {
			q.MaxStake = json.Number(strconv.FormatFloat(row.MaxStake, 'f', -1, 64))
		}
		if ss == 1 && (q.Option == nil || !(row.MinStake > 0) || !(row.MaxStake > 0)) {
			continue
		}
		quotes = append(quotes, q)
	}
	if len(quotes) == 0 {
		return
	}
	w.applyFBUpdates(fbUpdates(w.fbSelections, quotes), observed)
}

func (w *watch) applyFBUpdates(updates []fbQuoteUpdate, observed time.Time) {
	if w.Ctx.Err() != nil {
		return
	}
	available := 0
	w.ApplyBookEvent(func() bool {
		for _, u := range updates {
			w.Books.ApplyFBQuote(u.bookID, u.asks, u.minQty, u.priceOnly, observed)
			if len(u.asks) > 0 {
				available++
			}
		}
		return true
	})
	w.fbHTTP.Store(&fbHTTPStatus{updatedAt: time.Now(), available: available})
	w.dispatchFBQuotes(updates, observed)
}

func fbDetailUpdates(selections []fbWatchSelection, detail httpentity.FBMatch) []fbQuoteUpdate {
	if detail.SaleStatus != nil && *detail.SaleStatus != 1 {
		return matchFBUpdates(selections, nil, true)
	}
	var rows []httpentity.FBSelectionQuote
	for _, g := range detail.Groups {
		if g.MarketType != 1005 || g.Period != 1001 {
			continue
		}
		for _, m := range g.Markets {
			if m.Line != "" {
				continue
			}
			for _, option := range m.Options {
				rows = append(rows, httpentity.FBSelectionQuote{MarketID: m.ID, SaleStatus: m.SaleStatus, Option: &option})
			}
		}
	}
	return matchFBUpdates(selections, rows, true)
}

func (w *watch) dispatchFBQuotes(updates []fbQuoteUpdate, observed time.Time) {
	if !w.feedActive() || (w.mayInitiate != nil && !w.mayInitiate("")) {
		return
	}
	ids := make([]uint, 0, len(updates))
	for _, update := range updates {
		if len(update.asks) > 0 {
			ids = append(ids, update.id)
		}
	}
	if len(ids) == 0 {
		return
	}
	if w.yesno != nil {
		go w.yesno.OnFBQuotes(ids, observed)
	}
	if w.onextwo != nil {
		go w.onextwo.OnBookUpdate(ids[0], appcommon.PlatformFB, observed)
	}
}

func fbUpdates(selections []fbWatchSelection, rows []httpentity.FBSelectionQuote) []fbQuoteUpdate {
	return matchFBUpdates(selections, rows, false)
}

func matchFBUpdates(selections []fbWatchSelection, rows []httpentity.FBSelectionQuote, priceOnly bool) []fbQuoteUpdate {
	byKey := make(map[fbQuoteKey]*httpentity.FBSelectionQuote, len(rows))
	closed := make(map[int64]bool)
	for i := range rows {
		row := &rows[i]
		if row.PreviousID > 0 && row.PreviousID != row.MarketID {
			closed[row.PreviousID] = true
		}
		if row.Option == nil {
			if row.SaleStatus == nil || *row.SaleStatus != 1 {
				closed[row.MarketID] = true
			}
			continue
		}
		key := fbQuoteKey{row.MarketID, row.Option.Type}
		if _, duplicate := byKey[key]; duplicate {
			byKey[key] = nil
			continue
		}
		byKey[key] = row
	}
	updates := make([]fbQuoteUpdate, 0, len(selections))
	for _, s := range selections {
		u := fbQuoteUpdate{fbWatchSelection: s, priceOnly: priceOnly}
		if row := byKey[fbQuoteKey{s.selection.MarketID, s.selection.Type}]; row != nil && !closed[s.selection.MarketID] {
			if priceOnly {
				if px, _, ok := fbPrice(row); ok {
					u.asks = []book.Level{{Price: px}}
				}
			} else {
				u.asks, u.minQty = fbAsk(row)
			}
		}
		updates = append(updates, u)
	}
	return updates
}

func fbPrice(row *httpentity.FBSelectionQuote) (float64, float64, bool) {
	if row.Option == nil || row.Option.Line != "" || row.SaleStatus == nil || *row.SaleStatus != 1 {
		return 0, 0, false
	}
	odds, err := row.Option.Odds.Float64()
	price := 1 / odds
	return price, odds, err == nil && book.ValidPrice(price)
}

func fbAsk(row *httpentity.FBSelectionQuote) ([]book.Level, float64) {
	price, odds, ok := fbPrice(row)
	minStake, minErr := row.MinStake.Float64()
	maxStake, maxErr := row.MaxStake.Float64()
	maxQty, minQty := maxStake*odds, minStake*odds
	if !ok || minErr != nil || maxErr != nil ||
		!(minQty >= 0 && maxQty >= minQty && maxQty > 0) || math.IsInf(maxQty, 0) {
		return nil, 0
	}
	return []book.Level{{Price: price, Size: maxQty}}, minQty
}
