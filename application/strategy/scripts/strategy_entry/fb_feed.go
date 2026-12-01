package strategyentry

import (
	"context"
	"errors"
	"math"
	"sort"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"go.uber.org/zap"
)

const (
	fbPollInterval   = 3 * time.Second
	fbPollSelections = 18
	fbPollTimeout    = 4 * time.Second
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
	asks   []book.Level
	minQty float64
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
		for len(batch) < len(watches) {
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
		return err
	}
	// Count round trip time against the freshness window.
	observed := time.Now()
	rows, err := e.fb.GetSelectionQuotes(ctx, session, selections)
	if err != nil {
		for _, w := range watches {
			w.ApplyBookEvent(func() bool {
				w.Books.PausePlatform(appcommon.PlatformFB)
				return true
			})
		}
		return err
	}
	for _, w := range watches {
		if w.Ctx.Err() != nil {
			continue
		}
		updates := fbUpdates(w.fbSelections, rows)
		w.ApplyBookEvent(func() bool {
			for _, u := range updates {
				w.Books.ApplyFBQuote(u.bookID, u.asks, u.minQty, observed)
			}
			return true
		})
		w.dispatchFBQuotes(updates, observed)
	}
	return nil
}

func (w *watch) dispatchFBQuotes(updates []fbQuoteUpdate, observed time.Time) {
	if w.mayInitiate != nil && !w.mayInitiate("") {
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
		u := fbQuoteUpdate{fbWatchSelection: s}
		if row := byKey[fbQuoteKey{s.selection.MarketID, s.selection.Type}]; row != nil && !closed[s.selection.MarketID] {
			u.asks, u.minQty = fbAsk(row)
		}
		updates = append(updates, u)
	}
	return updates
}

func fbAsk(row *httpentity.FBSelectionQuote) ([]book.Level, float64) {
	if row.Option == nil || row.SaleStatus == nil || *row.SaleStatus != 1 {
		return nil, 0
	}
	odds, oddsErr := row.Option.Odds.Float64()
	minStake, minErr := row.MinStake.Float64()
	maxStake, maxErr := row.MaxStake.Float64()
	price := 1 / odds
	maxQty, minQty := maxStake*odds, minStake*odds
	if oddsErr != nil || minErr != nil || maxErr != nil || !book.ValidPrice(price) ||
		!(minQty >= 0 && maxQty >= minQty && maxQty > 0) || math.IsInf(maxQty, 0) {
		return nil, 0
	}
	return []book.Level{{Price: price, Size: maxQty}}, minQty
}
