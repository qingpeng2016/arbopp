package distributed

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderoute"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

func TestLocalLegAndMissingRemoteRoute(t *testing.T) {
	runtime := New(Config{Node: "PRED"})
	runtime.profile.Store(&noderoute.Profile{LocalPlatform: "PREDICT"})
	calls := 0
	w := WatchExecution{
		Runtime:       runtime,
		Outcomes:      []entity.MarketOutcome{{Platform: "PREDICT"}, {Platform: "POLYMARKET"}},
		CanTradeLocal: func(string) bool { return true },
		SendLocal: func(index int, platform string, buyYes bool, px, qty float64) (watchgroup.SendResult, error) {
			calls++
			if index != 0 || platform != "PREDICT" || !buyYes || px != 0.4 || qty != 5 {
				t.Errorf("unexpected local leg: %d %s %t %g %g", index, platform, buyYes, px, qty)
			}
			return watchgroup.SendResult{Fill: qty}, nil
		},
	}
	var ops watchgroup.Ops
	w.Bind(&ops)
	if !ops.CanTrade("PREDICT") || ops.CanTrade("POLYMARKET") {
		t.Fatal("expected local leg only with no relay routes")
	}
	local, err := ops.SendOnOutcome(0, true, 0.4, 5, 1)
	if err != nil || local.Fill != 5 || local.RoutedPeer {
		t.Fatalf("local result=%+v err=%v", local, err)
	}
	if _, err := ops.SendOnOutcome(1, false, 0.4, 5, 2); err == nil {
		t.Fatal("expected missing route to fail")
	}
	if calls != 1 {
		t.Fatalf("local broker called %d times", calls)
	}
}

type blockingOpportunityRepo struct {
	repository.ArbBinaryOpportunityRepo
	started chan *entity.ArbBinaryOpportunity
	release chan struct{}
}

func (r *blockingOpportunityRepo) BatchCreate(_ context.Context, _ *gorm.DB, rows []*entity.ArbBinaryOpportunity) error {
	r.started <- rows[0]
	<-r.release
	return nil
}

func TestFireDoesNotWaitForReservationWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := &blockingOpportunityRepo{started: make(chan *entity.ArbBinaryOpportunity), release: make(chan struct{})}
		defer close(repo.release)
		var steps []string
		w := WatchExecution{
			MapKey: "match", Opportunities: OpportunityStore{Repo: repo},
			BeginTimeline: func(int64) { steps = append(steps, "begin") },
			EndTimeline:   func() { steps = append(steps, "end") },
		}
		w.WithFire("PRED-one", "BINARY_YES_NO", 13, func() {
			steps = append(steps, "send")
		})
		reservation := <-repo.started
		if reservation.ArbOppNo != "PRED-one" || reservation.OppKind != "BINARY_YES_NO" {
			t.Fatalf("wrong placeholder: %+v", reservation)
		}
		if len(steps) != 3 || steps[0] != "begin" || steps[1] != "send" || steps[2] != "end" {
			t.Fatalf("wrong fire sequence: %v", steps)
		}
	})
}
