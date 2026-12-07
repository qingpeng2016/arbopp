package broker

import (
	"context"
	"testing"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

type stubFBExecutor struct {
	last httpentity.FBPlaceBetReq
}

func (s *stubFBExecutor) Health(context.Context) (httpentity.FBExecutorHealthResp, error) {
	return httpentity.FBExecutorHealthResp{OK: true}, nil
}

func (s *stubFBExecutor) PlaceBet(_ context.Context, req httpentity.FBPlaceBetReq) (httpentity.FBPlaceBetResp, error) {
	s.last = req
	return httpentity.FBPlaceBetResp{
		ClientOrderID:   req.ClientOrderID,
		Status:          "DRY_RUN_READY",
		AcceptedOdds:    req.ExpectedOdds,
		AcceptedStake:   req.Stake,
		PotentialPayout: req.Stake * req.ExpectedOdds,
	}, nil
}

func (s *stubFBExecutor) GetOrderStatus(context.Context, string) (httpentity.FBOrderStatusResp, error) {
	return httpentity.FBOrderStatusResp{}, nil
}

func (s *stubFBExecutor) PrewarmMatch(context.Context, httpentity.FBPrewarmReq) error {
	return nil
}

func TestSendFBDryRunMapsFill(t *testing.T) {
	cfg := `{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1,"decimal_odds":"4"}`
	oc := &persistententity.MarketOutcome{Platform: "FB", Config: &cfg}
	stub := &stubFBExecutor{}
	res, err := SendFB(context.Background(), stub, oc, true, 8, 0.25, FBSendOpts{DryRun: true, MapKey: "mk"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Fill != 8 || !stub.last.DryRun || stub.last.Stake != 2 || stub.last.MapKey != "mk" {
		t.Fatalf("fill=%v req=%+v", res.Fill, stub.last)
	}
}