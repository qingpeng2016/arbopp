package strategyentry

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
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
	quotes        []httpentity.FBSelectionQuote
	details       httpentity.FBMatch
	detailOnly    bool
	matchRequests []int64
	request       []httpentity.FBSelection
	err           error
}

func (f *fbStrategyAPI) GetSession(context.Context) (httpentity.FBSession, error) {
	return httpentity.FBSession{}, nil
}

func (f *fbStrategyAPI) HasQuoteCurrency() bool { return !f.detailOnly }

func (f *fbStrategyAPI) GetMatchDetail(_ context.Context, _ httpentity.FBSession, id int64) (httpentity.FBMatch, error) {
	f.matchRequests = append(f.matchRequests, id)
	return f.details, f.err
}

func (f *fbStrategyAPI) GetSelectionQuotes(_ context.Context, _ httpentity.FBSession, req []httpentity.FBSelection) ([]httpentity.FBSelectionQuote, error) {
	f.request = req
	return f.quotes, f.err
}

type fbTestExecutor struct{}

func (fbTestExecutor) Health(context.Context) (httpentity.FBExecutorHealthResp, error) {
	return httpentity.FBExecutorHealthResp{OK: true}, nil
}

func (fbTestExecutor) PlaceBet(_ context.Context, req httpentity.FBPlaceBetReq) (httpentity.FBPlaceBetResp, error) {
	now := time.Now().UnixMilli()
	return httpentity.FBPlaceBetResp{
		ClientOrderID:   req.ClientOrderID,
		Status:          "DRY_RUN_READY",
		AcceptedOdds:    req.ExpectedOdds,
		AcceptedStake:   req.Stake,
		PotentialPayout: req.Stake * req.ExpectedOdds,
		Timing:          httpentity.FBPlaceBetTiming{RecvMS: now, KnownMS: now, ExchangeMS: now},
	}, nil
}

func (fbTestExecutor) GetOrderStatus(context.Context, string) (httpentity.FBOrderStatusResp, error) {
	return httpentity.FBOrderStatusResp{}, nil
}

func (fbTestExecutor) PrewarmMatch(context.Context, httpentity.FBPrewarmReq) error { return nil }

func (fbTestExecutor) ListFavoriteMatchIDs(context.Context) (httpentity.FBFavoriteIDsResp, error) {
	return httpentity.FBFavoriteIDsResp{OK: true}, nil
}

func (fbTestExecutor) FavoriteMatch(context.Context, int64) (httpentity.FBFavoriteMatchResp, error) {
	return httpentity.FBFavoriteMatchResp{OK: true}, nil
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

type fbMonitorOrders struct {
	rows []*entity.MonitorOrder
}

func (r *fbMonitorOrders) BatchCreate(_ context.Context, _ *gorm.DB, rows []*entity.MonitorOrder) error {
	r.rows = append(r.rows, rows...)
	return nil
}

func TestFBHTTPQuotesReachSimulatedOrders(t *testing.T) {
	testFBExecution(t, true)
}

func TestDirectFBExecutionWithStubbedExchanges(t *testing.T) {
	testFBExecution(t, false)
}

func testFBExecution(t *testing.T, sim bool) {
	t.Helper()
	logger.NewLogger("fb-strategy-test", t.TempDir(), zap.ErrorLevel)
	for _, tc := range []struct {
		node       string
		triple     bool
		detailOnly bool
	}{{"ALL", false, false}, {"PRED", false, false}, {"ALL", true, false}, {"PRED", true, false},
		{"ALL", false, true}, {"PRED", false, true}, {"ALL", true, true}, {"PRED", true, true}} {
		name := tc.node + "/binary"
		if tc.triple {
			name = tc.node + "/triple"
		}
		if tc.detailOnly {
			name += "/no-currency"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("RUN_NODE", tc.node)
			synctest.Test(t, func(t *testing.T) {
				defer func() {
					time.Sleep(9 * time.Second)
					synctest.Wait()
				}()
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
						Config: ptr(`{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1,"decimal_odds":"4"}`)},
					{ID: 5, MarketRowID: 2, Platform: "FB", PlatformMarketID: "42", PlatformMarketOutcomeID: "321:2", OutcomeType: "fb_odds", MapKey: &mk,
						Config: ptr(`{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":2,"decimal_odds":"3"}`)},
					{ID: 6, MarketRowID: 2, Platform: "FB", PlatformMarketID: "42", PlatformMarketOutcomeID: "321:3", OutcomeType: "fb_odds", MapKey: &mk,
						Config: ptr(`{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":3,"decimal_odds":"3"}`)},
					{ID: 7, MarketRowID: 2, Platform: "FB", PlatformMarketID: "42", PlatformMarketOutcomeID: "322:1", OutcomeType: "fb_odds", MapKey: &mk,
						Config: ptr(`{"match_id":42,"market_id":322,"market_type":1005,"period":1002,"selection_type":1}`)},
				}}
				if !prepareFBOutcomes(&g) || len(g.Outcomes) != 6 || g.FBOutcomeKeys[4] != mk+"|arsenal" || g.FBOutcomeKeys[5] != mk+"|sunderland" {
					t.Fatalf("wrong FB mapping: %+v", g.FBOutcomeKeys)
				}
				open := 1
				api := &fbStrategyAPI{quotes: []httpentity.FBSelectionQuote{
					{MarketID: 321, SaleStatus: &open, MinStake: "1", MaxStake: "10", Option: &httpentity.FBOption{Type: 1, Odds: "4"}},
					// 三腿用例 Poly 0.20 最少 5 份，FB 赔率 3 需至少 11 CNY。
					{MarketID: 321, SaleStatus: &open, MinStake: "1", MaxStake: "12", Option: &httpentity.FBOption{Type: 2, Odds: "3"}},
				}}
				api.detailOnly = tc.detailOnly
				api.details = httpentity.FBMatch{ID: 42, Groups: []httpentity.FBMarketGroup{
					{MarketType: 1005, Period: 1001, Markets: []httpentity.FBMarket{
						{ID: 321, SaleStatus: &open, Options: []httpentity.FBOption{{Type: 1, Odds: "4"}, {Type: 2, Odds: "3"}}},
					}},
					{MarketType: 1005, Period: 1002, Markets: []httpentity.FBMarket{
						{ID: 321, SaleStatus: &open, Options: []httpentity.FBOption{{Type: 3, Odds: "1.5"}}},
					}},
				}}
				e := NewEntry(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, api, fbTestExecutor{}, nil)
				params := defaultParams()
				params.MaxCost, params.MaxOrderQty = .9, 20
				params.FBMinStake = 1
				params.SimOrdersEnabled = sim
				if tc.triple {
					params.OneX2YesMax = .9
				}
				e.paramBox.Store(params)
				e.fbUserBox.Store(FBUserSession{Token: "test-token", APIBase: "https://api.example"})
				w := newWatch(t.Context(), e, g)
				if tc.triple {
					w.Books.ApplyPolyBook("yes-draw", nil, []book.Level{{Price: .2, Size: 100}}, .01, 1, time.Now())
				} else {
					w.Books.ApplyPolyBook("no-ars", nil, []book.Level{{Price: .3, Size: 100}}, .01, 1, time.Now())
				}
				opps, orders, live := &fbStrategyOpps{}, &fbMonitorOrders{}, &fbStrategyOrders{}
				w.Ops.OppRepo = func() repository.ArbBinaryOpportunityRepo { return opps }
				w.Ops.OrderRepo = func() repository.ArbBinaryOrderRepo { return live }
				w.Ops.MonitorOrderRepo = func() repository.MonitorOrderRepo { return orders }
				var calls []string
				var callsMu sync.Mutex
				w.Ops.SendOnOutcome = func(i int, _ bool, _ float64, qty float64, _ uint8) (watchgroup.SendResult, error) {
					if sim {
						t.Error("simulation called live sender")
					}
					callsMu.Lock()
					calls = append(calls, w.Outcomes[i].Platform)
					callsMu.Unlock()
					return watchgroup.SendResult{Fill: qty}, nil
				}
				w.Ops.LatestPolyAsk = func(token string) (float64, float64, error) {
					callsMu.Lock()
					calls = append(calls, "ask")
					callsMu.Unlock()
					return .3, 100, nil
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
				if tc.detailOnly {
					if len(api.request) != 0 || len(api.matchRequests) != 1 || api.matchRequests[0] != 42 {
						t.Fatalf("expected only one match detail request: quotes=%v matches=%v", api.request, api.matchRequests)
					}
					if px, qty, live := w.Books.Ask("FB", "321:1"); px != .25 || !live || qty != 0 {
						t.Fatalf("price-only book = %v %v %v", px, qty, live)
					}
					if _, _, live := w.Books.Ask("FB", "321:3"); live {
						t.Fatal("half-time quote appeared in full-time book")
					}
				} else if len(api.request) != 3 || len(api.matchRequests) != 0 {
					t.Fatalf("incorrect quote requests: %v %v", api.request, api.matchRequests)
				}
				if !sim {
					callsMu.Lock()
					gotCalls := append([]string(nil), calls...)
					callsMu.Unlock()
					want := "FB,ask,POLYMARKET"
					if tc.triple {
						want = "FB,FB,POLYMARKET"
					}
					if tc.triple {
						sort.Strings(gotCalls)
						want = "FB,FB,POLYMARKET"
					} else {
						want = "FB,POLYMARKET"
					}
					if strings.Join(gotCalls, ",") != want || len(live.rows) != expected || len(orders.rows) != 0 {
						t.Fatalf("calls=%v want=%s live=%d monitor=%d", gotCalls, want, len(live.rows), len(orders.rows))
					}
					return
				}
				if len(live.rows) != 0 {
					t.Fatalf("simulation wrote %d live rows", len(live.rows))
				}
				if len(orders.rows) != expected {
					for _, opp := range opps.rows {
						if opp.ExtData != nil {
							t.Log(*opp.ExtData)
						}
					}
					t.Fatalf("wanted %d orders, got %d (%d hits)", expected, len(orders.rows), len(opps.rows))
				}
				line, healthy := fbHTTPHeartbeat(map[string]group{mk: g}, map[string]*fbHTTPStatus{mk: w.fbHTTP.Load()}, time.Now())
				if !healthy || !strings.Contains(line, "1/1 正常 | 可报价选项 2") {
					t.Fatalf("heartbeat=%q", line)
				}
				for _, o := range orders.rows {
					okStatus := o.Status == "FILLED" || (strings.EqualFold(o.Platform, "FB") && o.Status == "PARTIAL" && o.TradeQty.IsPositive())
					sameFill := !tc.triple && !o.TradeQty.Equal(orders.rows[0].TradeQty)
					if o.IsSim != 1 || !strings.HasPrefix(o.PlatformOrderID, "sim-") || !okStatus || sameFill || o.TradeQty.IsZero() || o.ArbOppNo != orders.rows[0].ArbOppNo {
						t.Fatalf("unexpected order %+v", o)
					}
				}
				found := false
				for _, opp := range opps.rows {
					if opp.ArbOppNo == orders.rows[0].ArbOppNo && opp.ExtData != nil && strings.Contains(*opp.ExtData, `"execution_mode":"sim"`) {
						found = true
					}
				}
				if !found || e.OrderCount() != 1 {
					t.Fatal("simulation mode was not saved or did not consume one order slot")
				}
				api.quotes = nil
				api.details.Groups = []httpentity.FBMarketGroup{}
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
				api.err = httprepo.ErrFBRateLimited
				if err := e.refreshFBQuotes(t.Context(), []*watch{w}, req); !errors.Is(err, httprepo.ErrFBRateLimited) {
					t.Fatalf("expected rate limit: %v", err)
				}
				line, healthy = fbHTTPHeartbeat(map[string]group{mk: g}, map[string]*fbHTTPStatus{mk: w.fbHTTP.Load()}, time.Now())
				if healthy || !strings.Contains(line, "0/1 有异常") || !strings.Contains(line, "HTTP 429 限流") {
					t.Fatalf("failure heartbeat=%q", line)
				}
			})
		})
	}
}

func TestEndedFBMatchDropsWatch(t *testing.T) {
	if logger.GetLogger() == nil {
		logger.NewLogger("fb-ended-test", t.TempDir(), zap.ErrorLevel)
	}
	for _, tc := range []struct {
		name       string
		detailOnly bool
	}{{name: "detail feed", detailOnly: true}, {name: "batch feed background check"}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ended := 0
				api := &fbStrategyAPI{detailOnly: tc.detailOnly, details: httpentity.FBMatch{ID: 42, MatchStatus: &ended}}
				e := NewEntry(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, api, fbTestExecutor{}, nil)
				mk := "v1|ended"
				watchCtx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &watch{Watch: &watchgroup.Watch{Ctx: watchCtx, MapKey: mk}, fbSelections: []fbWatchSelection{{
					selection: httpentity.FBSelection{MatchID: 42},
				}}}
				e.watches[mk] = &running{cancel: cancel, done: make(chan struct{}), mapKey: mk, ws: w}
				if tc.detailOnly {
					if err := e.refreshFBQuotes(t.Context(), []*watch{w}, nil); err != nil {
						t.Fatal(err)
					}
				} else {
					ctx, stopPoll := context.WithCancel(t.Context())
					go e.pollEndedFBMatches(ctx)
					synctest.Wait()
					time.Sleep(fbMatchEndInterval)
					synctest.Wait()
					stopPoll()
				}
				kept := e.omitEndedGroups([]group{{MapKey: mk}, {MapKey: "v1|live"}})
				if len(kept) != 1 || kept[0].MapKey != "v1|live" || watchCtx.Err() == nil {
					t.Fatalf("ended match was not retired: remaining=%+v context=%v", kept, watchCtx.Err())
				}
				e.mu.Lock()
				defer e.mu.Unlock()
				if _, ok := e.watches[mk]; ok {
					t.Fatal("ended match still in watches")
				}
				if _, ok := e.endedMapKeys[mk]; !ok {
					t.Fatal("ended map key not recorded")
				}
			})
		})
	}
}

func TestFBQuoteSelectionLimits(t *testing.T) {
	open := 1
	q := httpentity.FBSelectionQuote{MarketID: 321, SaleStatus: &open, MinStake: json.Number("2.5"), MaxStake: json.Number("7.5"), Option: &httpentity.FBOption{Type: 1, Odds: "2.5"}}
	asks, minQty := fbAsk(&q)
	wantMin := 2.5 * 2.5
	if len(asks) != 1 || math.Abs(asks[0].Price-.4) > 1e-10 || asks[0].Size != 18.75 || math.Abs(minQty-wantMin) > 1e-9 {
		t.Fatalf("asks=%v min=%f want %f", asks, minQty, wantMin)
	}
	q.Option.Odds = "-999"
	if asks, _ := fbAsk(&q); len(asks) > 0 {
		t.Fatalf("closed odds created levels: %v", asks)
	}
}

func TestOmitFBSaleClosedGroups(t *testing.T) {
	config := `{"match_id":42,"market_id":100,"market_type":1005,"period":1001,"selection_type":1}`
	closed := group{
		MapKey: "v1|closed",
		Outcomes: []entity.MarketOutcome{{
			Platform:                "FB",
			Config:                  &config,
			PlatformMarketID:        "42",
			PlatformMarketOutcomeID: "100:1",
		}},
	}
	open := group{MapKey: "v1|open", Outcomes: closed.Outcomes}
	e := &Entry{fbSaleGate: &fbSaleGate{closed: map[string]bool{closed.MapKey: true}}}
	got := e.omitFBSaleClosedGroups([]group{closed, open})
	if len(got) != 1 || got[0].MapKey != open.MapKey {
		t.Fatalf("groups after filtering=%v", got)
	}
}
