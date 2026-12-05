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
	FindByArbOppNo(ctx context.Context, arbOppNo string) (*entity.MakerArbProfit, error)
	// UpdateSettlement 按 arb_opp_no 写入结算字段。没有旧行时插入。不覆盖盘口理论份额。
	UpdateSettlement(ctx context.Context, row *entity.MakerArbProfit) error
	// EventEndTimes 返回该 map_key 上场次填写的结束时间原文。
	EventEndTimes(ctx context.Context, mapKey string) ([]string, error)
}
