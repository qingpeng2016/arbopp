package strategyentry

import (
	"context"
	"errors"
	"testing"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/distributed"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ordertimelist"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestLoadMarketFeedMode(t *testing.T) {
	for _, tc := range []struct {
		text     string
		status   int
		wantHTTP bool
		wantErr  bool
	}{
		{text: "", status: 1},
		{text: "WS", status: 1},
		{text: " http ", status: 1, wantHTTP: true},
		{text: "HTTP", status: 0},
		{text: "other", status: 1, wantErr: true},
	} {
		repo := categoryThresholdRepo{rows: map[string]entity.ConfigStrategyThreshold{
			thresholdMarketFeedMode: {ConfigText: &tc.text, Status: tc.status},
		}}
		got, err := loadMarketFeedMode(t.Context(), repo)
		if got != tc.wantHTTP || (err != nil) != tc.wantErr {
			t.Errorf("loadMarketFeedMode(%q, %d) = %v, %v", tc.text, tc.status, got, err)
		}
	}
	if got, err := loadMarketFeedMode(t.Context(), categoryThresholdRepo{}); got || err != nil {
		t.Fatalf("missing mode must default to WS: %v, %v", got, err)
	}
}

type httpFeedPoly struct {
	httprepo.PolymarketRepo
	fail bool
}

func (c *httpFeedPoly) BatchGetOrderBooks(_ context.Context, req httpentity.BatchGetOrderBooksRequest) (*httpentity.BatchGetOrderBooksResponse, error) {
	if c.fail {
		return nil, errors.New("book request failed")
	}
	resp := &httpentity.BatchGetOrderBooksResponse{}
	for _, item := range req.Items {
		resp.OrderBooks = append(resp.OrderBooks, httpentity.OrderBookResponse{
			AssetID: item.TokenID, TickSize: "0.01", Asks: []httpentity.OrderBookEntry{{Price: "0.25", Size: "8"}},
		})
	}
	return resp, nil
}

type httpFeedPredict struct {
	httprepo.PredictRepo
}

func (httpFeedPredict) GetOrderbooks(context.Context, []string) ([]httpentity.PredictOrderbook, error) {
	return []httpentity.PredictOrderbook{{MarketID: 12, Bids: [][]float64{{0.35, 8}}, Asks: [][]float64{{0.4, 8}}}}, nil
}

func TestHTTPFeedImportsCurrentRoundAndPausesFailedPlatform(t *testing.T) {
	e := &Entry{poly: &httpFeedPoly{}, predict: httpFeedPredict{}, watches: make(map[string]*running)}
	e.httpFeed.Store(true)
	w := newWatch(t.Context(), e, group{MapKey: "match", Outcomes: []entity.MarketOutcome{
		{ID: 1, Platform: appcommon.PlatformPolymarket, YesTokenID: "yes", NoTokenID: "no"},
		{ID: 2, Platform: appcommon.PlatformPredict, PlatformMarketOutcomeID: "12"},
	}})
	w.httpFeed = true
	w.yesno, w.onextwo = nil, nil
	e.watches[w.MapKey] = &running{ws: w, httpFeed: true}
	lastWarn := make(map[string]time.Time)

	e.refreshHTTPBooks(t.Context(), lastWarn)
	poly, ok := w.Books.Get(appcommon.PlatformPolymarket, "yes")
	pred, okPred := w.Books.Get(appcommon.PlatformPredict, "12")
	if !ok || !poly.Live || len(poly.Asks) != 1 || poly.Asks[0].Price != 0.25 ||
		!okPred || !pred.Live || len(pred.Asks) != 1 || pred.Asks[0].Price != 0.4 {
		t.Fatalf("round missing live prices: POLY %+v, PREDICT %+v", poly, pred)
	}
	w.beginFireTimeline(time.Now().UnixMilli())
	if w.fireTimeline.TriggerKind != ordertimelist.TriggerHTTP {
		t.Fatalf("wrong trigger source: %+v", w.fireTimeline)
	}
	w.endFireTimeline()

	e.poly.(*httpFeedPoly).fail = true
	e.refreshHTTPBooks(t.Context(), lastWarn)
	poly, _ = w.Books.Get(appcommon.PlatformPolymarket, "yes")
	pred, _ = w.Books.Get(appcommon.PlatformPredict, "12")
	if poly.Live || !pred.Live {
		t.Fatalf("failed round left stale POLY live or discarded valid PREDICT")
	}
	e.httpFeed.Store(false)
	if w.feedActive() || len(e.httpBookSources()) != 0 {
		t.Fatal("old HTTP watcher remained active after changing mode")
	}
}

func TestHTTPMirrorAcceptsOnlyHTTPSnapshotsAndClearsOmittedBooks(t *testing.T) {
	e := &Entry{distributed: distributed.New(distributed.Config{}), watches: make(map[string]*running)}
	e.httpFeed.Store(true)
	w := newWatch(t.Context(), e, group{MapKey: "match", Outcomes: []entity.MarketOutcome{
		{ID: 1, Platform: appcommon.PlatformPolymarket, YesTokenID: "yes", NoTokenID: "no"},
	}})
	w.httpFeed = true
	e.watches[w.MapKey] = &running{ws: w, httpFeed: true}

	p := noderelay.BookPayload{MapKey: "match", Platform: appcommon.PlatformPolymarket,
		Kind: "poly_all_book", ID: "yes", Asks: []noderelay.Level{{Price: 0.25, Size: 8}}, TSUnixMs: time.Now().UnixMilli()}
	e.onRelayBook(p)
	if _, ok := w.Books.Get(appcommon.PlatformPolymarket, "yes"); ok {
		t.Fatal("WS mirror was applied in HTTP mode")
	}
	p.HTTPBooks = []noderelay.BookPayload{p}
	p.Kind = noderelay.BookHTTPRound
	e.onRelayBook(p)
	if b, ok := w.Books.Get(appcommon.PlatformPolymarket, "yes"); !ok || !b.Live {
		t.Fatalf("HTTP mirror failed to supply a live book: %+v", b)
	}
	p.HTTPBooks = nil
	e.onRelayBook(p)
	if b, _ := w.Books.Get(appcommon.PlatformPolymarket, "yes"); b.Live {
		t.Fatal("missing HTTP mirror response left old liquidity available")
	}
	e.httpFeed.Store(false)
	w.httpFeed = false
	p.HTTPBooks = []noderelay.BookPayload{{ID: "yes", Asks: p.Asks, TSUnixMs: p.TSUnixMs}}
	e.onRelayBook(p)
	if b, _ := w.Books.Get(appcommon.PlatformPolymarket, "yes"); b.Live {
		t.Fatal("HTTP mirror was applied in WS mode")
	}
}
