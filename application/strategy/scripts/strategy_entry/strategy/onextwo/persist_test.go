package onextwo

import (
	"context"
	"strings"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/distributed"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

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
		if row == nil || row.MapKey == nil || *row.MapKey != mapKey {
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

func TestSaveGrabHitPersistsTripleLegPlatforms(t *testing.T) {
	hit := GrabHit{
		Pick: TriplePick{
			Kind:   OppKindYesTriple,
			BuyYes: true,
			Legs: [3]yesno.ExecSide{
				{Platform: "KALSHI"},
				{Platform: "PREDICT"},
				{Platform: "POLYMARKET"},
			},
			Prices:   [3]float64{0.2, 0.4, 0.3},
			LegSizes: [3]float64{8, 10, 9},
			Per:      0.9,
		},
		Legs: [3]watchgroup.LegPersistSnap{
			{OrderBooks: `{"platform":"KALSHI"}`},
			{OrderBooks: `{"platform":"PREDICT"}`},
			{OrderBooks: `{"platform":"POLYMARKET"}`},
		},
		Limits: Limits{YesTripleMax: 0.95},
		DryRun: true,
	}
	checkLegs := func(t *testing.T, platforms [3]*string, books [3]string) {
		t.Helper()
		for i, leg := range hit.Pick.Legs {
			if platforms[i] == nil || *platforms[i] != leg.Platform || books[i] != hit.Legs[i].OrderBooks {
				t.Errorf("leg %d should carry the %s platform and snapshot", i+1, leg.Platform)
			}
		}
	}
	t.Run("live", func(t *testing.T) {
		repo := &captureOpportunityRepo{}
		liveHit := hit
		liveHit.DryRun = false
		SaveGrabHit(t.Context(), persistDeps{opp: repo}, "test-map", liveHit)
		if len(repo.rows) != 1 {
			t.Fatalf("saved %d opportunities, want 1", len(repo.rows))
		}
		row := repo.rows[0]
		checkLegs(t,
			[3]*string{row.Leg1Platform, row.Leg2Platform, row.Leg3Platform},
			[3]string{row.Leg1OrderBooks, row.Leg2OrderBooks, row.Leg3OrderBooks},
		)
	})
	t.Run("backtest", func(t *testing.T) {
		repo := &captureBacktestOpportunityRepo{}
		SaveGrabHit(t.Context(), persistDeps{task: 1, btOpp: repo}, "test-map", hit)
		if len(repo.rows) != 1 {
			t.Fatalf("saved %d opportunities, want 1", len(repo.rows))
		}
		row := repo.rows[0]
		checkLegs(t,
			[3]*string{row.Leg1Platform, row.Leg2Platform, row.Leg3Platform},
			[3]string{row.Leg1OrderBooks, row.Leg2OrderBooks, row.Leg3OrderBooks},
		)
	})
}

func TestSaveLiveReusesReservedOppID(t *testing.T) {
	repo := &captureOpportunityRepo{}
	mk := "mk"
	oppKind := OppKindNoTriple
	repo.rows = []*entity.ArbBinaryOpportunity{{ID: 7, ArbOppNo: "PRED-7", MapKey: &mk, OppKind: oppKind}}
	hit := minimalLiveTripleHit()
	hit.DryRun = false
	hit.ArbOppNo = "PRED-7"
	if !SaveGrabHit(t.Context(), persistDeps{opp: repo, resolveFireOpportunity: (distributed.OpportunityStore{Repo: repo}).Resolve}, mk, hit) {
		t.Fatal("SaveGrabHit failed")
	}
	if len(repo.rows) != 1 {
		t.Fatalf("want 1 opportunity row, got %d", len(repo.rows))
	}
	if repo.rows[0].OppKind != oppKind {
		t.Fatalf("opp_kind=%s", repo.rows[0].OppKind)
	}
}

func TestSaveLiveResolveByArbID(t *testing.T) {
	repo := &captureOpportunityRepo{}
	mk := "mk"
	ext := `{"arb_id":"PRED-onextwo-1","fire_stub":true}`
	repo.rows = []*entity.ArbBinaryOpportunity{{ID: 9, ArbOppNo: "PRED-onextwo-1", MapKey: &mk, ExtData: &ext}}
	hit := minimalLiveTripleHit()
	hit.DryRun = false
	hit.ExtData = `{"arb_id":"PRED-onextwo-1","ordered":true}`
	if !SaveGrabHit(t.Context(), persistDeps{opp: repo, resolveFireOpportunity: (distributed.OpportunityStore{Repo: repo}).Resolve}, mk, hit) {
		t.Fatal("SaveGrabHit failed")
	}
	if len(repo.rows) != 1 {
		t.Fatalf("want 1 opportunity row, got %d", len(repo.rows))
	}
	if repo.rows[0].ID != 9 {
		t.Fatalf("id=%d want 9", repo.rows[0].ID)
	}
}

func minimalLiveTripleHit() GrabHit {
	return GrabHit{
		Pick: TriplePick{
			Kind:     OppKindNoTriple,
			BuyYes:   false,
			Legs:     [3]yesno.ExecSide{{Platform: "POLYMARKET"}, {Platform: "POLYMARKET"}, {Platform: "PREDICT"}},
			Prices:   [3]float64{0.7, 0.8, 0.3},
			LegSizes: [3]float64{10, 10, 10},
			Per:      0.96,
			Qty:      6.25,
		},
		Legs: [3]watchgroup.LegPersistSnap{
			{OrderBooks: `{}`}, {OrderBooks: `{}`}, {OrderBooks: `{}`},
		},
		Limits: Limits{NoTripleMax: 1.0},
	}
}
