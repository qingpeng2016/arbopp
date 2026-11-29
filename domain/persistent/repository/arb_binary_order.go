package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"gorm.io/gorm"
)

type ArbBinaryOrderRepo interface {
	BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.ArbBinaryOrder) error
	DeleteWhere(ctx context.Context, tx *gorm.DB, where map[string]interface{}) error
	// ListForFillSync 待回补成交的实盘单（有 platform_order_id）。
	ListForFillSync(ctx context.Context, limit int, onlyMissing bool) ([]*entity.ArbBinaryOrder, error)
	UpdateFill(ctx context.Context, id uint, tradeQty, fee, tradePrice float64, status, errMsg string) error
	UpdateFromHedgeAck(ctx context.Context, id uint, tradeQty, fee, tradePrice float64, status, errMsg, platformOrderID, clientOrderID string) error
	FindByClientOrderID(ctx context.Context, clientOrderID string) (*entity.ArbBinaryOrder, error)
	FindLatestRoutedPeer(ctx context.Context, mapKey, platform string) (*entity.ArbBinaryOrder, error)
	// ListByArbOppID 某机会下全部实盘单。
	ListByArbOppID(ctx context.Context, arbOppID uint) ([]*entity.ArbBinaryOrder, error)
	// HasNonTerminalByMapKey 该 map_key 是否仍有未终态订单（阻塞新开仓）。
	HasNonTerminalByMapKey(ctx context.Context, mapKey string) (bool, error)
	// ListNonTerminalMapKeys 所有仍有未终态订单的 map_key（reconcile 刷入内存，WS 热路径只读内存）。
	ListNonTerminalMapKeys(ctx context.Context) ([]string, error)
	ListArbOppIDsPendingNotify(ctx context.Context, limit int) ([]uint, error)
	MarkNotifySentByArbOppID(ctx context.Context, arbOppID uint) error
	// BackfillTradeAmount 有成交份额但 trade_amount/trade_price 为空时用限价回填（含 is_sim）。
	BackfillTradeAmount(ctx context.Context, limit int) (int64, error)
}