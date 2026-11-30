package distributed

import (
	"context"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

type captureOpportunityRepo struct {
	repository.ArbBinaryOpportunityRepo
	rows []*entity.ArbBinaryOpportunity
}

type captureRelayOrderRepo struct {
	repository.ArbBinaryOrderRepo
	rows []*entity.ArbBinaryOrder
}

func (r *captureRelayOrderRepo) BatchCreate(_ context.Context, _ *gorm.DB, list []*entity.ArbBinaryOrder) error {
	r.rows = append(r.rows, list...)
	return nil
}

func TestSaveInboundHedgeReusesInitiatorArbOppID(t *testing.T) {
	orders := &captureRelayOrderRepo{}
	opp := &captureOpportunityRepo{}
	d := InboundOrders{OppRepo: opp, OrderRepo: orders, SimOrders: true}
	cmd := noderelay.HedgeCmd{
		ArbID: "arb-test", ArbOppNo: "arb-test", MapKey: "mk", Platform: "POLYMARKET", BookID: "t1",
		BuyYes: true, Px: 0.5, Qty: 10, StrategyType: strategyTypeYesNo, SideNo: 1,
	}
	send := watchgroup.SendResult{Fill: 10, PlatformOrderID: "sim-x", ClientOrderID: "PRED-arb-test|t1"}
	if err := saveInboundHedge(t.Context(), d, "mk", cmd, send, nil, ""); err != nil {
		t.Fatal(err)
	}
	if len(opp.rows) != 0 {
		t.Fatalf("expected no new opportunity, got %d", len(opp.rows))
	}
	if len(orders.rows) != 1 {
		t.Fatalf("expected 1 order, got %d", len(orders.rows))
	}
	if orders.rows[0].ArbOppNo != "arb-test" {
		t.Fatalf("arb_opp_no=%q want arb-test", orders.rows[0].ArbOppNo)
	}
}

func TestSaveInboundHedgeResolvesByArbID(t *testing.T) {
	orders := &captureRelayOrderRepo{}
	opp := &captureOpportunityRepo{}
	mk := "mk"
	ext := `{"arb_id":"PRED-1","fire_stub":true}`
	opp.rows = []*entity.ArbBinaryOpportunity{{ID: 9, ArbOppNo: "PRED-1", MapKey: &mk, ExtData: &ext}}
	d := InboundOrders{OppRepo: opp, OrderRepo: orders, SimOrders: true}
	cmd := noderelay.HedgeCmd{
		ArbID: "PRED-1", ArbOppNo: "PRED-1", MapKey: "mk", Platform: "POLYMARKET", BookID: "t1",
		BuyYes: true, Px: 0.5, Qty: 10, StrategyType: strategyTypeYesNo, SideNo: 1,
	}
	send := watchgroup.SendResult{Fill: 10, PlatformOrderID: "sim-x"}
	if err := saveInboundHedge(t.Context(), d, "mk", cmd, send, nil, ""); err != nil {
		t.Fatal(err)
	}
	if len(opp.rows) != 1 {
		t.Fatalf("expected no new opportunity, got %d rows", len(opp.rows))
	}
	if orders.rows[0].ArbOppNo != "PRED-1" {
		t.Fatalf("arb_opp_no=%q want PRED-1", orders.rows[0].ArbOppNo)
	}
}
