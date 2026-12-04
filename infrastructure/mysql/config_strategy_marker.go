package mysql

import (
	"context"
	"fmt"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

type ConfigStrategyMarkerImpl struct {
	db *gorm.DB
}

func NewConfigStrategyMarkerImpl(db *gorm.DB) repository.ConfigStrategyMarkerRepo {
	return &ConfigStrategyMarkerImpl{db: db}
}

func (r *ConfigStrategyMarkerImpl) FindOne(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy string) (entity.ConfigStrategyMarker, error) {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.ConfigStrategyMarker{})
	for condition, value := range where {
		db = db.Where(condition, value)
	}
	if orderBy != "" {
		db = db.Order(orderBy)
	}
	var e entity.ConfigStrategyMarker
	err := db.First(&e).Error
	return e, err
}

func (r *ConfigStrategyMarkerImpl) ListByPage(ctx context.Context, tx *gorm.DB, where map[string]interface{}, or map[string][]interface{}, page, size int, orderBy, groupBy string) (total int64, list []entity.ConfigStrategyMarker, err error) {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.ConfigStrategyMarker{})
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

func (r *ConfigStrategyMarkerImpl) List(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy, groupBy string) (total int64, list []entity.ConfigStrategyMarker, err error) {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.ConfigStrategyMarker{})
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

func (r *ConfigStrategyMarkerImpl) Update(ctx context.Context, tx *gorm.DB, where map[string]interface{}, updateData map[string]interface{}) error {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.ConfigStrategyMarker{})
	for condition, value := range where {
		db = db.Where(condition, value)
	}
	return db.Updates(updateData).Error
}

func (r *ConfigStrategyMarkerImpl) Create(ctx context.Context, tx *gorm.DB, e *entity.ConfigStrategyMarker) (uint, error) {
	if tx == nil {
		tx = r.db
	}
	if err := tx.WithContext(ctx).Model(entity.ConfigStrategyMarker{}).Create(e).Error; err != nil {
		return 0, fmt.Errorf("create config_strategy_marker: %w", err)
	}
	return e.ID, nil
}

func (r *ConfigStrategyMarkerImpl) BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.ConfigStrategyMarker) error {
	if tx == nil {
		tx = r.db
	}
	if len(list) == 0 {
		return nil
	}
	return tx.WithContext(ctx).Model(entity.ConfigStrategyMarker{}).CreateInBatches(list, 100).Error
}
