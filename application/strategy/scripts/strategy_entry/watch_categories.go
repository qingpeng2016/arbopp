package strategyentry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

const (
	thresholdWatchCategories = "strategy_watch_categories"
	legacyWatchSubCategories = "strategy_watch_sub_categories"
)

type watchCategoryFilter struct {
	byCategory map[string][]string
	legacySubs []string
}

func (f watchCategoryFilter) allows(fixture persistententity.Market) bool {
	sub := strings.ToLower(deref(fixture.SubCategory))
	if len(f.byCategory) == 0 {
		return len(f.legacySubs) == 0 || slices.Contains(f.legacySubs, sub)
	}
	subs, ok := f.byCategory[strings.ToLower(deref(fixture.Category))]
	return ok && (len(subs) == 0 || slices.Contains(subs, sub))
}

func loadWatchCategoryFilter(ctx context.Context, repo persistentrepo.ConfigStrategyThresholdRepo) (watchCategoryFilter, error) {
	row, err := readWatchCategoryConfig(ctx, repo, thresholdWatchCategories)
	if err != nil {
		return watchCategoryFilter{}, err
	}
	if strings.EqualFold(row.ValueType, "JSON") {
		if row.Status != 1 || deref(row.ConfigText) == "" {
			return watchCategoryFilter{}, nil
		}
		return parseWatchCategoryJSON(deref(row.ConfigText))
	}

	// Preserve the old pair of comma-separated settings until the JSON row is written.
	subRow, err := readWatchCategoryConfig(ctx, repo, legacyWatchSubCategories)
	if err != nil {
		return watchCategoryFilter{}, err
	}
	subs := legacyWatchCategoryValues(subRow)
	categories := legacyWatchCategoryValues(row)
	if len(categories) == 0 {
		return watchCategoryFilter{legacySubs: subs}, nil
	}
	filter := watchCategoryFilter{byCategory: make(map[string][]string, len(categories))}
	for _, category := range categories {
		filter.byCategory[category] = subs
	}
	return filter, nil
}

func parseWatchCategoryJSON(raw string) (watchCategoryFilter, error) {
	var rules map[string][]string
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return watchCategoryFilter{}, fmt.Errorf("read %s JSON: %w", thresholdWatchCategories, err)
	}
	filter := watchCategoryFilter{byCategory: make(map[string][]string, len(rules))}
	for category, subs := range rules {
		category = strings.ToLower(strings.TrimSpace(category))
		if _, exists := filter.byCategory[category]; category == "" || exists {
			return watchCategoryFilter{}, fmt.Errorf("read %s JSON: empty or repeated category %q", thresholdWatchCategories, category)
		}
		for i, sub := range subs {
			subs[i] = strings.ToLower(strings.TrimSpace(sub))
			if subs[i] == "" {
				return watchCategoryFilter{}, fmt.Errorf("read %s JSON: empty subcategory for %q", thresholdWatchCategories, category)
			}
		}
		filter.byCategory[category] = subs
	}
	return filter, nil
}

func legacyWatchCategoryValues(row persistententity.ConfigStrategyThreshold) []string {
	var values []string
	if row.Status == 1 {
		for _, raw := range strings.Split(deref(row.ConfigText), ",") {
			if value := strings.ToLower(strings.TrimSpace(raw)); value != "" {
				values = append(values, value)
			}
		}
	}
	return values
}

func readWatchCategoryConfig(ctx context.Context, repo persistentrepo.ConfigStrategyThresholdRepo, key string) (persistententity.ConfigStrategyThreshold, error) {
	if repo == nil {
		return persistententity.ConfigStrategyThreshold{}, nil
	}
	row, err := repo.FindOne(ctx, nil, map[string]interface{}{"config_key = ?": key}, "")
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return persistententity.ConfigStrategyThreshold{}, nil
	}
	if err != nil {
		return persistententity.ConfigStrategyThreshold{}, fmt.Errorf("read %s: %w", key, err)
	}
	return row, nil
}
