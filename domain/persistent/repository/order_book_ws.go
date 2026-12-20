package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"gorm.io/gorm"
)

type OrderBookWSRepo interface {
	BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.OrderBookWS) error
	ListByMapKey(ctx context.Context, mapKey string) ([]entity.OrderBookWS, error)
}
