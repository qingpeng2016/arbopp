package entity

import (
	"time"

	"github.com/shopspring/decimal"
)

// ConfigStrategyMarker Maker 挂单套利策略独立配置表（表 config_strategy_marker）。
type ConfigStrategyMarker struct {
	ID          uint            `gorm:"primaryKey;column:id;type:bigint unsigned;not null;autoIncrement"`
	ConfigKey   string          `gorm:"column:config_key;type:varchar(64);not null"`
	ConfigValue decimal.Decimal `gorm:"column:config_value;type:decimal(20,8);not null"`
	ConfigText  *string         `gorm:"column:config_text;type:text;default:null"`
	ValueType   string          `gorm:"column:value_type;type:varchar(16);not null;default:DECIMAL"`
	Description *string         `gorm:"column:description;type:varchar(500)"`
	Status      int             `gorm:"column:status;type:tinyint;not null;default:1"`
	CreatedAt   time.Time       `gorm:"column:created_at;type:datetime;not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt   time.Time       `gorm:"column:updated_at;type:datetime;not null;default:CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP"`
}

func (ConfigStrategyMarker) TableName() string {
	return "config_strategy_marker"
}
