package onextwo

import "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"

const (
	ThresholdKeyYesTriple = "1x2_yes_triple_max_cost"
	ThresholdKeyNoTriple  = "1x2_no_triple_max_cost"
	OppKindYesTriple      = "ONE_X2_YES_TRIPLE"
	OppKindNoTriple       = "ONE_X2_NO_TRIPLE"
	StrategyTypeYesTriple = "ONE_X2_YES_TRIPLE"
	StrategyTypeNoTriple  = "ONE_X2_NO_TRIPLE"
)

// Limits 1X2 三路全覆盖阈值与下单量（与 yesno 共用 min_order_qty / max_order_qty）。
type Limits struct {
	YesTripleMax         float64
	NoTripleMax          float64
	MinOrderQty          float64
	MaxOrderQty          float64
	FillShareMismatchPct float64
	AmountLimits         yesno.AmountLimits
}