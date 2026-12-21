package mysql

import (
	"context"
	"fmt"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// ConfigStrategyImpl keeps the old repository contract for callers that still
// use group_name/item_key, while storing every value in config_strategy_threshold.
type ConfigStrategyImpl struct{ db *gorm.DB }

func NewConfigStrategyImpl(db *gorm.DB) repository.ConfigStrategyRepo {
	return &ConfigStrategyImpl{db: db}
}

func legacyKey(group, item string) string {
	return "legacy." + strings.TrimSpace(group) + "." + strings.TrimSpace(item)
}
func splitLegacy(key string) (string, string, bool) {
	const p = "legacy."
	if !strings.HasPrefix(key, p) {
		return "", "", false
	}
	rest := strings.TrimPrefix(key, p)
	i := strings.IndexByte(rest, '.')
	if i <= 0 || i >= len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}
func thresholdToConfig(row entity.ConfigStrategyThreshold) (entity.ConfigStrategy, bool) {
	g, k, ok := splitLegacy(row.ConfigKey)
	if !ok {
		return entity.ConfigStrategy{}, false
	}
	v := ""
	if row.ConfigText != nil {
		v = *row.ConfigText
	} else {
		v = row.ConfigValue.String()
	}
	return entity.ConfigStrategy{ID: row.ID, GroupName: g, ItemKey: k, ItemValue: v, ValueType: strings.ToLower(row.ValueType), Description: derefText(row.Description), IsEnabled: row.Status, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}, true
}
func derefText(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
func valueFromConfig(v string) (decimal.Decimal, string) {
	if d, e := decimal.NewFromString(strings.TrimSpace(v)); e == nil {
		return d, "DECIMAL"
	}
	return decimal.Zero, "STRING"
}
func (r *ConfigStrategyImpl) rows(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy string) ([]entity.ConfigStrategy, error) {
	if tx == nil {
		tx = r.db
	}
	var rows []entity.ConfigStrategyThreshold
	db := tx.WithContext(ctx).Where("config_key LIKE ?", "legacy.%")
	for c, v := range where {
		if strings.TrimSpace(c) == "is_enabled = ?" {
			db = db.Where("status = ?", v)
		}
	}
	if g, ok := where["group_name = ?"]; ok {
		if k, ok2 := where["item_key = ?"]; ok2 {
			db = db.Where("config_key = ?", legacyKey(fmt.Sprint(g), fmt.Sprint(k)))
		} else {
			db = db.Where("config_key LIKE ?", legacyKey(fmt.Sprint(g), "%"))
		}
	}
	if orderBy != "" {
		orderBy = strings.ReplaceAll(orderBy, "sort_no", "config_key")
		db = db.Order(orderBy)
	}
	err := db.Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]entity.ConfigStrategy, 0, len(rows))
	for _, row := range rows {
		if c, ok := thresholdToConfig(row); ok {
			out = append(out, c)
		}
	}
	return out, nil
}
func (r *ConfigStrategyImpl) FindOne(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy string) (entity.ConfigStrategy, error) {
	rows, e := r.rows(ctx, tx, where, orderBy)
	if e != nil {
		return entity.ConfigStrategy{}, e
	}
	if len(rows) == 0 {
		return entity.ConfigStrategy{}, gorm.ErrRecordNotFound
	}
	return rows[0], nil
}
func (r *ConfigStrategyImpl) ListByPage(ctx context.Context, tx *gorm.DB, where map[string]interface{}, or map[string][]interface{}, page, size int, orderBy, groupBy string) (int64, []entity.ConfigStrategy, error) {
	rows, e := r.rows(ctx, tx, where, orderBy)
	if e != nil {
		return 0, nil, e
	}
	total := int64(len(rows))
	if size > 0 {
		start := size * (page - 1)
		if start >= len(rows) {
			return total, []entity.ConfigStrategy{}, nil
		}
		end := start + size
		if end > len(rows) {
			end = len(rows)
		}
		rows = rows[start:end]
	}
	return total, rows, nil
}
func (r *ConfigStrategyImpl) List(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy, groupBy string) (int64, []entity.ConfigStrategy, error) {
	rows, e := r.rows(ctx, tx, where, orderBy)
	return int64(len(rows)), rows, e
}
func (r *ConfigStrategyImpl) Update(ctx context.Context, tx *gorm.DB, where map[string]interface{}, update map[string]interface{}) error {
	row, e := r.FindOne(ctx, tx, where, "")
	if e != nil {
		return e
	}
	key := legacyKey(row.GroupName, row.ItemKey)
	if tx == nil {
		tx = r.db
	}
	data := map[string]interface{}{}
	if v, ok := update["item_value"]; ok {
		d, t := valueFromConfig(fmt.Sprint(v))
		data["config_value"] = d
		data["config_text"] = fmt.Sprint(v)
		data["value_type"] = strings.ToUpper(t)
	}
	if v, ok := update["is_enabled"]; ok {
		data["status"] = v
	}
	if v, ok := update["description"]; ok {
		data["description"] = v
	}
	return tx.WithContext(ctx).Model(entity.ConfigStrategyThreshold{}).Where("config_key = ?", key).Updates(data).Error
}
func (r *ConfigStrategyImpl) Create(ctx context.Context, tx *gorm.DB, e *entity.ConfigStrategy) (uint, error) {
	if e == nil {
		return 0, fmt.Errorf("nil config_strategy")
	}
	if tx == nil {
		tx = r.db
	}
	d, t := valueFromConfig(e.ItemValue)
	row := &entity.ConfigStrategyThreshold{ConfigKey: legacyKey(e.GroupName, e.ItemKey), ConfigValue: d, ConfigText: &e.ItemValue, ValueType: strings.ToUpper(t), Description: &e.Description, Status: e.IsEnabled}
	if err := tx.WithContext(ctx).Create(row).Error; err != nil {
		return 0, err
	}
	e.ID = row.ID
	return row.ID, nil
}
func (r *ConfigStrategyImpl) BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.ConfigStrategy) error {
	for _, e := range list {
		if _, err := r.Create(ctx, tx, e); err != nil {
			return err
		}
	}
	return nil
}

var _ repository.ConfigStrategyRepo = (*ConfigStrategyImpl)(nil)
