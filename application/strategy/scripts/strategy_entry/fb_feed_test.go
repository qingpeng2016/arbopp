package strategyentry

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type fbStrategyAPI struct {
	httprepo.FBRepo
	quotes  []httpentity.FBSelectionQuote
	request []httpentity.FBSelection
	err     error
}

func (f *fbStrategyAPI) GetSession(context.Context) (httpentity.FBSession, error) {
	return httpentity.FBSession{}, nil
}

func (f *fbStrategyAPI) GetSelectionQuotes(_ context.Context, _ httpentity.FBSession, req []httpentity.FBSelection) ([]httpentity.FBSelectionQuote, error) {
	f.request = req
	return f.quotes, f.err
}

type fbStrategyOrders struct {
	repository.ArbBinaryOrderRepo
	rows []*entity.ArbBinaryOrder
	mu   sync.Mutex
}

func (r *fbStrategyOrders) BatchCreate(_ context.Context, _ *gorm.DB, rows []*entity.ArbBinaryOrder) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, rows...)
	return nil
}

type fbStrategyOpps struct {
	repository.ArbBinaryOpportunityRepo
	rows []*entity.ArbBinaryOpportunity
	mu   sync.Mutex
}

func (r *fbStrategyOpps) BatchCreate(_ context.Context, _ *gorm.DB, rows []*entity.ArbBinaryOpportunity) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, rows...)
	return nil
}

func TestFBHTTPQuotesReachSimulatedOrders(t *testing.T) {
	logger.NewLogger("fb-strategy-test", t.TempDir(), zap.ErrorLevel)
	for _, tc := range []struct {
		node   string
		triple bool
	}{{"ALL", false}, {"PRED", false}, {"ALL", true}, {"PRED", true}} {
		name := tc.node + "/binary"
		if tc.triple {
			name = tc.node + "/triple"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("RUN_NODE", tc.node)
			synctest.Test(t, func(t *testing.T) {
				ptr := func(s string) *string { return &s }
				mk := "v1|英超|epl-ars-sun-2026-11-21"
				start := ptr("2026-11-21 16:00:00")
				fixture := ptr("Arsenal FC vs Sunderland AFC")
				comp := ptr("英超")
				peer := func(id uint, name, code string) entity.MarketOutcome {
					return entity.MarketOutcome{ID: id, MarketRowID: 1, Platform: "POLYMARKET", OutcomeType: "moneyline", MapKey: &mk,
						OutcomeName: ptr(name), Competition: comp, Slug: ptr("epl-ars-sun-2026-11-21-" + code), YesTokenID: "yes-" + code, NoTokenID: "no-" + code}
				}
				g := group{MapKey: mk, MarketsByRowID: map[uint]entity.Market{
					1: {Name: fixture, EventStartTime: start},
					2: {Name: fixture, EventStartTime: start},
				}, Outcomes: []entity.MarketOutcome{
					peer(1, "Will Arsenal win?", "ars"), peer(2, "Will Sunderland win?", "sun"), peer(3, "Will the match end in a draw?", "draw"),
					{ID: 4, MarketRowID: 2, Platform: "FB", PlatformMarketID: "42", PlatformMarketOutcomeID: "321:1", OutcomeType: "fb_odds", MapKey: &mk,
						Config: ptr(`{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1}`)},
					{ID: 5, MarketRowID: 2, Platform: "FB", PlatformMarketID: "42", PlatformMarketOutcomeID: "321:2", OutcomeType: "fb_odds", MapKey: &mk,
						Config: ptr(`{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":2}`)},
					{ID: 6, MarketRowID: 2, Platform: "FB", PlatformMarketID: "42", PlatformMarketOutcomeID: "321:3", OutcomeType: "fb_odds", MapKey: &mk,
						Config: ptr(`{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":3}`)},
					{ID: 7, MarketRowID: 2, Platform: "FB", PlatformMarketID: "42", PlatformMarketOutcomeID: "322:1", OutcomeType: "fb_odds", MapKey: &mk,
						Config: ptr(`{"match_id":42,"market_id":322,"market_type":1005,"period":1002,"selection_type":1}`)},
				}}
				if !prepareFBOutcomes(&g) || len(g.Outcomes) != 6 || g.FBOutcomeKeys[4] != mk+"|arsenal" || g.FBOutcomeKeys[5] != mk+"|sunderland" {
					t.Fatalf("wrong FB mapping: %+v", g.FBOutcomeKeys)
				}
				open := 1
				api := &fbStrategyAPI{quotes: []httpentity.FBSelectionQuote{
					{MarketID: 321, SaleStatus: &open, MinStake: "1", MaxStake: "10", Option: &httpentity.FBOption{Type: 1, Odds: "4"}},
					{MarketID: 321, SaleStatus: &open, MinStake: "1", MaxStake: "10", Option: &httpentity.FBOption{Type: 2, Odds: "3"}},
				}}
				e := NewEntry(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, api)
				params := defaultParams()
				params.MaxCost, params.MinAmount, params.MaxAmount = .9, 1, 2
				if tc.triple {
					params.OneX2YesMax = .9
				}
				e.paramBox.Store(params)
				w := newWatch(t.Context(), e, g)
				if tc.triple {
					w.Books.ApplyPolyBook("yes-draw", nil, []book.Level{{Price: .2, Size: 100}}, .01, 1, time.Now())
				} else {
					w.Books.ApplyPolyBook("no-ars", nil, []book.Level{{Price: .3, Size: 100}}, .01, 1, time.Now())
				}
				opps, orders := &fbStrategyOpps{}, &fbStrategyOrders{}
				w.Ops.OppRepo = func() repository.ArbBinaryOpportunityRepo { return opps }
				w.Ops.OrderRepo = func() repository.ArbBinaryOrderRepo { return orders }
				w.Ops.SendOnOutcome = func(int, bool, float64, float64, uint8) (watchgroup.SendResult, error) {
					t.Error("mock combination entered the real or relay sender")
					return watchgroup.SendResult{}, errors.New("unexpected sender")
				}
				var req []httpentity.FBSelection
				for _, item := range w.fbSelections {
					req = append(req, item.selection)
				}
				if err := e.refreshFBQuotes(t.Context(), []*watch{w}, req); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				expected := 2
				if tc.triple {
					expected = 3
				}
				if len(api.request) != 3 || len(orders.rows) != expected {
					t.Fatalf("wanted 3 quote selections and %d orders, got %d selections and %d orders (%d hits)", expected, len(api.request), len(orders.rows), len(opps.rows))
				}
				for _, o := range orders.rows {
					if o.IsSim != 1 || o.Status != "FILLED" || !o.TradeQty.Equal(orders.rows[0].TradeQty) || o.TradeQty.IsZero() || o.ArbOppNo != orders.rows[0].ArbOppNo {
						t.Fatalf("unexpected mock order %+v", o)
					}
				}
				found := false
				for _, opp := range opps.rows {
					if opp.ArbOppNo == orders.rows[0].ArbOppNo && opp.ExtData != nil && strings.Contains(*opp.ExtData, `"execution_mode":"fb_mock"`) {
						found = true
					}
				}
				if !found || e.OrderCount() != 0 {
					t.Fatal("mock execution mode was not saved or consumed the live budget")
				}
				api.quotes = nil
				if err := e.refreshFBQuotes(t.Context(), []*watch{w}, req); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if _, _, live := w.Books.Ask("FB", "321:1"); live {
					t.Fatal("missing quote was not closed")
				}
				if len(orders.rows) != expected {
					t.Fatal("closed quotes produced new orders")
				}
			})
		})
	}
}

func TestFBQuoteSelectionLimits(t *testing.T) {
	open := 1
	q := httpentity.FBSelectionQuote{MarketID: 321, SaleStatus: &open, MinStake: json.Number("2.5"), MaxStake: json.Number("7.5"), Option: &httpentity.FBOption{Type: 1, Odds: "2.5"}}
	asks, minQty := fbAsk(&q)
	if len(asks) != 1 || math.Abs(asks[0].Price-.4) > 1e-10 || asks[0].Size != 18.75 || minQty != 6.25 {
		t.Fatalf("asks=%v min=%f", asks, minQty)
	}
	q.Option.Odds = "-999"
	if asks, _ := fbAsk(&q); len(asks) > 0 {
		t.Fatalf("closed odds created levels: %v", asks)
	}
}
