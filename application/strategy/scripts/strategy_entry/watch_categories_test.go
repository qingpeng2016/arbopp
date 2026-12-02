package strategyentry

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

type categoryThresholdRepo struct {
	repository.ConfigStrategyThresholdRepo
	rows map[string]entity.ConfigStrategyThreshold
	err  error
}

func (r categoryThresholdRepo) FindOne(_ context.Context, _ *gorm.DB, where map[string]interface{}, _ string) (entity.ConfigStrategyThreshold, error) {
	if r.err != nil {
		return entity.ConfigStrategyThreshold{}, r.err
	}
	row, found := r.rows[where["config_key = ?"].(string)]
	if !found {
		return entity.ConfigStrategyThreshold{}, gorm.ErrRecordNotFound
	}
	return row, nil
}

type categoryMarketRepo struct {
	repository.MarketRepo
	rows []entity.Market
}

func (r categoryMarketRepo) List(context.Context, *gorm.DB, map[string]interface{}, string, string) (int64, []entity.Market, error) {
	return int64(len(r.rows)), r.rows, nil
}

type categoryOutcomeRepo struct {
	repository.MarketOutcomeRepo
	requested []uint
}

func (r *categoryOutcomeRepo) List(_ context.Context, _ *gorm.DB, where map[string]interface{}, _, _ string) (int64, []entity.MarketOutcome, error) {
	ids := where["market_row_id IN ?"].([]uint)
	r.requested = append(r.requested, ids...)
	outcomes := make([]entity.MarketOutcome, 0, len(ids))
	for _, id := range ids {
		outcomes = append(outcomes, entity.MarketOutcome{ID: id, MarketRowID: id})
	}
	return int64(len(outcomes)), outcomes, nil
}

func TestLoadWatchGroupsCategory(t *testing.T) {
	sports, crypto, other := "Sports", " Crypto ", "Politics"
	a, b, c, mixed, uncategorized := "a", "b", "c", "mixed", "uncategorized"
	football, tennis, tennisFixture := "Football", "Tennis", "tennis-fixture"
	now := time.Now().UTC().Format(time.RFC3339)
	fixtures := []entity.Market{
		{ID: 1, Platform: "POLYMARKET", Category: &sports, SubCategory: &football, MapKey: &a},
		{ID: 2, Platform: "SXBET", Category: &sports, SubCategory: &football, MapKey: &a},
		{ID: 3, Platform: "POLYMARKET", Category: &crypto, MapKey: &b},
		{ID: 4, Platform: "SXBET", Category: &crypto, MapKey: &b},
		{ID: 5, Platform: "POLYMARKET", Category: &other, MapKey: &c},
		{ID: 6, Platform: "SXBET", Category: &other, MapKey: &c},
		{ID: 7, Platform: "POLYMARKET", Category: &sports, SubCategory: &tennis, MapKey: &mixed},
		{ID: 8, Platform: "SXBET", Category: &other, MapKey: &mixed},
		{ID: 9, Platform: "POLYMARKET", MapKey: &uncategorized},
		{ID: 10, Platform: "SXBET", MapKey: &uncategorized},
		{ID: 11, Platform: "POLYMARKET", Category: &sports, SubCategory: &tennis, MapKey: &tennisFixture},
		{ID: 12, Platform: "SXBET", Category: &sports, SubCategory: &tennis, MapKey: &tennisFixture},
	}
	for i := range fixtures {
		fixtures[i].MapVerified = 1
		fixtures[i].EventStartTime = &now
	}

	all := []string{a, b, c, mixed, tennisFixture, uncategorized}
	allIDs := []uint{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	csv, blank, unknown := " sports,CRYPTO, Sports , ", " , ", "unknown"
	footballConfig := " football "
	jsonFootball := `{" Sports ":["football"]}`
	jsonMultiple := `{"Sports":["Football","Tennis"],"Crypto":[]}`
	jsonEmpty := `{}`
	for _, tc := range []struct {
		name         string
		text         *string
		sub          *string
		status       int
		typeName     string
		legacyStatus int
		keys         []string
		ids          []uint
	}{
		{name: "selected", text: &csv, status: 1, keys: []string{a, b, tennisFixture}, ids: []uint{1, 2, 3, 4, 11, 12}},
		{name: "legacy football only", text: &sports, sub: &footballConfig, status: 1, legacyStatus: 1, keys: []string{a}, ids: []uint{1, 2}},
		{name: "JSON football only", text: &jsonFootball, typeName: "JSON", status: 1, keys: []string{a}, ids: []uint{1, 2}},
		{name: "JSON multiple ignores legacy", text: &jsonMultiple, sub: &footballConfig, typeName: "JSON", status: 1, legacyStatus: 1, keys: []string{a, b, tennisFixture}, ids: []uint{1, 2, 3, 4, 11, 12}},
		{name: "JSON empty ignores legacy", text: &jsonEmpty, sub: &footballConfig, typeName: "JSON", status: 1, legacyStatus: 1, keys: all, ids: allIDs},
		{name: "JSON disabled ignores legacy", text: &jsonFootball, sub: &footballConfig, typeName: "JSON", legacyStatus: 1, keys: all, ids: allIDs},
		{name: "blank", text: &blank, status: 1, keys: all, ids: allIDs},
		{name: "null", status: 1, keys: all, ids: allIDs},
		{name: "disabled", text: &csv, status: 0, keys: all, ids: allIDs},
		{name: "no match", text: &unknown, status: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcomes := &categoryOutcomeRepo{}
			deps := WatchGroupDeps{
				MarketRepo:  categoryMarketRepo{rows: fixtures},
				OutcomeRepo: outcomes,
				ThresholdRepo: categoryThresholdRepo{rows: map[string]entity.ConfigStrategyThreshold{
					thresholdWatchCategories: {ConfigText: tc.text, ValueType: tc.typeName, Status: tc.status},
					legacyWatchSubCategories: {ConfigText: tc.sub, Status: tc.legacyStatus},
				}},
			}
			groups, matched, err := loadWatchGroups(t.Context(), deps, false)
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, g := range groups {
				keys = append(keys, g.MapKey)
			}
			slices.Sort(outcomes.requested)
			if !reflect.DeepEqual(keys, tc.keys) || !reflect.DeepEqual(outcomes.requested, tc.ids) || matched != len(tc.keys) {
				t.Fatalf("groups=%v matched=%d market IDs=%v; want %v / %v", keys, matched, outcomes.requested, tc.keys, tc.ids)
			}
		})
	}
}

func TestLoadWatchGroupsCategoryReadError(t *testing.T) {
	readErr := errors.New("database unavailable")
	_, _, err := loadWatchGroups(t.Context(), WatchGroupDeps{
		ThresholdRepo: categoryThresholdRepo{err: readErr},
	}, false)
	if !errors.Is(err, readErr) {
		t.Fatalf("got %v, want %v", err, readErr)
	}
}

func TestLoadWatchGroupsRejectsMalformedCategoryJSON(t *testing.T) {
	text := `{"Sports":"Football"}`
	_, _, err := loadWatchGroups(t.Context(), WatchGroupDeps{
		ThresholdRepo: categoryThresholdRepo{rows: map[string]entity.ConfigStrategyThreshold{
			thresholdWatchCategories: {ConfigText: &text, ValueType: "JSON", Status: 1},
		}},
	}, false)
	if err == nil {
		t.Fatal("malformed category JSON must return an error")
	}
}
