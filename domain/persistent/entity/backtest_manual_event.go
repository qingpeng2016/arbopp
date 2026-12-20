package entity

import "time"

const (
	ManualEventPending   = "PENDING"
	ManualEventRunning   = "RUNNING"
	ManualEventCompleted = "COMPLETED"
	ManualEventFailed    = "FAILED"
)

// BacktestManualEvent 手动事件触发式回测事件。
type BacktestManualEvent struct {
	ID        uint      `gorm:"primaryKey;column:id;type:bigint unsigned;not null;autoIncrement"`
	EventType string    `gorm:"column:event_type;type:varchar(64);not null"`
	Payload   string    `gorm:"column:payload;type:json;not null"`
	Status    string    `gorm:"column:status;type:varchar(24);not null;default:PENDING"`
	Result    string    `gorm:"column:result;type:json"`
	ErrorText string    `gorm:"column:error_text;type:varchar(1024);not null;default:''"`
	CreatedAt time.Time `gorm:"column:created_at;type:datetime;not null;default:CURRENT_TIMESTAMP"`
	UpdatedAt time.Time `gorm:"column:updated_at;type:datetime;not null;default:CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP"`
}

func (BacktestManualEvent) TableName() string { return "backtest_manual_event" }
