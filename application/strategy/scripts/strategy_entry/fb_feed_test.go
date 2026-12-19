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
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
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

func TestFBHTTPQuotesReachSimulatedOrders(t *testing.T) {
	logger.NewLogger("fb-strategy-test", t.TempDir(), zap.ErrorLevel)
	for _, tc := range []struct {
		node       string
		triple     bool
		detailOnly bool
		block      string
	}{{"ALL", false, false, ""}, {"PRED", false, false, ""}, {"ALL", true, false, ""}, {"PRED", true, false, ""},
		{"ALL", false, true, ""}, {"PRED", false, true, ""}, {"ALL", true, true, ""}, {"PRED", true, true, ""},
		{"ALL", false, false, "fb_poly_jump_short_window"}, {"ALL", false, false, "fb_poly_rest_cost_limit"}} {
		name := tc.node + "/binary"
		if tc.triple {
			name = tc.node + "/triple"
		}
		if tc.detailOnly {
			name += "/no-currency"
		}
		if tc.block != "" {
			name += "/" + tc.block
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
				e := NewEntry(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, api, fbTestExecutor{})
				params := defaultParams()
				params.MaxCost, params.MaxOrderQty = .9, 20
				params.FBMinStake = 1
				params.SimOrdersEnabled = true
				if tc.triple {
					params.OneX2YesMax = .9
				}
				e.paramBox.Store(params)
				e.fbUserBox.Store(FBUserSession{Token: "test-token", APIBase: "https://api.example"})
				w := newWatch(t.Context(), e, g)
				// synctest 内不能访问真实网络；模拟报价与发单之间的开盘检查也要隔离。
				w.Ops.FBSaleOpen = func(int, map[string]any) (bool, error) { return true, nil }
				var notices [][]notification.FieldPair
				if tc.block != "" {
					w.Ops.FBPolyJumpEnabled = func() bool { return strings.HasPrefix(tc.block, "fb_poly_jump_") }
					w.Ops.FBPolyRESTEnabled = func() bool { return strings.HasPrefix(tc.block, "fb_poly_rest_") }
					w.Ops.FBPolyJumpCheck = func(_ int, _ bool, detail map[string]any) string { detail["delta"] = .27; return tc.block }
					w.Ops.FBPolyRESTCheck = func(_ watchgroup.FBPolyOrderCheck, detail map[string]any) string {
						detail["rechecked_cost"] = .98
						return tc.block
					}
					w.Ops.NotifyPrefireBlocked = func(_ context.Context, _ string, fields []notification.FieldPair) error {
						notices = append(notices, fields)
						return nil
					}
				}
				if tc.triple {
					w.Books.ApplyPolyBook("yes-draw", nil, []book.Level{{Price: .2, Size: 100}}, .01, 1, time.Now())
				} else {
					w.Books.ApplyPolyBook("no-ars", nil, []book.Level{{Price: .3, Size: 100}}, .01, 1, time.Now())
				}
				opps, orders := &fbStrategyOpps{}, &fbStrategyOrders{}
				w.Ops.OppRepo = func() repository.ArbBinaryOpportunityRepo { return opps }
				w.Ops.OrderRepo = func() repository.ArbBinaryOrderRepo { return orders }
				w.Ops.SendOnOutcome = func(_ int, _ bool, _ float64, qty float64, _ uint8) (watchgroup.SendResult, error) {
					return watchgroup.SendResult{Fill: qty}, nil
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
				} else if len(api.request) != 3 || len(api.matchRequests) != 1 || api.matchRequests[0] != 42 {
					t.Fatalf("incorrect quote requests: %v %v", api.request, api.matchRequests)
				}
				if tc.block != "" {
					if len(orders.rows) != 0 || e.OrderCount() != 0 || len(notices) != 1 {
						t.Fatalf("blocked opportunity: orders=%d slots=%d notices=%d", len(orders.rows), e.OrderCount(), len(notices))
					}
					found := false
					for _, opp := range opps.rows {
						if opp.ExtData != nil && strings.Contains(*opp.ExtData, tc.block) {
							found = true
							var data map[string]any
							if err := json.Unmarshal([]byte(*opp.ExtData), &data); err != nil {
								t.Fatal(err)
							}
							if data["selected_for_order"] != true || data["ordered"] != false || data["risk_detail"] == nil || data["blocked_at_ms"] == nil || data["order_qty"] == nil {
								t.Fatalf("incomplete block audit: %v", data)
							}
						}
					}
					if !found {
						t.Fatal("blocked opportunity was not saved")
					}
					fields := map[string]string{}
					for _, field := range notices[0] {
						fields[field.Key] = field.Value
					}
					if fields["skip_order_reason"] != tc.block || fields["map_key"] != mk || fields["结果"] != "两腿均未下单" {
						t.Fatalf("unexpected Lark notice: %v", fields)
					}
					if err := e.refreshFBQuotes(t.Context(), []*watch{w}, req); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if len(notices) != 1 || len(orders.rows) != 0 {
						t.Fatal("duplicate notice or unexpected order")
					}
					return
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
					wantSim := 1
					if strings.EqualFold(o.Platform, "FB") {
						wantSim = 0
					}
					if o.IsSim != wantSim || !okStatus || sameFill || o.TradeQty.IsZero() || o.ArbOppNo != orders.rows[0].ArbOppNo {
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
					t.Fatal("live execution mode was not saved or did not consume one order slot")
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
	ended := 0
	api := &fbStrategyAPI{detailOnly: true, details: httpentity.FBMatch{ID: 42, MatchStatus: &ended}}
	e := NewEntry(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, api, fbTestExecutor{})
	mk := "v1|ended"
	w := &watch{Watch: &watchgroup.Watch{Ctx: t.Context(), MapKey: mk}, fbSelections: []fbWatchSelection{{
		selection: httpentity.FBSelection{MatchID: 42},
	}}}
	_, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.watches[mk] = &running{cancel: cancel, done: make(chan struct{}), mapKey: mk, ws: w}
	if err := e.refreshFBQuotes(t.Context(), []*watch{w}, nil); err != nil {
		t.Fatal(err)
	}
	kept := e.omitEndedGroups([]group{{MapKey: mk}, {MapKey: "v1|live"}})
	if len(kept) != 1 || kept[0].MapKey != "v1|live" {
		t.Fatalf("omit ended = %+v", kept)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.watches[mk]; ok {
		t.Fatal("ended match still in watches")
	}
	if _, ok := e.endedMapKeys[mk]; !ok {
		t.Fatal("ended map key not recorded")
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
