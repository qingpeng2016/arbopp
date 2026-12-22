package orderfillsync

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestFBResult(t *testing.T) {
	fill, price, status, msg := fbResult(broker.FBOrderHit{Status: 5, Stake: 19.8, Odds: 1.34}, 4.02)
	if math.Abs(fill-4.02) > 1e-8 || math.Abs(price-1/1.34) > 1e-8 || status != "FILLED" || msg != "" {
		t.Fatal(fill, price, status, msg)
	}
	fill, _, status, msg = fbResult(broker.FBOrderHit{Status: 2, Stake: 33, Odds: 1.31, Reason: "危险事件"}, 6.55)
	if fill != 0 || status != "ERROR" || !strings.Contains(msg, "危险事件") {
		t.Fatal(fill, status, msg)
	}
	_, _, status, _ = fbResult(broker.FBOrderHit{Status: 4}, 6.55)
	if status != "PENDING" {
		t.Fatal(status)
	}
}

type pendingPoly struct {
	httprepo.PolymarketRepo
	order httpentity.OpenOrder
}

func (p pendingPoly) GetOrderById(context.Context, httpentity.GetOrderReq, httpentity.PolymarketAccount) (*httpentity.GetOrderResp, error) {
	return &httpentity.GetOrderResp{Order: p.order}, nil
}
func (pendingPoly) GetTrades(context.Context, httpentity.GetTradesReq, httpentity.PolymarketAccount) (*httpentity.GetTradesResp, error) {
	return &httpentity.GetTradesResp{}, nil
}

func TestPendingPolyUntilTerminal(t *testing.T) {
	if logger.GetLogger() == nil {
		logger.NewLogger("test", t.TempDir(), 2)
	}
	st, _ := yesno.OrderStatusFromSend(2, 5, context.DeadlineExceeded, watchgroup.SendResult{Pending: true})
	row := &entity.ArbBinaryOrder{Status: st, Platform: "POLYMARKET", PlatformOrderID: "oid"}
	if st != "PENDING" || allOrdersTerminal([]*entity.ArbBinaryOrder{row}) {
		t.Fatal(st)
	}
	for _, tc := range []struct {
		order httpentity.OpenOrder
		want  string
		apply bool
	}{
		{httpentity.OpenOrder{}, "PENDING", false},
		{httpentity.OpenOrder{Status: "delayed", SizeMatched: "2"}, "PENDING", false},
		{httpentity.OpenOrder{Status: "matched", SizeMatched: "0"}, "PENDING", false},
		{httpentity.OpenOrder{Status: "canceled", SizeMatched: "0"}, "NO_FILL", true},
		{httpentity.OpenOrder{Status: "canceled", SizeMatched: "2"}, "PARTIAL", true},
		{httpentity.OpenOrder{Status: "matched", SizeMatched: "5"}, "FILLED", true},
	} {
		s := Sync{poly: pendingPoly{order: tc.order}}
		fill, _, _, exch, err := s.queryFill(t.Context(), row, activeCreds{polyOK: true})
		_, status, apply := resolveFillUpdate(0, fill, 5, exch)
		if err != nil || status != tc.want || apply != tc.apply {
			t.Fatalf("%+v: %v %s %v", tc, err, status, apply)
		}
	}
}

type pendingSX struct {
	httprepo.SxbetRepo
	order, fills httprepo.SxbetOrderFill
}

func (p *pendingSX) GetOrderByID(context.Context, httpentity.SxbetAccount, string) (*httprepo.SxbetOrderFill, error) {
	return &p.order, nil
}
func (p *pendingSX) GetFillsByOrderID(context.Context, httpentity.SxbetAccount, string) (*httprepo.SxbetOrderFill, error) {
	return &p.fills, nil
}
func TestCrossSXRequiresTerminalNetFill(t *testing.T) {
	sx := &pendingSX{}
	s := &Sync{sxbet: sx}
	row := &entity.ArbBinaryOrder{ID: 11, MapKey: "m", ArbOppNo: "test", StrategyType: entity.StrategyTypeOneX2VsHalfSpread2Leg, StrategyMode: entity.StrategyModeWSTaker, Action: "BUY", OrderTrigger: entity.OrderTriggerLocal, TimeList: entity.WithRepairVersion("{}"), Platform: "SXBET", PlatformOrderID: "ioc"}
	sx.order.Status = "ACTIVE"
	sx.order.FillQty = 5
	sx.fills = httprepo.SxbetOrderFill{FillQty: 3, NetPayoutQty: 10, AvgPrice: .3}
	check := func(want string, expected float64) {
		t.Helper()
		q, _, _, st, err := s.queryFill(t.Context(), row, activeCreds{sxOK: true})
		got, status, apply := resolveFillUpdate(0, q, 20, st)
		if err != nil || got != expected || status != want || apply != (want != "PENDING") {
			t.Fatalf("got %g %s apply=%v %v", got, status, apply, err)
		}
	}
	check("PENDING", 0)
	sx.order.Status = "INACTIVE"
	check("PENDING", 0)
	sx.fills = httprepo.SxbetOrderFill{FillQty: 5, NetPayoutQty: 16, AvgPrice: .3125}
	check("PARTIAL", 16)
}
