package yesno

import (
	"context"
	"strings"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

func TestPersistableBinarySnap(t *testing.T) {
	if persistableBinarySnap(0.94, 0.95) {
		// ok
	} else {
		t.Fatal("expected persistable")
	}
	// TEST 模式允许 per>1，只要低于 maxCost
	if !persistableBinarySnap(1.076557, 1.15) {
		t.Fatal("expected persistable under raised maxCost")
	}
	if persistableBinarySnap(0.96, 0.95) {
		t.Fatal("no arb when perShare >= maxCost")
	}
}

type captureOpportunityRepo struct {
	repository.ArbBinaryOpportunityRepo
	rows []*entity.ArbBinaryOpportunity
}

func (r *captureOpportunityRepo) BatchCreate(_ context.Context, _ *gorm.DB, rows []*entity.ArbBinaryOpportunity) error {
	for _, row := range rows {
		if row != nil && row.ID == 0 {
			row.ID = uint(len(r.rows) + 1)
		}
		r.rows = append(r.rows, row)
	}
	return nil
}

func (r *captureOpportunityRepo) FindIDByArbOppNo(_ context.Context, arbOppNo string) (uint, error) {
	arbOppNo = strings.TrimSpace(arbOppNo)
	for _, row := range r.rows {
		if row != nil && strings.TrimSpace(row.ArbOppNo) == arbOppNo {
			return row.ID, nil
		}
	}
	return 0, nil
}

func (r *captureOpportunityRepo) FindIDByFireArbID(_ context.Context, mapKey, arbID string) (uint, error) {
	needle := `"arb_id":"` + strings.TrimSpace(arbID) + `"`
	for _, row := range r.rows {
		if row == nil || row.MapKey == nil || strings.TrimSpace(*row.MapKey) != strings.TrimSpace(mapKey) {
			continue
		}
		if row.ExtData != nil && strings.Contains(*row.ExtData, needle) {
			return row.ID, nil
		}
	}
	return 0, nil
}

func (r *captureOpportunityRepo) Save(_ context.Context, _ *gorm.DB, row *entity.ArbBinaryOpportunity) error {
	if row == nil {
		return nil
	}
	for i, existing := range r.rows {
		if existing != nil && existing.ID == row.ID && row.ID > 0 {
			r.rows[i] = row
			return nil
		}
	}
	if row.ID == 0 {
		row.ID = uint(len(r.rows) + 1)
	}
	r.rows = append(r.rows, row)
	return nil
}

type captureBacktestOpportunityRepo struct {
	repository.BacktestArbBinaryOpportunityRepo
	rows []*entity.BacktestArbBinaryOpportunity
}

func (r *captureBacktestOpportunityRepo) BatchCreate(_ context.Context, _ *gorm.DB, rows []*entity.BacktestArbBinaryOpportunity) error {
	r.rows = append(r.rows, rows...)
	return nil
}

func TestSaveGrabHitPersistsBinaryLegPlatforms(t *testing.T) {
	hit := GrabHit{
		Pick: FilledPick{
			Yes:      ExecSide{Platform: " kalshi ", Side: Side{NoPx: 0.4, NoSz: 10}},
			No:       ExecSide{Platform: "POLYMARKET", Side: Side{YesPx: 0.5, YesSz: 10}},
			NoBuyYes: true,
			Per:      0.9,
		},
		Leg1:    watchgroup.LegPersistSnap{OrderBooks: `{"platform":"KALSHI"}`},
		Leg2:    watchgroup.LegPersistSnap{OrderBooks: `{"platform":"POLYMARKET"}`},
		MaxCost: 0.95,
		DryRun:  true,
	}
	checkLegs := func(t *testing.T, yes, no, unused *string, yesBook, noBook string) {
		t.Helper()
		if yes == nil || *yes != "POLYMARKET" || yesBook != hit.Leg2.OrderBooks {
			t.Error("YES leg should carry the POLYMARKET platform and snapshot")
		}
		if no == nil || *no != "KALSHI" || noBook != hit.Leg1.OrderBooks {
			t.Error("NO leg should carry the KALSHI platform and snapshot")
		}
		if unused != nil {
			t.Errorf("leg 3 platform = %q, want nil", *unused)
		}
	}
	t.Run("live", func(t *testing.T) {
		t.Setenv("RUN_NODE", "ALL")
		repo := &captureOpportunityRepo{}
		liveHit := hit
		liveHit.DryRun = false
		liveHit.ArbOppNo = "ALL-1700000000000000000"
		liveHit.YesFill, liveHit.NoFill = 1, 1
		SaveGrabHit(t.Context(), PersistGrab{OppRepo: repo}, "test-map", liveHit)
		if len(repo.rows) != 1 {
			t.Fatalf("saved %d opportunities, want 1", len(repo.rows))
		}
		row := repo.rows[0]
		if row.ArbOppNo != liveHit.ArbOppNo {
			t.Fatalf("arb_opp_no=%q want %q", row.ArbOppNo, liveHit.ArbOppNo)
		}
		checkLegs(t, row.Leg1Platform, row.Leg2Platform, row.Leg3Platform, row.Leg1OrderBooks, row.Leg2OrderBooks)
	})
	t.Run("backtest", func(t *testing.T) {
		repo := &captureBacktestOpportunityRepo{}
		SaveGrabHit(t.Context(), PersistGrab{BacktestTaskID: 1, BacktestOppRepo: repo}, "test-map", hit)
		if len(repo.rows) != 1 {
			t.Fatalf("saved %d opportunities, want 1", len(repo.rows))
		}
		row := repo.rows[0]
		checkLegs(t, row.Leg1Platform, row.Leg2Platform, row.Leg3Platform, row.Leg1OrderBooks, row.Leg2OrderBooks)
	})
}

func TestArbOppNoFrom(t *testing.T) {
	if got := ArbOppNoFrom("PRED-1", ""); got != "PRED-1" {
		t.Fatalf("got %q", got)
	}
	if got := ArbOppNoFrom("", `{"arb_id":"ALL-2","ordered":true}`); got != "ALL-2" {
		t.Fatalf("got %q", got)
	}
}
