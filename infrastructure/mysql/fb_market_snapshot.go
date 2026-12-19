package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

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
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "name", "event_start_time", "competition", "competition_en", "map_key", "status", "config").
				Where("platform = ? AND platform_market_id = ? AND category = ? AND sub_category = ?",
					fixture.Platform, fixture.PlatformMarketID, *fixture.Category, *fixture.SubCategory).
				Take(&current).Error; err != nil {
				return err
			}
			config, applied, err := fbFixtureSnapshotConfig(current.Config, candidate.Config, observedAtMS)
			if err != nil || !applied {
				return err
			}
			candidate.ID = current.ID
			candidate.Config = &config
			if err := r.market.BatchUpsert(ctx, tx, []*entity.Market{&candidate}); err != nil {
				return err
			}
			key := current.MapKey
			if !sameFBFixtureIdentity(&current, &candidate) {
				// Keep absent historical options on the same fixture metadata as new options.
				if err := r.outcome.Update(ctx, tx, map[string]interface{}{"market_row_id = ?": current.ID}, map[string]interface{}{
					"market_name": candidate.Name, "market_start_time": candidate.EventStartTime,
					"competition": candidate.Competition, "competition_en": candidate.CompetitionEn,
					"map_key": nil,
				}); err != nil {
					return err
				}
				if key != nil {
					if err := r.market.Update(ctx, tx, map[string]interface{}{"id = ?": current.ID}, map[string]interface{}{
						"map_key": nil, "map_verified": 0,
					}); err != nil {
						return err
					}
				}
				key = nil
			}
			for _, option := range options {
				option.MarketRowID = current.ID
				option.MapKey = key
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
func fbFixtureSnapshotConfig(raw, incoming *string, observedAtMS int64) (string, bool, error) {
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
	var fresh map[string]json.RawMessage
	if incoming != nil {
		if err := json.Unmarshal([]byte(*incoming), &fresh); err != nil {
			return "", false, fmt.Errorf("decode incoming FB fixture config: %w", err)
		}
	}
	for _, key := range []string{"fb_league_id", "fb_league_aligned"} {
		if value, ok := fresh[key]; ok {
			config[key] = value
		}
	}
	config["fb_observed_at_ms"] = json.RawMessage(strconv.AppendInt(nil, observedAtMS, 10))
	encoded, err := json.Marshal(config)
	return string(encoded), err == nil, err
}

func sameFBFixtureIdentity(a, b *entity.Market) bool {
	return fbString(a.Name) == fbString(b.Name) && fbString(a.EventStartTime) == fbString(b.EventStartTime) &&
		fbString(a.Competition) == fbString(b.Competition) && fbString(a.CompetitionEn) == fbString(b.CompetitionEn) &&
		a.Status == b.Status && a.HasAlignedFBLeague() == b.HasAlignedFBLeague()
}

func fbString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

// Use the same parent lock as SaveFixture so a new outcome cannot miss the map assignment.
func (r *fbMarketSnapshotRepo) AssignFixtureMap(ctx context.Context, fixture *entity.Market, mapKey *string) (bool, error) {
	if fixture == nil || fixture.Platform != appcommon.PlatformFB || fixture.ID == 0 {
		return false, errors.New("invalid FB fixture for map assignment")
	}
	applied := false
	err := withDeadlockRetry(func() error {
		applied = false
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var current entity.Market
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("id = ? AND platform = ?", fixture.ID, appcommon.PlatformFB).Take(&current).Error; err != nil {
				return err
			}
			if !sameFBFixtureIdentity(&current, fixture) || !reflect.DeepEqual(current.MapKey, fixture.MapKey) || current.MapVerified != fixture.MapVerified {
				return nil
			}
			verified := 0
			if mapKey != nil {
				verified = 1
			}
			if !reflect.DeepEqual(current.MapKey, mapKey) || current.MapVerified != verified {
				if err := r.market.Update(ctx, tx, map[string]interface{}{"id = ?": current.ID},
					map[string]interface{}{"map_key": mapKey, "map_verified": verified}); err != nil {
					return err
				}
			}
			if err := r.outcome.Update(ctx, tx, map[string]interface{}{"market_row_id = ?": current.ID, "NOT (map_key <=> ?)": mapKey},
				map[string]interface{}{"map_key": mapKey}); err != nil {
				return err
			}
			applied = true
			return nil
		})
	})
	return applied && err == nil, err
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

const fbFixtureMetaChunk = 400

func (r *fbMarketSnapshotRepo) FixtureRefreshMeta(ctx context.Context, category, subCategory string, platformMarketIDs []string) (map[string]repository.FixtureRefreshMeta, error) {
	out := make(map[string]repository.FixtureRefreshMeta, len(platformMarketIDs))
	if len(platformMarketIDs) == 0 {
		return out, nil
	}
	for start := 0; start < len(platformMarketIDs); start += fbFixtureMetaChunk {
		end := start + fbFixtureMetaChunk
		if end > len(platformMarketIDs) {
			end = len(platformMarketIDs)
		}
		chunk := platformMarketIDs[start:end]
		var rows []struct {
			PlatformMarketID string
			Status           string
			ObservedMS       int64
		}
		err := r.db.WithContext(ctx).Raw(`
SELECT platform_market_id,
       status,
       COALESCE(CAST(JSON_UNQUOTE(JSON_EXTRACT(`+fbConfigObject+`, '$.fb_observed_at_ms')) AS SIGNED), 0) AS observed_ms
FROM market
WHERE platform = ? AND category = ? AND sub_category = ? AND platform_market_id IN ?`,
			appcommon.PlatformFB, category, subCategory, chunk).Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.PlatformMarketID] = repository.FixtureRefreshMeta{
				Status:       row.Status,
				ObservedAtMS: row.ObservedMS,
			}
		}
	}
	return out, nil
}

func (r *fbMarketSnapshotRepo) PriorityFixtureIDs(ctx context.Context, category, subCategory string, preEventMinutes int) (map[string]struct{}, error) {
	if preEventMinutes <= 0 {
		preEventMinutes = 60
	}
	var ids []string
	err := r.db.WithContext(ctx).Raw(`
SELECT DISTINCT m.platform_market_id FROM (
  SELECT m.platform_market_id
  FROM market m
  INNER JOIN market p ON p.map_key = m.map_key AND p.platform = ? AND p.status = ?
  WHERE m.platform = ? AND m.status = ? AND m.map_verified = 1
    AND m.map_key IS NOT NULL AND TRIM(m.map_key) <> ''
    AND m.category = ? AND m.sub_category = ?
  UNION
  SELECT m.platform_market_id
  FROM market m
  WHERE m.platform = ? AND m.status = ?
    AND m.category = ? AND m.sub_category = ?
    AND m.event_start_time IS NOT NULL AND TRIM(m.event_start_time) <> ''
    AND STR_TO_DATE(m.event_start_time, '%Y-%m-%d %H:%i:%s') <= DATE_ADD(UTC_TIMESTAMP(), INTERVAL ? MINUTE)
    AND STR_TO_DATE(m.event_start_time, '%Y-%m-%d %H:%i:%s') >= DATE_SUB(UTC_TIMESTAMP(), INTERVAL 180 MINUTE)
) AS m`,
		appcommon.PlatformPolymarket, prediction.MarketStatusActive,
		appcommon.PlatformFB, prediction.MarketStatusActive, category, subCategory,
		appcommon.PlatformFB, prediction.MarketStatusActive, category, subCategory, preEventMinutes,
	).Scan(&ids).Error
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			set[id] = struct{}{}
		}
	}
	return set, nil
}
