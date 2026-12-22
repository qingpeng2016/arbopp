package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"gorm.io/gorm"
)

// MonitorOrderRepo persists simulated strategy orders only.
type MonitorOrderRepo interface {
	BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.MonitorOrder) error
}
