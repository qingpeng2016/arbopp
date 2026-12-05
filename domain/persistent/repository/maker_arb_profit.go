package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"gorm.io/gorm"
)

type MakerArbProfitRepo interface {
	Create(ctx context.Context, tx *gorm.DB, row *entity.MakerArbProfit) error
	// BackfillFromOrders 把 orders 里尚未入利润表的 maker_arb 补一行（无盘口快照，理论值=实际成交）。
	BackfillFromOrders(ctx context.Context) (int64, error)
}
