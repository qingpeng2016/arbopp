package entity

// MonitorOrder is the simulated strategy order ledger. It deliberately keeps
// the same columns as orders so strategy output can be inspected without
// entering the live order/fill-sync pipeline.
type MonitorOrder ArbBinaryOrder

func (MonitorOrder) TableName() string { return "monitor_order" }
