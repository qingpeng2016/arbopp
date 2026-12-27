package legrepair

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var testLimits = limits{threshold: 1.01, maxAmount: 10, maxLoss: .50, maxSlip: .05, mismatch: .01}

func fill(o *order, qty, price float64) {
	o.TradeQty = decimal.NewFromFloat(qty)
	o.TradePrice = decimal.NewFromFloat(price)
	o.TradeAmount = o.TradeQty.Mul(o.TradePrice)
	o.Status = "FILLED"
	if qty == 0 {
		o.Status = "NO_FILL"
	} else if o.TradeQty.LessThan(o.Qty) {
		o.Status = "PARTIAL"
	}
}

func source(kind string, platforms ...string) []*order {
	var legs []*order
	for i, venue := range platforms {
		side := "YES"
		if entity.StrategyPayoutMultiplier(kind) == 2 || (kind == entity.StrategyTypeBinaryYesNo && i == 1) {
			side = "NO"
		}
		price := .30
		if side == "NO" && len(platforms) == 3 {
			price = .60
		}
		o := &order{ID: uint(i + 1), StrategyType: kind, Platform: venue, SideNo: uint8(i + 1), ArbOppNo: "source", MapKey: "match", TokenID: fmt.Sprint(i + 1),
			PlatformMarketOutcomeID: fmt.Sprint(100 + i), Side: side, Price: decimal.NewFromFloat(price), Qty: decimal.NewFromInt(20), PlatformOrderID: "confirmed",
			TimeList: entity.WithRepairVersion("{}"), Action: "BUY", OrderTrigger: entity.OrderTriggerLocal, StrategyMode: entity.StrategyModeWSTaker}
		fill(o, 20, price)
		legs = append(legs, o)
	}
	return legs
}

func TestAllStrategiesAndDeficitPositions(t *testing.T) {
	for _, kind := range []string{entity.StrategyTypeBinaryYesNo, entity.StrategyTypeHandicapHalfYesNo, entity.StrategyTypeTotalHalfYesNo,
		entity.StrategyTypeOneX2YesTriple, entity.StrategyTypeOneX2NoTriple, entity.StrategyTypeOneX2VsHalfSpread2Leg,
		entity.StrategyTypeOneX2VsHalfSpread3Leg, entity.StrategyTypeOneX2NoVsHalfSpread3Leg} {
		t.Run(kind, func(t *testing.T) {
			venues := []string{"SXBET", "POLYMARKET"}
			if entity.StrategyLegCount(kind) == 3 {
				venues = append(venues, "POLYMARKET")
			}
			for i := range venues {
				for _, partial := range []float64{0, 6} {
					legs := source(kind, venues...)
					o := legs[i]
					fill(o, partial, o.Price.InexactFloat64())
					x, ok := inspect(legs, .01)
					if !ok {
						t.Fatalf("missed leg %d, fill %v", i, partial)
					}
					batch := x.plan(testLimits, map[uint]market{o.ID: {tick: .01, ask: .5, minSize: 5}})
					if len(batch) != 1 || batch[0].row.SideNo != o.SideNo || batch[0].row.Side != o.Side || batch[0].row.TokenID != o.TokenID || batch[0].row.Qty.InexactFloat64() != 20-partial || batch[0].row.Price.InexactFloat64() >= .5 {
						t.Fatalf("leg %d partial=%v batch=%+v", i, partial, batch)
					}
				}
			}
		})
	}
}

func TestEgyptTripleReplay(t *testing.T) {
	legs := source(entity.StrategyTypeOneX2YesTriple, "POLYMARKET", "FB", "POLYMARKET")
	for i, o := range legs {
		o.Qty = decimal.RequireFromString("18.88679245")
		o.Price = decimal.NewFromFloat([]float64{.23, .15503876, .53}[i])
	}
	fill(legs[0], 0, 0)
	fill(legs[1], 18.88679245, .15503876)
	fill(legs[2], 20.921569, .51)
	x, ok := inspect(legs, .01)
	if !ok {
		t.Fatal("Egypt exposure missed")
	}
	batch := x.plan(testLimits, map[uint]market{1: {tick: .01, ask: .35, minSize: 5, negRisk: true}})
	if len(batch) != 1 || !batch[0].negRisk || batch[0].row.SideNo != 1 || batch[0].row.Price.InexactFloat64() != .28 || batch[0].row.Qty.InexactFloat64() != 18.75 {
		t.Fatalf("plan=%+v", batch)
	}
	if loss := x.paid + batch[0].stake - 18.75; loss > .50 {
		t.Fatal(loss)
	}
	t.Logf("source cost %.6f, offline maker %.2f @ %.2f, worst PnL %.6f", x.paid, 18.75, .28, 18.75-x.paid-batch[0].stake)
}

func TestTwoMissingAndInvalidSources(t *testing.T) {
	legs := source(entity.StrategyTypeOneX2YesTriple, "POLYMARKET", "FB", "POLYMARKET")
	fill(legs[0], 0, 0)
	fill(legs[2], 0, 0)
	x, ok := inspect(legs, .01)
	markets := map[uint]market{1: {tick: .01}, 3: {tick: .01}}
	batch := x.plan(testLimits, markets)
	if !ok || len(batch) != 2 || batch[0].stake+batch[1].stake > 10 || batch[0].row.ArbOppNo != batch[1].row.ArbOppNo || batch[0].row.ClientOrderID == batch[1].row.ClientOrderID {
		t.Fatalf("batch=%+v", batch)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(batch[0].row.TimeList), &meta); err != nil || meta["source_arb_opp_no"] != legs[0].ArbOppNo || meta["order_type"] != "GTC" || meta["post_only"] != true {
		t.Fatalf("repair metadata=%v err=%v", meta, err)
	}
	delete(markets, 3)
	if x.plan(testLimits, markets) != nil {
		t.Fatal("incomplete group must not be reserved")
	}
	for _, change := range []func(*order){
		func(o *order) { o.Status = "PENDING" }, func(o *order) { o.Status = "PENDING"; o.PlatformOrderID = "" },
		func(o *order) { o.IsSim = 1 }, func(o *order) { o.TimeList = "{}" }, func(o *order) { o.Status = "ERROR"; o.PlatformOrderID = ""; o.ErrMsg = "timeout" },
		func(o *order) { o.OrderTrigger = "RELAY_IN" }, func(o *order) { o.SideNo = 2 }, func(o *order) { o.TokenID = "" }, func(o *order) { o.StrategyType = "UNKNOWN" },
	} {
		o := *legs[0]
		change(&o)
		if _, ok := inspect([]*order{&o, legs[1], legs[2]}, .01); ok {
			t.Errorf("unsafe source %+v", o)
		}
	}
	fill(legs[1], 9, .30)
	if _, ok := inspect(legs, .01); ok {
		t.Error("partial FB must not trigger POLY")
	}
}
func TestMakerTickAndLimits(t *testing.T) {
	for _, tc := range []struct{ price, tick, want float64 }{{.6718840579710145, .01, .67}, {.6524, .001, .652}} {
		if got := floorToTick(tc.price, tc.tick); got != tc.want {
			t.Fatal(got)
		}
	}
	px, q := polyMaker(.77, 14.9425, .01, 5, .149425)
	if q <= 14 || q > 14.9425 || px > .77 || math.Abs(math.Floor(px*q*100+1e-9)/100/q-px) > 1e-8 {
		t.Fatalf("invalid signed amounts %v@%v", q, px)
	}
	if p, _ := polyMaker(.77, 4, .01, 5, .04); p != 0 {
		t.Fatal("minimum order ignored")
	}
	legs := source(entity.StrategyTypeBinaryYesNo, "FB", "POLYMARKET")
	fill(legs[1], 0, 0)
	x, _ := inspect(legs, .01)
	x.paid = 21
	if x.plan(testLimits, map[uint]market{2: {tick: .01}}) != nil {
		t.Fatal("loss cap ignored")
	}
	id := entity.RepairOrderNo(2)
	prior := map[string][]*order{id: {{ArbOppNo: "source", TimeList: fmt.Sprintf(`{"source_order_id":2}`), Status: "PENDING"}}}
	if !reserved(legs, prior) {
		t.Fatal("pending duplicated")
	}
	prior[id][0].Status = "ERROR"
	prior[id][0].ErrMsg = "minimum tick size rule"
	if reserved(legs, prior) {
		t.Fatal("retry not allowed")
	}
	prior[id] = append(prior[id], &order{ArbOppNo: "source", TimeList: fmt.Sprintf(`{"source_order_id":2,"repair_order_no":%q}`, id+"-retry-1"), Status: "ERROR"})
	if !reserved(legs, prior) {
		t.Fatal("repeated retry")
	}
}

type fakeOrders struct {
	repository.ArbBinaryOrderRepo
	claims  int
	result  string
	fill    float64
	blocked string
}

func (f *fakeOrders) MarkRepairBlockedByArbOppNo(ctx context.Context, no, reason string) error {
	f.blocked = no + ":" + reason
	return nil
}

func (f *fakeOrders) ClaimRepairs(ctx context.Context, l, r []*order) (bool, error) {
	f.claims++
	return f.claims == 1, nil
}
func (f *fakeOrders) UpdateFromHedgeAck(ctx context.Context, id uint, q, fee, px float64, st, msg, oid, cid string) error {
	f.result = st
	return nil
}
func (f *fakeOrders) UpdateFill(ctx context.Context, id uint, q, fee, px float64, st, msg string) error {
	f.result = st
	f.fill = q
	return nil
}

type fakePoly struct {
	httprepo.PolymarketRepo
	sent  []httpentity.PlaceOrderReq
	state string
}

func (f *fakePoly) GetOrderBook(ctx context.Context, req httpentity.GetOrderBookRequest) (*httpentity.OrderBookResponse, error) {
	return &httpentity.OrderBookResponse{TickSize: "0.01", MinOrderSize: "5", AssetID: req.TokenID, NegRisk: true, Asks: []httpentity.OrderBookEntry{{Price: "0.32", Size: "20"}}}, nil
}
func (f *fakePoly) PlaceOrder(ctx context.Context, req httpentity.PlaceOrderReq, _ httpentity.PolymarketAccount) (*httpentity.PlaceOrderResp, error) {
	f.sent = append(f.sent, req)
	return &httpentity.PlaceOrderResp{OrderID: "maker"}, nil
}
func (f *fakePoly) GetOrderById(ctx context.Context, r httpentity.GetOrderReq, a httpentity.PolymarketAccount) (*httpentity.GetOrderResp, error) {
	out := &httpentity.GetOrderResp{}
	out.Order.SizeMatched = "8"
	if f.state == "open" {
		out.Order.Status = "LIVE"
	} else {
		out.Order.Status = "CANCELED"
	}
	return out, nil
}
func TestPostOnlyClaimAndPartialLifecycle(t *testing.T) {
	logger.NewLogger("legrepair-test", t.TempDir(), zap.ErrorLevel)
	db, poly := &fakeOrders{}, &fakePoly{}
	s := NewSync(db, nil, nil, poly, nil)
	legs := source(entity.StrategyTypeOneX2YesTriple, "POLYMARKET", "FB", "POLYMARKET")
	fill(legs[0], 0, 0)
	fill(legs[2], 0, 0)
	x, _ := inspect(legs, .01)
	stub := "offline"
	a := accounts{"POLYMARKET": {APIKey: &stub, PrivateKeyEnc: &stub}}
	for i := 0; i < 2; i++ {
		if err := s.repair(t.Context(), x, testLimits, a); err != nil {
			t.Fatal(err)
		}
	}
	if len(poly.sent) != 2 || db.result != "PENDING" {
		t.Fatalf("sent=%v status=%s", len(poly.sent), db.result)
	}
	for _, r := range poly.sent {
		if !r.PostOnly || r.OrderType != "GTC" || !r.NegRisk || r.Side != "BUY" {
			t.Fatalf("bad maker request %+v", r)
		}
	}
	poly.state = "open"
	s.syncOrder(t.Context(), legs[0], a)
	if db.result != "PENDING" || db.fill != 8 {
		t.Fatal("open partial lost")
	}
	poly.state = "closed"
	s.syncOrder(t.Context(), legs[0], a)
	if db.result != "PARTIAL" || db.fill != 8 {
		t.Fatal("terminal partial lost")
	}
}

type fakeSX struct {
	httprepo.SxbetRepo
	sent []httpentity.SxbetPlaceOrderReq
}

func (f *fakeSX) GetUserFees(context.Context, httpentity.SxbetAccount) (*httpentity.SxbetUserFees, error) {
	fee := "0.01"
	return &httpentity.SxbetUserFees{MakerPayoutFee: &fee}, nil
}
func (f *fakeSX) GetOrderbookSnapshot(context.Context, string) (*httpentity.SxbetOrderbookV3, error) {
	return &httpentity.SxbetOrderbookV3{OutcomeOne: []httpentity.SxbetBookLevel{{PercentageOdds: "68000000000000000000"}}}, nil
}
func (f *fakeSX) PlaceGTCOrder(ctx context.Context, acc httpentity.SxbetAccount, r httpentity.SxbetPlaceOrderReq) (*httprepo.SxbetPlaceOrderResult, error) {
	f.sent = append(f.sent, r)
	return &httprepo.SxbetPlaceOrderResult{OrderID: "sx-maker"}, nil
}
func (f *fakeSX) GetOrderByID(context.Context, httpentity.SxbetAccount, string) (*httprepo.SxbetOrderFill, error) {
	return &httprepo.SxbetOrderFill{Status: "INACTIVE", FillQty: 3}, nil
}
func (f *fakeSX) GetFillsByOrderID(context.Context, httpentity.SxbetAccount, string) (*httprepo.SxbetOrderFill, error) {
	return &httprepo.SxbetOrderFill{NetPayoutQty: 10, AvgPrice: .30, FillQty: 3}, nil
}
func TestCrossSXPostOnlyDirectionStakeAndFill(t *testing.T) {
	logger.NewLogger("legrepair-sx", t.TempDir(), zap.ErrorLevel)
	db, sx := &fakeOrders{}, &fakeSX{}
	s := NewSync(db, nil, nil, nil, sx)
	legs := source(entity.StrategyTypeOneX2VsHalfSpread3Leg, "SXBET", "POLYMARKET", "POLYMARKET")
	legs[0].Side = "NO"
	fill(legs[0], 0, 0)
	x, ok := inspect(legs, .01)
	if !ok {
		t.Fatal("SX deficit missed")
	}
	stub := "offline"
	a := accounts{"SXBET": {APIKey: &stub, PrivateKeyEnc: &stub, ProxyAddress: &stub}}
	if err := s.repair(t.Context(), x, testLimits, a); err != nil {
		t.Fatal(err)
	}
	if len(sx.sent) != 1 {
		t.Fatalf("requests=%d", len(sx.sent))
	}
	req := sx.sent[0]
	shares := req.Quantity * (1 - .01*(1-req.Price)) / req.Price
	if req.BuyYes || !req.PostOnly || req.Price >= .32 || math.Abs(shares-20) > 1e-5 || req.MarketHash != "100" {
		t.Fatalf("bad SX order %+v shares=%g", req, shares)
	}
	s.syncOrder(t.Context(), legs[0], a)
	if db.result != "PARTIAL" || db.fill != 10 {
		t.Fatal("stake treated as shares")
	}
}

type scanOrders struct {
	fakeOrders
	rows, prior []*order
}

func (s *scanOrders) ListByStrategyType(context.Context, string) ([]*order, error) {
	return s.prior, nil
}
func (s *scanOrders) ListRepairSources(context.Context) ([]*order, error) { return s.rows, nil }

type scanLimits struct {
	repository.ConfigStrategyThresholdRepo
	enabled int64
}

func (s *scanLimits) List(context.Context, *gorm.DB, map[string]any, string, string) (int64, []entity.ConfigStrategyThreshold, error) {
	return 1, []entity.ConfigStrategyThreshold{{ConfigKey: "fb_poly_repair_enabled", Status: 1, ConfigValue: decimal.NewFromInt(s.enabled)}}, nil
}

type scanAccounts struct{ repository.AccountRepo }

func (scanAccounts) List(context.Context, *gorm.DB, map[string]any, string, string) (int64, []entity.Account, error) {
	stub := "offline"
	return 1, []entity.Account{{Platform: "POLYMARKET", APIKey: &stub, PrivateKeyEnc: &stub}}, nil
}
func TestScheduledRepairLifecycle(t *testing.T) {
	logger.NewLogger("legrepair-scan", t.TempDir(), zap.ErrorLevel)
	legs := source(entity.StrategyTypeOneX2VsHalfSpread3Leg, "SXBET", "POLYMARKET", "POLYMARKET")
	fill(legs[1], 6, .30)
	db, config, poly := &scanOrders{rows: legs}, &scanLimits{}, &fakePoly{}
	s := NewSync(db, scanAccounts{}, config, poly, nil)
	s.Run(t.Context())
	config.enabled = 1
	legs[1].TimeList = "{}"
	s.Run(t.Context())
	legs[1].TimeList = entity.WithRepairVersion("{}")
	legs[0].IsSim = 1
	s.Run(t.Context())
	legs[0].IsSim = 0
	if db.claims != 0 || len(poly.sent) != 0 {
		t.Fatal("disabled, historical or simulated source submitted")
	}
	s.Run(t.Context())
	if db.claims != 1 || len(poly.sent) != 1 || poly.sent[0].TokenID != legs[1].TokenID || parse(poly.sent[0].LimitSize) != 14 {
		t.Fatalf("wrong 5.3 repair: %+v", poly.sent)
	}
	db.prior = []*order{{ArbOppNo: legs[1].ArbOppNo, TimeList: fmt.Sprintf(`{"source_order_id":%d}`, legs[1].ID), Platform: "POLYMARKET", Status: "PENDING", PlatformOrderID: "maker", Qty: decimal.NewFromInt(14)}}
	poly.state = "open"
	s.Run(t.Context())
	if db.claims != 1 || db.fill != 8 || db.result != "PENDING" {
		t.Fatal("duplicate repair or partial fill lost")
	}
	config.enabled = 0
	poly.state = "closed"
	s.Run(t.Context())
	if db.result != "PARTIAL" || db.claims != 1 {
		t.Fatal("switch must not stop existing order reconciliation")
	}
}
