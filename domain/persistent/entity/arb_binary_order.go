package entity

import (
	"time"

	"github.com/shopspring/decimal"
)

// 下单触发来源（orders.order_trigger）。
const (
	OrderTriggerLocal    = "LOCAL"     // 本机策略 Fire，本机直连交易所
	OrderTriggerRelayIn  = "RELAY_IN"  // 内网 TCP HEDGE，对端 Fire、本机执单
	OrderTriggerRelayOut = "RELAY_OUT" // 本机 Fire，单腿经内网发往对端代下
)

// ArbBinaryOrder 实盘 strategy_entry 组合腿下单（表 orders；回测见 BacktestOrder）。
type ArbBinaryOrder struct {
	ID                      uint            `gorm:"primaryKey;column:id;type:bigint unsigned;not null;autoIncrement"`
	BacktestTaskID          uint            `gorm:"column:backtest_task_id;type:bigint unsigned;not null;default:0"`
	StrategyType            string          `gorm:"column:strategy_type;type:varchar(32);not null;default:''"`
	StrategyMode            string          `gorm:"column:strategy_mode;type:varchar(32);not null;default:WS_TAKER"`
	ArbOppNo                string          `gorm:"column:arb_opp_no;type:varchar(64);not null;default:''"`
	AppendArbOppNo          string          `gorm:"column:append_arb_opp_no;type:varchar(64);not null;default:''"`
	TimeList                string          `gorm:"column:time_list;type:text;not null;default:''"`
	MapKey                  string          `gorm:"column:map_key;type:varchar(192);not null"`
	SideNo                  uint8           `gorm:"column:side_no;type:tinyint unsigned;not null"`
	Platform                string          `gorm:"column:platform;type:varchar(32);not null"`
	PlatformMarketOutcomeID string          `gorm:"column:platform_market_outcome_id;type:varchar(255);not null;default:''"`
	TokenID                 string          `gorm:"column:token_id;type:varchar(255);not null;default:''"`
	ClientOrderID           string          `gorm:"column:client_order_id;type:varchar(64);not null;default:''"`
	PlatformOrderID         string          `gorm:"column:platform_order_id;type:varchar(128);not null;default:''"`
	Side                    string          `gorm:"column:side;type:varchar(8);not null"`
	Action                  string          `gorm:"column:action;type:varchar(16);not null;default:BUY"`
	Price                   decimal.Decimal `gorm:"column:price;type:decimal(20,8);not null"`
	Qty                     decimal.Decimal `gorm:"column:qty;type:decimal(20,8);not null"`
	TradeQty                decimal.Decimal `gorm:"column:trade_qty;type:decimal(20,8);not null;default:0"`    // 实际成交份额（fill sync 回填）
	TradePrice              decimal.Decimal `gorm:"column:trade_price;type:decimal(20,8);not null;default:0"`  // 实际成交均价
	TradeAmount             decimal.Decimal `gorm:"column:trade_amount;type:decimal(20,8);not null;default:0"` // trade_price*trade_qty
	Fee                     decimal.Decimal `gorm:"column:fee;type:decimal(20,8);not null;default:0"`
	Status                  string          `gorm:"column:status;type:varchar(32);not null"`
	OrderTrigger            string          `gorm:"column:order_trigger;type:varchar(16);not null;default:LOCAL"`
	IsSim                   int             `gorm:"column:is_sim;type:tinyint(1);not null;default:0"`              // 1=模拟盘，order_fill_sync 不回查交易所
	Node                    string          `gorm:"column:node;type:varchar(16);not null;default:''"`              // 写单节点 --node
	NotifySent              int             `gorm:"column:notify_sent;type:tinyint(1);not null;default:0"`         // 1=套利结果 Lark 已发
	SuccessNotifySent       int             `gorm:"column:success_notify_sent;type:tinyint(1);not null;default:0"` // 1=双平台成交后的套利结果 Lark 已发
	RepairBlocked           int             `gorm:"column:repair_blocked;type:tinyint(1);not null;default:0"`      // 1=补腿遇到终态异常，停止继续尝试
	ErrMsg                  string          `gorm:"column:err_msg;type:varchar(1024);not null;default:''"`
	SentAt                  time.Time       `gorm:"column:sent_at;type:datetime;not null"`
	CreatedAt               time.Time       `gorm:"column:created_at;type:datetime;not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt               time.Time       `gorm:"column:updated_at;type:datetime;not null;default:CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP"`
}

func (ArbBinaryOrder) TableName() string {
	return "orders"
}
