package strategyentry

import (
	"context"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

type budgetExchange struct {
	httprepo.PolymarketRepo
	reqs []httpentity.PlaceOrderReq
}

func (e *budgetExchange) PlaceOrder(_ context.Context, req httpentity.PlaceOrderReq, _ httpentity.PolymarketAccount) (*httpentity.PlaceOrderResp, error) {
	e.reqs = append(e.reqs, req)
	return &httpentity.PlaceOrderResp{OrderID: req.TokenID}, nil
}
func (*budgetExchange) GetOrderById(_ context.Context, req httpentity.GetOrderReq, _ httpentity.PolymarketAccount) (*httpentity.GetOrderResp, error) {
	order := httpentity.OpenOrder{ID: req.OrderID, Status: "MATCHED", SizeMatched: "17.862745"}
	if req.OrderID == "draw" {
		order.Status = "CANCELED"
		order.SizeMatched = "0"
	}
	return &httpentity.GetOrderResp{Order: order}, nil
}
func (*budgetExchange) GetTrades(context.Context, httpentity.GetTradesReq, httpentity.PolymarketAccount) (*httpentity.GetTradesResp, error) {
	return &httpentity.GetTradesResp{}, nil
}

func TestEgyptLiveSenderBudgetWithOfflineExchange(t *testing.T) {
	t.Setenv("RUN_NODE", "ALL")
	exchange := &budgetExchange{}
	e := NewEntry(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, exchange, nil, nil, nil, nil, nil, nil, nil, nil)
	params := defaultParams()
	params.FBMinStake = 2
	params.MaxOrderAmount = 10
	params.PredictSlippage = .03
	e.paramBox.Store(params)
	e.credBox.Store(creds{polyOK: true})
	w := newWatch(t.Context(), e, group{MapKey: "Egypt", Outcomes: []entity.MarketOutcome{
		{ID: 1, Platform: "POLYMARKET", YesTokenID: "draw"},
		{ID: 2, Platform: "POLYMARKET", YesTokenID: "away", NoTokenID: "other"},
	}})
	chk := yesno.CheckOrderSize(yesno.OrderSizeCheckInput{
		Platforms: []string{"POLYMARKET", "FB", "POLYMARKET"}, BestAsks: []float64{.23, 1 / 6.45, .53}, AskSizes: []float64{20, 0, 496.47},
		PriceOnly: []bool{false, true, false}, AmountLimits: yesno.AmountLimitsFromOps(&w.Ops),
	})
	if !chk.OK || chk.Qty != 17.85 {
		t.Fatalf("size=%+v", chk)
	}
	w.Books.ApplyPolyBook("draw", nil, []book.Level{{Price: .23, Size: 20}}, .01, 0, time.Now())
	draw, err := w.sendLocalLeg(0, "POLYMARKET", true, .23, chk.Qty)
	if err != nil || draw.Fill != 0 || draw.PolyBuy == nil || draw.PolyBuy.Budget != 4.11 {
		t.Fatalf("draw=%+v err=%v", draw, err)
	}
	w.Books.ApplyPolyBook("away", nil, []book.Level{{Price: .51, Size: 418.16}}, .01, 0, time.Now())
	away, err := w.sendLocalLeg(1, "POLYMARKET", true, .53, chk.Qty)
	if err != nil || away.PolyBuy == nil || away.PolyBuy.Budget != 9.11 || away.Fill != 17.862745 {
		t.Fatalf("away=%+v err=%v", away, err)
	}
	if len(exchange.reqs) != 2 || exchange.reqs[0].LimitPrice != "0.2600" || exchange.reqs[0].LimitSize != "15.8100" || exchange.reqs[1].LimitPrice != "0.5600" || exchange.reqs[1].LimitSize != "16.2700" || exchange.reqs[1].OrderType != "FAK" {
		t.Fatalf("requests=%+v", exchange.reqs)
	}
	w.Books.ApplyPolyBook("other", nil, []book.Level{{Price: .59, Size: 500}}, .01, 0, time.Now())
	no, err := w.sendLocalLeg(1, "POLYMARKET", false, .59, chk.Qty)
	if err != nil || no.PolyBuy == nil || no.PolyBuy.Budget != 10 || exchange.reqs[2].TokenID != "other" {
		t.Fatalf("NO=%+v err=%v", no, err)
	}
}
