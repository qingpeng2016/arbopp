package repository

import (
	"context"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"gorm.io/gorm"
	"time"
)

type BacktestManualEventRepo interface {
	ListPending(ctx context.Context, limit int) ([]*entity.BacktestManualEvent, error)
	RequeueStale(ctx context.Context, before time.Time) error
	Claim(ctx context.Context, id uint) (bool, error)
	Update(ctx context.Context, id uint, values map[string]interface{}) error
	Create(ctx context.Context, tx *gorm.DB, event *entity.BacktestManualEvent) error
}
