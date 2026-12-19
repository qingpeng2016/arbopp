package mysql

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type MarketImpl struct {
	db *gorm.DB
}

func NewMarketImpl(db *gorm.DB) repository.MarketRepo {
	return &MarketImpl{db: db}
}

func (r *MarketImpl) FindOne(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy string) (entity.Market, error) {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.Market{})
	for condition, value := range where {
		db = db.Where(condition, value)
	}
	if orderBy != "" {
		db = db.Order(orderBy)
	}
	var e entity.Market
	err := db.First(&e).Error
	return e, err
}

func (r *MarketImpl) ListByPage(ctx context.Context, tx *gorm.DB, where map[string]interface{}, or map[string][]interface{}, page, size int, orderBy, groupBy string) (total int64, list []entity.Market, err error) {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.Market{})
	for condition, value := range where {
		db = db.Where(condition, value)
	}
	for key, values := range or {
		db = db.Or(key, values...)
	}
	if orderBy != "" {
		db = db.Order(orderBy)
	}
	if groupBy != "" {
		db = db.Group(groupBy)
	}
	db = db.Count(&total)
	if size != 0 {
		db = db.Offset(size * (page - 1)).Limit(size)
	}
	err = db.Find(&list).Error
	return total, list, err
}

func (r *MarketImpl) List(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy, groupBy string) (total int64, list []entity.Market, err error) {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.Market{})
	for condition, value := range where {
		db = db.Where(condition, value)
	}
	if orderBy != "" {
		db = db.Order(orderBy)
	}
	if groupBy != "" {
		db = db.Group(groupBy)
	}
	err = db.Count(&total).Find(&list).Error
	return total, list, err
}

func (r *MarketImpl) Update(ctx context.Context, tx *gorm.DB, where map[string]interface{}, updateData map[string]interface{}) error {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.Market{})
	for condition, value := range where {
		db = db.Where(condition, value)
	}
	return db.Updates(updateData).Error
}

func (r *MarketImpl) Create(ctx context.Context, tx *gorm.DB, e *entity.Market) (uint, error) {
	if tx == nil {
		tx = r.db
	}
	if err := tx.WithContext(ctx).Model(entity.Market{}).Create(e).Error; err != nil {
		return 0, fmt.Errorf("create market: %w", err)
	}
	return e.ID, nil
}

func (r *MarketImpl) BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.Market) error {
	if tx == nil {
		tx = r.db
	}
	if len(list) == 0 {
		return nil
	}
	return tx.WithContext(ctx).Model(entity.Market{}).CreateInBatches(list, 100).Error
}

// BatchUpsert 按 uk_platform_market_sub；同步任务不覆盖 map_key、map_verified
func (r *MarketImpl) BatchUpsert(ctx context.Context, tx *gorm.DB, list []*entity.Market) error {
	if len(list) == 0 {
		return nil
	}
	sortMarketsForUpsert(list)
	upsert := func(db *gorm.DB) error {
		return db.WithContext(ctx).Model(entity.Market{}).Clauses(clause.OnConflict{
			Columns: []clause.Column{
				{Name: "platform"},
				{Name: "platform_market_id"},
				{Name: "category"},
				{Name: "sub_category"},
			},
			DoUpdates: clause.AssignmentColumns([]string{
				"name", "desc", "market_url",
				"event_start_time", "event_end_time",
				"status", "volume_total", "volume24hr", "slug", "league", "competition", "competition_en", "sport_cn", "config",
			}),
		}).CreateInBatches(list, 100).Error
	}
	if tx != nil {
		// Retry the enclosing transaction if MySQL rolls it back on a deadlock.
		return upsert(tx)
	}
	return withDeadlockRetry(func() error { return upsert(r.db) })
}

func sortMarketsForUpsert(list []*entity.Market) {
	sort.Slice(list, func(i, j int) bool {
		return marketUpsertLockKey(list[i]) < marketUpsertLockKey(list[j])
	})
}

func marketUpsertLockKey(m *entity.Market) string {
	if m == nil {
		return ""
	}
	cat, sub := "", ""
	if m.Category != nil {
		cat = *m.Category
	}
	if m.SubCategory != nil {
		sub = *m.SubCategory
	}
	return m.Platform + "\x00" + m.PlatformMarketID + "\x00" + cat + "\x00" + sub
}

func (r *MarketImpl) ListEventStartWithinUTC(ctx context.Context, hours float64) ([]entity.Market, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("market repo not initialized")
	}
	if hours <= 0 || hours > 168 {
		return nil, fmt.Errorf("hours must be in (0, 168]")
	}
	var list []entity.Market
	err := r.db.WithContext(ctx).Raw(`
SELECT m.*
FROM market m
WHERE m.status = 'ACTIVE'
  AND m.event_start_time IS NOT NULL
  AND TRIM(m.event_start_time) <> ''
  AND (
    COALESCE(
      STR_TO_DATE(
        REPLACE(REPLACE(SUBSTRING_INDEX(TRIM(m.event_start_time), '.', 1), 'Z', ''), 'T', ' '),
        '%Y-%m-%d %H:%i:%s'
      ),
      STR_TO_DATE(TRIM(m.event_start_time), '%Y-%m-%d %H:%i:%s')
    )
  ) > UTC_TIMESTAMP()
  AND (
    COALESCE(
      STR_TO_DATE(
        REPLACE(REPLACE(SUBSTRING_INDEX(TRIM(m.event_start_time), '.', 1), 'Z', ''), 'T', ' '),
        '%Y-%m-%d %H:%i:%s'
      ),
      STR_TO_DATE(TRIM(m.event_start_time), '%Y-%m-%d %H:%i:%s')
    )
  ) <= UTC_TIMESTAMP() + INTERVAL ? SECOND
ORDER BY (
    COALESCE(
      STR_TO_DATE(
        REPLACE(REPLACE(SUBSTRING_INDEX(TRIM(m.event_start_time), '.', 1), 'Z', ''), 'T', ' '),
        '%Y-%m-%d %H:%i:%s'
      ),
      STR_TO_DATE(TRIM(m.event_start_time), '%Y-%m-%d %H:%i:%s')
    )
  ) ASC, m.id ASC`, int64(hours*float64(time.Hour)/float64(time.Second))).Scan(&list).Error
	return list, err
}

// AssignFixtureMap 与子盘口写入使用相同的父场次行锁，避免新增盘口遗漏映射。
func (r *MarketImpl) AssignFixtureMap(ctx context.Context, fixture *entity.Market, mapKey *string) (bool, error) {
	if fixture == nil || fixture.ID == 0 {
		return false, fmt.Errorf("invalid fixture for map assignment")
	}
	applied := false
	err := withDeadlockRetry(func() error {
		applied = false
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var current entity.Market
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", fixture.ID).Take(&current).Error; err != nil {
				return err
			}
			if !sameMarketMapIdentity(&current, fixture) || !reflect.DeepEqual(current.MapKey, fixture.MapKey) || current.MapVerified != fixture.MapVerified {
				return nil
			}
			verified := 0
			if mapKey != nil {
				verified = 1
			}
			if !reflect.DeepEqual(current.MapKey, mapKey) || current.MapVerified != verified {
				if err := r.Update(ctx, tx, map[string]interface{}{"id = ?": current.ID}, map[string]interface{}{
					"map_key": mapKey, "map_verified": verified,
				}); err != nil {
					return err
				}
			}
			if err := tx.Model(&entity.MarketOutcome{}).Where("market_row_id = ? AND NOT (map_key <=> ?)", current.ID, mapKey).Update("map_key", mapKey).Error; err != nil {
				return err
			}
			applied = true
			return nil
		})
	})
	return applied && err == nil, err
}

func sameMarketMapIdentity(a, b *entity.Market) bool {
	return a.Platform == b.Platform && a.PlatformMarketID == b.PlatformMarketID && a.Status == b.Status &&
		reflect.DeepEqual(a.Category, b.Category) && reflect.DeepEqual(a.SubCategory, b.SubCategory) &&
		reflect.DeepEqual(a.Name, b.Name) && reflect.DeepEqual(a.Slug, b.Slug) &&
		reflect.DeepEqual(a.EventStartTime, b.EventStartTime) &&
		reflect.DeepEqual(a.Competition, b.Competition) && reflect.DeepEqual(a.CompetitionEn, b.CompetitionEn)
}
