package strategyentry

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
)

func initRepairTestLogger(t *testing.T) {
	t.Helper()
	if logger.GetLogger() == nil {
		logger.NewLogger("repair-test", t.TempDir(), zap.ErrorLevel)
	}
}

func repairBook() *httpentity.OrderBookResponse {
	return &httpentity.OrderBookResponse{
		Market: "market", AssetID: "token", Timestamp: strconv.FormatInt(time.Now().UnixMilli(), 10),
		TickSize: "0.01", MinOrderSize: "5", NegRisk: true,
		Asks: []httpentity.OrderBookEntry{{Price: "0.50", Size: "50"}, {Price: "0.42", Size: "5"}, {Price: "0.41", Size: "2"}},
		Bids: []httpentity.OrderBookEntry{{Price: "0.10", Size: "50"}, {Price: "0.38", Size: "5"}, {Price: "0.40", Size: "2"}},
	}
}

func TestRepairProtection(t *testing.T) {
	limits := repairLimits{lossUSD: 0.6, slip: 0.04, notionalUSD: 4}
	b := repairBook()
	p, err := planRepair(b, true, 6.009, 3.6, 0.4, 500, limits)
	if err != nil || p.qty != 6 || p.price != 0.42 {
		t.Fatal(p, err)
	}
	p, err = planRepair(b, false, 6.009, 2.4, 0.4, 500, limits)
	if err != nil || p.qty != 6 || p.price != 0.38 {
		t.Fatal(p, err)
	}
	for _, l := range []repairLimits{{}, {0.20, 0.04, 4}, {0.60, 0.01, 4}, {0.6, 0.04, 2}} {
		if _, err = planRepair(b, true, 6, 3.6, 0.4, 500, l); err == nil {
			t.Fatalf("accepted %+v", l)
		}
	}
	for _, q := range []float64{4.99, 80} {
		if _, err = planRepair(b, true, q, 0.6*q, 0.4, 0, repairLimits{10, 0.3, 100}); err == nil {
			t.Fatal(q)
		}
	}
}

func TestRepairSignedBudget(t *testing.T) {
	b := repairBook()
	b.Asks = []httpentity.OrderBookEntry{{Price: "0.41", Size: "20"}}
	l := repairLimits{1, 0.05, 10}
	p, err := planRepair(b, true, 15.92, 9, 0.41, 500, l)
	if err != nil || p.signedPrice < 0.41 || math.Abs(p.signedPrice-6.53/15.92) > 1e-12 {
		t.Fatal(p, err)
	}
	l.notionalUSD = 6.529
	if _, err := planRepair(b, true, 15.92, 9, 0.41, 500, l); err == nil {
		t.Fatal("rounded amount exceeded budget")
	}
	l.notionalUSD = 10
	if _, err := planRepair(b, true, 15.92, 9, 0.36, 500, l); err == nil {
		t.Fatal("signed price exceeded slip")
	}
}

type repairStore struct {
	repository.ArbBinaryOrderRepo
	mu    sync.Mutex
	row   *entity.ArbBinaryOrder
	state string
}

func (s *repairStore) ClaimRepair(_ context.Context, _ string, _, _ uint, row *entity.ArbBinaryOrder) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row != nil {
		return false, nil
	}
	row.ID = 77
	s.row = row
	return true, nil
}

func (s *repairStore) UpdateFromHedgeAck(_ context.Context, id uint, _, _, _ float64, status, _, _, _ string) error {
	if id != 77 {
		return fmt.Errorf("unexpected row")
	}
	s.state = status
	return nil
}

func (s *repairStore) MarkNotifySentByArbOppNo(context.Context, string) error {
	return nil
}

type repairPoly struct {
	httprepo.PolymarketRepo
	mu                   sync.Mutex
	buy, conflict, stale bool
	posDelay             int
	posUnavailable       int
	posHeld              float64
	posCalls             int
	placed               []httpentity.PlaceOrderReq
}

func (p *repairPoly) GetOrderById(_ context.Context, r httpentity.GetOrderReq, _ httpentity.PolymarketAccount) (*httpentity.GetOrderResp, error) {
	o := httpentity.OpenOrder{ID: r.OrderID, AssetID: "token", Market: "market", Side: "BUY", Status: "matched", Price: "0.43", SizeMatched: "6"}
	if r.OrderID == "old" && p.buy {
		o.Status = "canceled"
		o.SizeMatched = "0"
	}
	if r.OrderID == "new" {
		o.Status = "canceled"
		o.SizeMatched = "3"
	}
	return &httpentity.GetOrderResp{Order: o}, nil
}
func (p *repairPoly) GetTrades(context.Context, httpentity.GetTradesReq, httpentity.PolymarketAccount) (*httpentity.GetTradesResp, error) {
	r := &httpentity.GetTradesResp{}
	if !p.buy || p.conflict {
		r.Trades = []httpentity.Trade{{TakerOrderID: "old", AssetID: "token", Size: "6", Price: "0.40", Status: "CONFIRMED"}}
	}
	return r, nil
}
func (p *repairPoly) GetOrderBook(context.Context, httpentity.GetOrderBookRequest) (*httpentity.OrderBookResponse, error) {
	b := repairBook()
	if p.stale {
		b.Timestamp = "1"
	}
	return b, nil
}
func (*repairPoly) GetPolymarketFeeRate(context.Context, string, httpentity.PolymarketAccount) (string, error) {
	return "500", nil
}
func (*repairPoly) MarketProtocol(context.Context, string) (string, error) { return "v2", nil }
func (p *repairPoly) GetPositionsV2(context.Context, string, string) (*httpentity.GetMagicAccountPositionsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.posCalls++
	if p.posCalls <= p.posUnavailable {
		return &httpentity.GetMagicAccountPositionsResponse{Success: false}, nil
	}
	r := &httpentity.GetMagicAccountPositionsResponse{Success: true}
	if p.buy {
		return r, nil
	}
	held := 6.0
	if p.posHeld > 0 {
		held = p.posHeld
	}
	if p.posDelay > 0 && p.posCalls <= p.posDelay {
		return r, nil
	}
	r.Positions = []httpentity.Position{{TokenID: "token", ConditionID: "market", BalanceFloat: held}}
	return r, nil
}
func TestRepairPositionMismatch(t *testing.T) {
	r := &httpentity.GetMagicAccountPositionsResponse{Success: true, Positions: []httpentity.Position{{TokenID: "token", ConditionID: "market", BalanceFloat: 5}}}
	for _, fill := range []float64{0, 4, 6} {
		if positionMatches(r, "token", "market", fill) {
			t.Fatal("unexpected inventory accepted", fill)
		}
	}
	if positionMatches(nil, "token", "market", 0) {
		t.Fatal("nil inventory")
	}
	rounded := &httpentity.GetMagicAccountPositionsResponse{Success: true, Positions: []httpentity.Position{{TokenID: "token", ConditionID: "market", BalanceFloat: 16.6552}}}
	if !positionMatches(rounded, "token", "market", 16.655239) {
		t.Fatal("rounded data-api size rejected")
	}
	if !positionConflict(r, "token", "market", 4) {
		t.Fatal("extra inventory not treated as conflict")
	}
	if positionConflict(&httpentity.GetMagicAccountPositionsResponse{Success: true}, "token", "market", 6) {
		t.Fatal("missing sync treated as conflict")
	}
}
func (p *repairPoly) PlaceOrder(_ context.Context, r httpentity.PlaceOrderReq, _ httpentity.PolymarketAccount) (*httpentity.PlaceOrderResp, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.placed = append(p.placed, r)
	return &httpentity.PlaceOrderResp{OrderID: "new"}, nil
}

func TestRepairExecution(t *testing.T) {
	initRepairTestLogger(t)
	for _, tc := range []struct {
		direction, price string
		stale, conflict  bool
	}{
		{"BUY", "0.4200", false, false}, {"SELL", "0.3800", false, false},
		{"BUY", "", true, false}, {"BUY", "", false, true},
	} {
		t.Run(tc.direction+tc.price, func(t *testing.T) {
			p := &repairPoly{buy: tc.direction == "BUY", conflict: tc.conflict, stale: tc.stale}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/order/bet/list" {
					t.Error("unexpected FB submit")
				}
				st := 2
				if p.buy {
					st = 4
				}
				fmt.Fprintf(w, `{"code":0,"data":{"records":[{"id":"fb","st":%d,"sat":19.8,"od":2}]}}`, st)
			}))
			defer srv.Close()
			store := &repairStore{}
			e := &Entry{orderRepo: store, poly: p}
			l := repairLimits{0.6, 0.04, 4}
			e.paramBox.Store(Params{repair: l})
			fb := entity.ArbBinaryOrder{ID: 1, SideNo: 1, MapKey: "match", ArbOppNo: "pair", Platform: "FB", PlatformOrderID: "fb", Action: "BUY", StrategyType: "BINARY_YES_NO", StrategyMode: entity.StrategyModeWSTaker, OrderTrigger: "LOCAL", Status: "PENDING", SentAt: time.Now()}
			poly := fb
			poly.ID, poly.SideNo, poly.Platform, poly.PlatformOrderID, poly.TokenID, poly.Price = 2, 2, "POLYMARKET", "old", "token", decimal.NewFromFloat(0.40)
			rows := []*entity.ArbBinaryOrder{&poly, &fb}
			if f, _ := repairLegs(rows, time.Now()); f == nil {
				t.Fatal("eligible pair missed")
			}
			if f, _ := repairLegs(rows, time.Now().Add(time.Minute)); f != nil {
				t.Fatal("historical replay")
			}
			poly.IsSim = 1
			if f, _ := repairLegs(rows, time.Now()); f != nil {
				t.Fatal("sim order")
			}
			poly.IsSim = 0
			if !tc.stale && !tc.conflict {
				if p.buy {
					fb.Status, poly.Status, fb.TradeQty = "FILLED", "NO_FILL", decimal.NewFromInt(6)
				} else {
					fb.Status, poly.Status, poly.TradeQty = "ERROR", "FILLED", decimal.NewFromInt(6)
				}
			}
			var callers sync.WaitGroup
			for range 2 {
				callers.Go(func() {
					e.runRepair(&fb, &poly, l, FBUserSession{Token: "test", APIBase: srv.URL}, broker.PolyCreds{OK: true, Account: httpentity.PolymarketAccount{ProxyAddress: "wallet"}}, func(msg string) { t.Log(msg) })
				})
			}
			callers.Wait()
			if tc.price == "" {
				if len(p.placed) != 0 || store.row != nil {
					t.Fatal("unsafe order")
				}
				return
			}
			if len(p.placed) != 1 || store.state != "PARTIAL" || store.row.ArbOppNo != "repair-2" {
				t.Fatal(p.placed, store.state)
			}
			r := p.placed[0]
			if r.ClobProtocolVersion != "v2" || r.ProtectedUntil.IsZero() {
				t.Fatal("missing protected deadline or protocol")
			}
			if r.LimitPrice != tc.price || r.LimitSize != "6.0000" || string(r.Side) != tc.direction || r.IsMarket || !r.NegRisk || r.OrderType != "FAK" {
				t.Fatal(r)
			}
		})
	}
}

func TestRepairDelayedPosition(t *testing.T) {
	initRepairTestLogger(t)
	p := &repairPoly{posDelay: 2, posUnavailable: 1, posHeld: 6.004}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"records":[{"id":"fb","st":2,"sat":19.8,"od":2}]}}`)
	}))
	defer srv.Close()
	store := &repairStore{}
	e := &Entry{orderRepo: store, poly: p}
	l := repairLimits{0.6, 0.04, 4}
	e.paramBox.Store(Params{repair: l})
	fb := entity.ArbBinaryOrder{ID: 1, SideNo: 1, MapKey: "match", ArbOppNo: "pair", Platform: "FB", PlatformOrderID: "fb", Action: "BUY", StrategyType: "BINARY_YES_NO", StrategyMode: entity.StrategyModeWSTaker, OrderTrigger: "LOCAL", Status: "ERROR", SentAt: time.Now()}
	poly := fb
	poly.ID, poly.SideNo, poly.Platform, poly.PlatformOrderID, poly.TokenID, poly.Price, poly.Status, poly.TradeQty = 2, 2, "POLYMARKET", "old", "token", decimal.NewFromFloat(0.40), "FILLED", decimal.NewFromInt(6)
	e.runRepair(&fb, &poly, l, FBUserSession{Token: "test", APIBase: srv.URL}, broker.PolyCreds{OK: true, Account: httpentity.PolymarketAccount{ProxyAddress: "wallet"}}, func(msg string) { t.Log(msg) })
	if p.posCalls < 3 || len(p.placed) != 1 || store.row == nil || store.row.Action != "SELL" {
		t.Fatal(p.posCalls, p.placed, store.row)
	}
}
