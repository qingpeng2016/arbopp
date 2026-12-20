package mysql

import (
	"context"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
	"time"
)

type BacktestManualEventImpl struct{ db *gorm.DB }

func NewBacktestManualEventImpl(db *gorm.DB) repository.BacktestManualEventRepo {
	return &BacktestManualEventImpl{db: db}
}
func (r *BacktestManualEventImpl) ListPending(ctx context.Context, limit int) ([]*entity.BacktestManualEvent, error) {
	var rows []*entity.BacktestManualEvent
	q := r.db.WithContext(ctx).Where("status = ?", entity.ManualEventPending).Order("id asc")
	if limit > 0 {
		q = q.Limit(limit)
	}
	return rows, q.Find(&rows).Error
}
func (r *BacktestManualEventImpl) Claim(ctx context.Context, id uint) (bool, error) {
	result := r.db.WithContext(ctx).Model(&entity.BacktestManualEvent{}).
		Where("id = ? AND status = ?", id, entity.ManualEventPending).
		Updates(map[string]interface{}{"status": entity.ManualEventRunning, "error_text": ""})
	return result.RowsAffected == 1, result.Error
}
func (r *BacktestManualEventImpl) RequeueStale(ctx context.Context, before time.Time) error {
	return r.db.WithContext(ctx).Model(&entity.BacktestManualEvent{}).
		Where("status = ? AND updated_at < ?", entity.ManualEventRunning, before).
		Updates(map[string]interface{}{"status": entity.ManualEventPending, "error_text": "requeued after stale RUNNING state"}).Error
}
func (r *BacktestManualEventImpl) Update(ctx context.Context, id uint, values map[string]interface{}) error {
	return r.db.WithContext(ctx).Model(&entity.BacktestManualEvent{}).Where("id = ?", id).Updates(values).Error
}
func (r *BacktestManualEventImpl) Create(ctx context.Context, tx *gorm.DB, event *entity.BacktestManualEvent) error {
	if tx == nil {
		tx = r.db
	}
	return tx.WithContext(ctx).Create(event).Error
}
