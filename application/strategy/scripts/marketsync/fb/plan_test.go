package fb

import (
	"testing"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
)

func TestBuildDetailPlanPriorityAndTTL(t *testing.T) {
	fixtures := []httpentity.FBMatch{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	now := int64(1_000_000)
	meta := map[string]persistentrepo.FixtureRefreshMeta{
		"1": {Status: string(prediction.MarketStatusActive), ObservedAtMS: now - 30_000},
		"2": {Status: string(prediction.MarketStatusActive), ObservedAtMS: now - 200_000},
		"3": {Status: string(prediction.MarketStatusClose), ObservedAtMS: now - 10_000},
	}
	priority := map[string]struct{}{"1": {}}

	plan := buildDetailPlan(fixtures, meta, priority, now, SyncTune{
		DetailTTLHotSec:       60,
		DetailTTLColdSec:      120,
		ColdDetailMaxPerRound: 1,
	})
	if plan.TTLSkipped != 1 || len(plan.TTLKeepIDs) != 1 || plan.TTLKeepIDs[0] != "1" {
		t.Fatalf("hot fresh should ttl-keep: %+v", plan)
	}
	if len(plan.FetchIndices) != 3 {
		t.Fatalf("fetch indices = %v want 3 (cold id2 capped, new id4, reopen id3)", plan.FetchIndices)
	}
	if plan.FetchIndices[0] != 2 && plan.FetchIndices[0] != 3 {
		t.Fatalf("priority stale not required for id2; order=%v", plan.FetchIndices)
	}
	if plan.ColdCapped != 0 {
		t.Fatalf("cold capped = %d", plan.ColdCapped)
	}
}