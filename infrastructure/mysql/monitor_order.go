package mysql

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
)

type MonitorOrderImpl struct{ db *gorm.DB }

func NewMonitorOrderImpl(db *gorm.DB) repository.MonitorOrderRepo {
	return &MonitorOrderImpl{db: db}
}

func (r *MonitorOrderImpl) BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.MonitorOrder) error {
	if len(list) == 0 {
		return nil
	}
	if tx == nil {
		tx = r.db
	}
	return tx.WithContext(ctx).CreateInBatches(list, 100).Error
}
