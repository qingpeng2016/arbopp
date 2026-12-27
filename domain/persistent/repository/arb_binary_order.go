package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"gorm.io/gorm"
)

type ArbBinaryOrderRepo interface {
	// ClaimRepairs locks and revalidates every original leg before reserving the entire repair batch.
	ClaimRepairs(ctx context.Context, legs, repairs []*entity.ArbBinaryOrder) (bool, error)
	ListRepairSources(ctx context.Context) ([]*entity.ArbBinaryOrder, error)
	MarkRepairBlockedByArbOppNo(ctx context.Context, arbOppNo, reason string) error
	ListRepairs(ctx context.Context, source string) ([]*entity.ArbBinaryOrder, error)
	BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.ArbBinaryOrder) error
	DeleteWhere(ctx context.Context, tx *gorm.DB, where map[string]interface{}) error
	// ListForFillSync 待回补成交的实盘单（有 platform_order_id）。
	ListForFillSync(ctx context.Context, limit int, onlyMissing bool) ([]*entity.ArbBinaryOrder, error)
	UpdateFill(ctx context.Context, id uint, tradeQty, fee, tradePrice float64, status, errMsg string) error
	UpdateFromHedgeAck(ctx context.Context, id uint, tradeQty, fee, tradePrice float64, status, errMsg, platformOrderID, clientOrderID string) error
	FindByClientOrderID(ctx context.Context, clientOrderID string) (*entity.ArbBinaryOrder, error)
	FindLatestRoutedPeer(ctx context.Context, mapKey, platform string) (*entity.ArbBinaryOrder, error)
	// ListByArbOppNo 按内存业务单号聚合各腿。
	ListByArbOppNo(ctx context.Context, arbOppNo string) ([]*entity.ArbBinaryOrder, error)
	// ListAllByArbOppNo 按机会号聚合原始腿和 LEG_REPAIR 补腿。
	ListAllByArbOppNo(ctx context.Context, arbOppNo string) ([]*entity.ArbBinaryOrder, error)
	// HasNonTerminalByMapKey 该 map_key 是否仍有未终态订单（阻塞新开仓）。
	HasNonTerminalByMapKey(ctx context.Context, mapKey string) (bool, error)
	// ListNonTerminalMapKeys 所有仍有未终态订单的 map_key（reconcile 刷入内存，WS 热路径只读内存）。
	ListNonTerminalMapKeys(ctx context.Context) ([]string, error)
	ListArbOppNosPendingNotify(ctx context.Context, limit int) ([]string, error)
	MarkNotifySentByArbOppNo(ctx context.Context, arbOppNo string) error
	MarkNotifySentByID(ctx context.Context, id uint) error
	// ListArbOppNosPendingSuccessNotify 查找尚未发送双平台成交结果的机会号。
	ListArbOppNosPendingSuccessNotify(ctx context.Context, limit int) ([]string, error)
	// MarkSuccessNotifySentByArbOppNo 标记机会号的成功结果已经发送。
	MarkSuccessNotifySentByArbOppNo(ctx context.Context, arbOppNo string) error
	// UpdateAppendArbOppNo links an append opportunity back to its original orders.
	UpdateAppendArbOppNo(ctx context.Context, sourceArbOppNo, appendArbOppNo string) error
	// BackfillTradeAmount 有成交份额但 trade_amount/trade_price 为空时用限价回填（含 is_sim）。
	BackfillTradeAmount(ctx context.Context, limit int) (int64, error)
	// SumTradeQtyByPlatformOrder 汇总该平台单号已落库的成交份额，重启回补时用来扣掉已经对冲过的部分（按 strategy_mode 或旧 strategy_type 过滤）。
	SumTradeQtyByPlatformOrder(ctx context.Context, strategyModeOrType, platform, platformOrderID string) (float64, error)
	// ListByStrategyType 拉出该策略类型的全部订单。
	ListByStrategyType(ctx context.Context, strategyType string) ([]*entity.ArbBinaryOrder, error)
	// ListByStrategyMode 拉出该策略模式（如 MAKER_ARB / WS_TAKER）的全部订单，供利润表按真实成交重算。
	ListByStrategyMode(ctx context.Context, strategyMode string) ([]*entity.ArbBinaryOrder, error)
}
