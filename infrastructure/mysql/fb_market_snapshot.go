package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const fbConfigObject = "CASE WHEN JSON_VALID(config) THEN IF(JSON_TYPE(config) = 'OBJECT', config, JSON_OBJECT()) ELSE JSON_OBJECT() END"

type fbMarketSnapshotRepo struct {
	db      *gorm.DB
	market  repository.MarketRepo
	outcome repository.MarketOutcomeRepo
}

func NewFBMarketSnapshotRepo(db *gorm.DB, market repository.MarketRepo, outcome repository.MarketOutcomeRepo) repository.FBMarketSnapshotRepo {
	return &fbMarketSnapshotRepo{db: db, market: market, outcome: outcome}
}

func (r *fbMarketSnapshotRepo) SaveFixture(ctx context.Context, fixture *entity.Market, options []*entity.MarketOutcome, observedAtMS int64) error {
	if fixture == nil || fixture.Platform != appcommon.PlatformFB || fixture.PlatformMarketID == "" ||
		fixture.Category == nil || fixture.SubCategory == nil || observedAtMS <= 0 {
		return errors.New("invalid FB fixture snapshot")
	}
	seenOptions := make([]string, 0, len(options))
	for _, option := range options {
		if option == nil || option.Platform != appcommon.PlatformFB || option.PlatformMarketID != fixture.PlatformMarketID ||
			option.PlatformMarketOutcomeID == "" || option.Category == nil || *option.Category != *fixture.Category ||
			option.SubCategory == nil || *option.SubCategory != *fixture.SubCategory {
			return errors.New("FB option does not belong to the fixture snapshot")
		}
		seenOptions = append(seenOptions, option.PlatformMarketOutcomeID)
	}

	return withDeadlockRetry(func() error {
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// Insert the parent or lock its existing unique key without changing it.
			candidate := *fixture
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&candidate).Error; err != nil {
				return err
			}
			var current entity.Market
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "config").
				Where("platform = ? AND platform_market_id = ? AND category = ? AND sub_category = ?",
					fixture.Platform, fixture.PlatformMarketID, *fixture.Category, *fixture.SubCategory).
				Take(&current).Error; err != nil {
				return err
			}
			config, applied, err := fbFixtureSnapshotConfig(current.Config, observedAtMS)
			if err != nil || !applied {
				return err
			}
			candidate.ID = current.ID
			candidate.Config = &config
			if err := r.market.BatchUpsert(ctx, tx, []*entity.Market{&candidate}); err != nil {
				return err
			}
			for _, option := range options {
				option.MarketRowID = current.ID
			}
			if err := r.outcome.BatchUpsert(ctx, tx, options); err != nil {
				return err
			}

			q := tx.Model(&entity.MarketOutcome{}).
				Where("market_row_id = ? AND platform = ?", current.ID, appcommon.PlatformFB).
				Where("COALESCE(JSON_UNQUOTE(JSON_EXTRACT("+fbConfigObject+", '$.unavailable_reason')), '') <> ?", "missing_from_snapshot")
			if len(seenOptions) > 0 {
				q = q.Where("platform_market_outcome_id NOT IN ?", seenOptions)
			}
			return q.Update("config", gorm.Expr("JSON_SET("+fbConfigObject+
				", '$.sale_status', 0, '$.quote_available', CAST('false' AS JSON), '$.unavailable_reason', ?)", "missing_from_snapshot")).Error
		})
	})
}

// Keep any existing metadata while providing a monotonic marker for concurrent refreshes.
func fbFixtureSnapshotConfig(raw *string, observedAtMS int64) (string, bool, error) {
	var config map[string]json.RawMessage
	if raw != nil && *raw != "" {
		if err := json.Unmarshal([]byte(*raw), &config); err != nil {
			return "", false, fmt.Errorf("decode FB fixture config: %w", err)
		}
	}
	if config == nil {
		config = make(map[string]json.RawMessage)
	}
	if value, ok := config["fb_observed_at_ms"]; ok {
		var currentMS int64
		if err := json.Unmarshal(value, &currentMS); err != nil {
			return "", false, fmt.Errorf("decode FB fixture snapshot time: %w", err)
		}
		if currentMS >= observedAtMS {
			return "", false, nil
		}
	}
	config["fb_observed_at_ms"] = json.RawMessage(strconv.AppendInt(nil, observedAtMS, 10))
	encoded, err := json.Marshal(config)
	return string(encoded), err == nil, err
}

func (r *fbMarketSnapshotRepo) CloseMissingFixtures(ctx context.Context, category, subCategory string, seenFixtures map[string]struct{}, startedAtMS int64) error {
	q := r.db.WithContext(ctx).Model(&entity.Market{}).
		Where("platform = ? AND category = ? AND sub_category = ? AND status = ?",
			appcommon.PlatformFB, category, subCategory, prediction.MarketStatusActive).
		Where("COALESCE(CAST(JSON_UNQUOTE(JSON_EXTRACT("+fbConfigObject+", '$.fb_observed_at_ms')) AS SIGNED), 0) < ?", startedAtMS)
	if len(seenFixtures) > 0 {
		ids := make([]string, 0, len(seenFixtures))
		for id := range seenFixtures {
			ids = append(ids, id)
		}
		q = q.Where("platform_market_id NOT IN ?", ids)
	}
	return withDeadlockRetry(func() error {
		return q.Update("status", prediction.MarketStatusClose).Error
	})
}
