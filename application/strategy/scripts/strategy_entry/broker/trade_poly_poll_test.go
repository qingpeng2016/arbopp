package broker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	cryptoPredictionEnum "github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

type polyPollStub struct {
	httprepo.PolymarketRepo
	gets   atomic.Int32
	orders []httpentity.OpenOrder
	trades []httpentity.Trade
	place  func() (*httpentity.PlaceOrderResp, error)
}

func (s *polyPollStub) PlaceOrder(context.Context, httpentity.PlaceOrderReq, httpentity.PolymarketAccount) (*httpentity.PlaceOrderResp, error) {
	if s.place != nil {
		return s.place()
	}
	return &httpentity.PlaceOrderResp{OrderID: "0xpoly", Status: "delayed"}, nil
}

func (s *polyPollStub) GetOrderById(context.Context, httpentity.GetOrderReq, httpentity.PolymarketAccount) (*httpentity.GetOrderResp, error) {
	i := int(s.gets.Add(1)) - 1
	if len(s.orders) == 0 {
		return &httpentity.GetOrderResp{}, nil
	}
	if i >= len(s.orders) {
		i = len(s.orders) - 1
	}
	return &httpentity.GetOrderResp{Order: s.orders[i]}, nil
}

func (s *polyPollStub) GetTrades(context.Context, httpentity.GetTradesReq, httpentity.PolymarketAccount) (*httpentity.GetTradesResp, error) {
	return &httpentity.GetTradesResp{Trades: s.trades}, nil
}

func TestSendPolyPollsUntilMatched(t *testing.T) {
	stub := &polyPollStub{orders: []httpentity.OpenOrder{
		{},
		{},
		{ID: "0xpoly", Status: cryptoPredictionEnum.OrderStatus("matched"), SizeMatched: "7.1"},
	}}
	start := time.Now()
	out, err := SendPoly(stub, PolyCreds{OK: true}, "token", 0.27, 6.4, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if out.Fill < 7.1-1e-9 || out.Fill > 7.1+1e-9 {
		t.Fatalf("fill=%v", out.Fill)
	}
	if out.PlatformOrderID != "0xpoly" {
		t.Fatalf("order id %s", out.PlatformOrderID)
	}
	if stub.gets.Load() < 3 {
		t.Fatalf("gets=%d", stub.gets.Load())
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("poll took too long: %s", time.Since(start))
	}
}

func TestSendPolyUnmatchedStops(t *testing.T) {
	stub := &polyPollStub{orders: []httpentity.OpenOrder{
		{ID: "0xdead", Status: cryptoPredictionEnum.OrderStatus("unmatched"), SizeMatched: "0"},
	}}
	out, err := SendPoly(stub, PolyCreds{OK: true}, "token", 0.26, 6.4, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if out.Fill != 0 {
		t.Fatalf("fill=%v", out.Fill)
	}
	if stub.gets.Load() != 1 {
		t.Fatalf("gets=%d", stub.gets.Load())
	}
}

func TestSendPolyPlaceErrorStillPollsFill(t *testing.T) {
	stub := &polyPollStub{
		place: func() (*httpentity.PlaceOrderResp, error) {
			return nil, errors.New(`FAK body: {"error":"no orders found","orderID":"0xfilled"}`)
		},
		orders: []httpentity.OpenOrder{
			{ID: "0xfilled", Status: cryptoPredictionEnum.OrderStatus("matched"), SizeMatched: "6.4"},
		},
	}
	out, err := SendPoly(stub, PolyCreds{OK: true}, "token", 0.26, 6.4, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if out.PlatformOrderID != "0xfilled" || out.Fill < 6.4-1e-9 {
		t.Fatalf("id=%s fill=%v", out.PlatformOrderID, out.Fill)
	}
}

func TestPolyPollFillTimesOutWithoutTerminal(t *testing.T) {
	stub := &polyPollStub{orders: []httpentity.OpenOrder{{Status: cryptoPredictionEnum.OrderStatus("delayed")}}}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	fill, terminal := polyPollFill(ctx, stub, PolyCreds{OK: true}, "token", "0xpending")
	if terminal || fill != 0 {
		t.Fatalf("terminal=%v fill=%v", terminal, fill)
	}
}

func TestPolyPollFillUsesTradesWhenOrderEmpty(t *testing.T) {
	stub := &polyPollStub{
		orders: []httpentity.OpenOrder{{}},
		trades: []httpentity.Trade{{TakerOrderID: "0xtrade", Size: "7.1", Price: "0.27"}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()
	fill, terminal := polyPollFill(ctx, stub, PolyCreds{OK: true}, "token", "0xtrade")
	if terminal || fill < 7.1-1e-9 {
		t.Fatalf("terminal=%v fill=%v", terminal, fill)
	}
}
