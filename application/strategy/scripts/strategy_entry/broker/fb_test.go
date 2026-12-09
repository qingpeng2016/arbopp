package broker

import (
	"context"
	"math"
	"testing"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

type stubFBExecutor struct {
	last    httpentity.FBPlaceBetReq
	placeFn func(httpentity.FBPlaceBetReq) (httpentity.FBPlaceBetResp, error)
}

func (s *stubFBExecutor) Health(context.Context) (httpentity.FBExecutorHealthResp, error) {
	return httpentity.FBExecutorHealthResp{OK: true}, nil
}

func (s *stubFBExecutor) PlaceBet(_ context.Context, req httpentity.FBPlaceBetReq) (httpentity.FBPlaceBetResp, error) {
	s.last = req
	if s.placeFn != nil {
		return s.placeFn(req)
	}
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

func (s *stubFBExecutor) CalibrateFavorites(context.Context, []int64) (httpentity.FBCalibrateFavoritesResp, error) {
	return httpentity.FBCalibrateFavoritesResp{}, nil
}

func (s *stubFBExecutor) ListFavoriteMatchIDs(context.Context) (httpentity.FBFavoriteIDsResp, error) {
	return httpentity.FBFavoriteIDsResp{OK: true}, nil
}

func (s *stubFBExecutor) FavoriteMatch(context.Context, int64) (httpentity.FBFavoriteMatchResp, error) {
	return httpentity.FBFavoriteMatchResp{OK: true}, nil
}

func (s *stubFBExecutor) MarketLocked(context.Context, httpentity.FBMarketLockReq) (httpentity.FBMarketLockResp, error) {
	return httpentity.FBMarketLockResp{OK: true, Locked: false}, nil
}

func TestSendFBStakeBelowSiteMinRejected(t *testing.T) {
	cfg := `{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1,"decimal_odds":"3.63"}`
	oc := &persistententity.MarketOutcome{Platform: "FB", Config: &cfg}
	stub := &stubFBExecutor{}
	// netQty 7.26 / 3.63 → stake 2; executor returns STAKE_BELOW_MIN style reject
	stub.placeFn = func(req httpentity.FBPlaceBetReq) (httpentity.FBPlaceBetResp, error) {
		if req.Stake < 10 {
			return httpentity.FBPlaceBetResp{
				ClientOrderID: req.ClientOrderID,
				Status:        "REJECTED_PRECHECK",
				RejectCode:    "STAKE_BELOW_MIN",
				RejectReason:  "stake=2 < min_stake=10",
			}, nil
		}
		return httpentity.FBPlaceBetResp{Status: "DRY_RUN_READY", AcceptedStake: req.Stake, AcceptedOdds: 3.63}, nil
	}
	_, err := SendFB(context.Background(), stub, oc, true, 7.26, 0.275, FBSendOpts{DryRun: true})
	if err == nil || stub.last.Stake != 2 {
		t.Fatalf("err=%v stake=%v", err, stub.last.Stake)
	}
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

func TestSendFBIntegerStakeUsesActualPayout(t *testing.T) {
	cfg := `{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1,"decimal_odds":"2.47"}`
	oc := &persistententity.MarketOutcome{Platform: "FB", Config: &cfg}
	stub := &stubFBExecutor{}
	res, err := SendFB(context.Background(), stub, oc, true, 6, 1/2.47, FBSendOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if stub.last.Stake != 2.43 || math.Abs(res.Fill-6) > 1e-6 || res.OrderedQty != 0 {
		t.Fatalf("stake=%v fill=%v ordered=%v", stub.last.Stake, res.Fill, res.OrderedQty)
	}
}

func TestSendFBMinOddsFollowsLivePriceNotStaleConfig(t *testing.T) {
	cfg := `{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1,"decimal_odds":"2.63"}`
	oc := &persistententity.MarketOutcome{Platform: "FB", Config: &cfg}
	stub := &stubFBExecutor{}
	_, err := SendFB(context.Background(), stub, oc, true, 6, 1/2.47, FBSendOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if stub.last.MinOdds != 2.42 || stub.last.Stake != 2.43 {
		t.Fatalf("min_odds=%v stake=%v expected_odds=%v", stub.last.MinOdds, stub.last.Stake, stub.last.ExpectedOdds)
	}
}

func TestSendFBStakeMeetsMinForDryRun(t *testing.T) {
	cfg := `{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1,"decimal_odds":"3.63"}`
	oc := &persistententity.MarketOutcome{Platform: "FB", Config: &cfg}
	stub := &stubFBExecutor{}
	netQty := 40.0 // floor(40/3.63)=11 >= min_stake 10
	res, err := SendFB(context.Background(), stub, oc, true, netQty, 0.275, FBSendOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if stub.last.Stake < 10 || res.Fill <= 0 {
		t.Fatalf("stake=%v fill=%v", stub.last.Stake, res.Fill)
	}
}
