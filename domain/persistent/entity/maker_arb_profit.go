package entity

import (
	"time"

	"github.com/shopspring/decimal"
)

// MakerArbProfit 一笔 maker_arb（arb_opp_no）的利润汇总。亏损同样落库。
type MakerArbProfit struct {
	ID                uint            `gorm:"primaryKey;column:id;type:bigint unsigned;not null;autoIncrement"`
	ArbOppNo          string          `gorm:"column:arb_opp_no;type:varchar(64);not null;uniqueIndex:uk_maker_arb_profit_opp"`
	StrategyMode      string          `gorm:"column:strategy_mode;type:varchar(32);not null;default:MAKER_ARB"`
	StrategyType      string          `gorm:"column:strategy_type;type:varchar(32);not null;default:BINARY_YES_NO"`
	MapKey            string          `gorm:"column:map_key;type:varchar(192);not null;default:''"`
	IsSim             int             `gorm:"column:is_sim;type:tinyint(1);not null;default:0"`
	Node              string          `gorm:"column:node;type:varchar(16);not null;default:''"`
	HedgeStatus       string          `gorm:"column:hedge_status;type:varchar(16);not null;default:''"`
	SXShares          decimal.Decimal `gorm:"column:sx_shares;type:decimal(20,8);not null;default:0"`
	PolyShares        decimal.Decimal `gorm:"column:poly_shares;type:decimal(20,8);not null;default:0"`
	MatchedShares     decimal.Decimal `gorm:"column:matched_shares;type:decimal(20,8);not null;default:0"`
	SXPrice           decimal.Decimal `gorm:"column:sx_price;type:decimal(20,8);not null;default:0"`
	PolyPrice         decimal.Decimal `gorm:"column:poly_price;type:decimal(20,8);not null;default:0"`
	CostUSDC          decimal.Decimal `gorm:"column:cost_usdc;type:decimal(20,8);not null;default:0"`
	FeeUSDC           decimal.Decimal `gorm:"column:fee_usdc;type:decimal(20,8);not null;default:0"`
	PayoutUSDC        decimal.Decimal `gorm:"column:payout_usdc;type:decimal(20,8);not null;default:0"`
	ProfitUSDC        decimal.Decimal `gorm:"column:profit_usdc;type:decimal(20,8);not null;default:0"` // 最差赛果利润，等于 min_profit_usdc
	MinProfitUSDC     decimal.Decimal `gorm:"column:min_profit_usdc;type:decimal(20,8);not null;default:0"`
	MaxProfitUSDC     decimal.Decimal `gorm:"column:max_profit_usdc;type:decimal(20,8);not null;default:0"`
	AvgProfitUSDC     decimal.Decimal `gorm:"column:avg_profit_usdc;type:decimal(20,8);not null;default:0"`
	MinAnnualized     decimal.Decimal `gorm:"column:min_annualized_rate;type:decimal(20,8);not null;default:0"` // 1=100%
	MaxAnnualized     decimal.Decimal `gorm:"column:max_annualized_rate;type:decimal(20,8);not null;default:0"`
	AvgAnnualized     decimal.Decimal `gorm:"column:avg_annualized_rate;type:decimal(20,8);not null;default:0"`
	SettleAt          *time.Time      `gorm:"column:settle_at;type:datetime"`
	HoldSeconds       int             `gorm:"column:hold_seconds;type:int;not null;default:0"`
	MinQuoteShares    decimal.Decimal `gorm:"column:min_quote_shares;type:decimal(20,8);not null;default:0"`
	MaxQuoteShares    decimal.Decimal `gorm:"column:max_quote_shares;type:decimal(20,8);not null;default:0"`
	QuoteShares       decimal.Decimal `gorm:"column:quote_shares;type:decimal(20,8);not null;default:0"`
	TheoMaxShares     decimal.Decimal `gorm:"column:theo_max_shares;type:decimal(20,8);not null;default:0"`
	TheoMaxProfitUSDC decimal.Decimal `gorm:"column:theo_max_profit_usdc;type:decimal(20,8);not null;default:0"`
	LimitReason       string          `gorm:"column:limit_reason;type:varchar(64);not null;default:''"`
	SnapshotJSON      string          `gorm:"column:snapshot_json;type:json"`
	ErrMsg            string          `gorm:"column:err_msg;type:varchar(1024);not null;default:''"`
	FilledAt          time.Time       `gorm:"column:filled_at;type:datetime;not null"`
	CreatedAt         time.Time       `gorm:"column:created_at;type:datetime;not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt         time.Time       `gorm:"column:updated_at;type:datetime;not null;default:CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP"`
}

func (MakerArbProfit) TableName() string { return "maker_arb_profit" }
