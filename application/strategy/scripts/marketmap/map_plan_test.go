package marketmap

import (
	"context"
	"testing"

	entity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	repo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

func TestPlanMapAssignmentsRejectsAmbiguousGroups(t *testing.T) {
	group := fixtureGroupKey{scope: "Sports/Football/League", competition: "联赛", fixtureID: "fixture"}
	other := group
	other.scope = "Sports/Football/Other League"
	fb := mapMember{id: 2, platform: "FB"}
	poly := mapMember{id: 1, platform: "POLYMARKET"}
	rows := []entity.Market{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	desired, stats := planMapAssignments(rows, map[fixtureGroupKey][]mapMember{group: {poly}}, map[fixtureGroupKey]mapMember{group: fb})
	if len(desired) != 2 || desired[1] != desired[2] || stats.total() != 1 {
		t.Fatalf("valid fixture: %v", desired)
	}
	desired, _ = planMapAssignments(rows, map[fixtureGroupKey][]mapMember{
		group: {poly, {id: 3, platform: "POLYMARKET"}},
	}, map[fixtureGroupKey]mapMember{group: fb})
	if len(desired) != 0 {
		t.Fatalf("duplicate platform: %v", desired)
	}
	desired, _ = planMapAssignments(rows, map[fixtureGroupKey][]mapMember{
		group: {poly}, other: {{id: 3, platform: "POLYMARKET"}},
	}, map[fixtureGroupKey]mapMember{group: fb, other: {id: 4, platform: "FB"}})
	if len(desired) != 0 {
		t.Fatalf("same key claimed by multiple scopes: %v", desired)
	}
}

type mapAssignmentRepo struct {
	repo.MarketRepo
	calls map[uint][]*string
}

func (r *mapAssignmentRepo) AssignFixtureMap(_ context.Context, fixture *entity.Market, key *string) (bool, error) {
	r.calls[fixture.ID] = append(r.calls[fixture.ID], key)
	return true, nil
}

func TestApplyMapAssignmentsRechecksVerifiedAndClearsStale(t *testing.T) {
	key, stale, historical := "valid", "old", "historical"
	rows := []entity.Market{
		{ID: 1, MapKey: &key, MapVerified: 1},
		{ID: 2, MapKey: &key, MapVerified: 1},
		{ID: 3, MapKey: &stale, MapVerified: 1},
		{ID: 4, MapKey: &stale, MapVerified: 1},
		{ID: 5, MapKey: &historical, MapVerified: 1},
		{ID: 6, MapKey: &key, MapVerified: 1},
	}
	r := &mapAssignmentRepo{calls: make(map[uint][]*string)}
	j := &MarketMap{marketRepo: r}
	updated, skipped, _ := j.applyMapAssignments(context.Background(), rows, map[uint]string{1: key, 2: key})
	if updated != 3 || skipped != 2 {
		t.Fatalf("updated=%d skipped=%d", updated, skipped)
	}
	for _, id := range []uint{1, 2} {
		if len(r.calls[id]) != 1 || r.calls[id][0] == nil || *r.calls[id][0] != key {
			t.Fatalf("verified fixture %d not rechecked: %v", id, r.calls[id])
		}
	}
	for _, id := range []uint{3, 4, 6} {
		if len(r.calls[id]) != 1 || r.calls[id][0] != nil {
			t.Fatalf("stale fixture %d not cleared: %v", id, r.calls[id])
		}
	}
	if len(r.calls[5]) != 0 {
		t.Fatal("historical singleton was modified")
	}
}
