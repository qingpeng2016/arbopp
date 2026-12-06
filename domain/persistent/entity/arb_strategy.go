package entity

import "strings"

// StrategyMode 套利执行模式（orders.strategy_mode / maker_arb_profit.strategy_mode）。
const (
	// StrategyModeWSTaker 实时扫盘吃单模式（strategy_entry：双边 WS 监控盘口，发现价差立即双向吃单）。
	StrategyModeWSTaker = "WS_TAKER"
	// StrategyModeMakerArb 提前挂单做市套利模式（maker_arb：SX 侧提前 Maker GTC 挂单，成交后 Poly FAK 对冲）。
	StrategyModeMakerArb = "MAKER_ARB"
)

// StrategyType 必然事件套利策略类型（orders.strategy_type / maker_arb_profit.strategy_type）。
const (
	// StrategyTypeBinaryYesNo 二元互补套利（§5.2）：同一市场 YES + NO < 1，任意赛果赔付 1。
	StrategyTypeBinaryYesNo = "BINARY_YES_NO"
	// StrategyTypeHandicapHalfYesNo 半分让分互补套利（严格 .5 盘口，无走盘）：主让分 YES + 客受让 YES < 1，赔付 1。
	StrategyTypeHandicapHalfYesNo = "HANDICAP_HALF_YES_NO"
	// StrategyTypeTotalHalfYesNo 半分大小球互补套利（严格 .5 盘口，无走盘）：大球 Over YES + 小球 Under YES < 1，赔付 1。
	StrategyTypeTotalHalfYesNo = "TOTAL_HALF_YES_NO"
	// StrategyTypeOneX2YesTriple 足球 1X2 三路 YES 全覆盖套利（§5.1 情景一）：主胜YES + 平局YES + 客胜YES < 1，赔付 1。
	StrategyTypeOneX2YesTriple = "ONE_X2_YES_TRIPLE"
	// StrategyTypeOneX2NoTriple 足球 1X2 三路 NO 全覆盖套利（§5.1 情景二）：主胜NO + 平局NO + 客胜NO < 2，赔付 2。
	StrategyTypeOneX2NoTriple = "ONE_X2_NO_TRIPLE"
	// StrategyTypeOneX2VsHalfSpread2Leg 足球 1X2 与 ±0.5 让分两腿等价套利（§5.3 两市场 4 种组合）：总成本 < 1，赔付 1。
	StrategyTypeOneX2VsHalfSpread2Leg = "ONE_X2_VS_HALF_SPREAD_2LEG"
	// StrategyTypeOneX2VsHalfSpread3Leg 足球 1X2 与 ±0.5 让分三腿 YES 合成套利（§5.3 三市场 2 种组合）：总成本 < 1，赔付 1。
	StrategyTypeOneX2VsHalfSpread3Leg = "ONE_X2_VS_HALF_SPREAD_3LEG"
	// StrategyTypeOneX2NoVsHalfSpread3Leg 足球 1X2 NO 与 ±0.5 让分 NO 三腿合成套利（§5.1 情景二 × §5.3 对偶 2 种组合）：总成本 < 2，赔付 2。
	StrategyTypeOneX2NoVsHalfSpread3Leg = "ONE_X2_NO_VS_HALF_SPREAD_3LEG"

	// LegacyStrategyTypeMakerArb 历史版本 orders.strategy_type 写入的旧值，仅用于兼容旧行读取/迁移。
	LegacyStrategyTypeMakerArb = "maker_arb"
)

// IsMakerArbMode 判断一笔订单是否属于提前挂单做市套利模式（兼容历史 strategy_type='maker_arb' 旧行）。
func IsMakerArbMode(strategyMode, strategyType string) bool {
	if strings.EqualFold(strings.TrimSpace(strategyMode), StrategyModeMakerArb) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(strategyType), LegacyStrategyTypeMakerArb)
}

// NormalizeMakerArbStrategyType 规范化 strategy_type，将空串或旧值 maker_arb 归并为 BINARY_YES_NO。
func NormalizeMakerArbStrategyType(strategyType string) string {
	s := strings.TrimSpace(strategyType)
	if s == "" || strings.EqualFold(s, LegacyStrategyTypeMakerArb) {
		return StrategyTypeBinaryYesNo
	}
	return s
}

// StrategyPayoutMultiplier 返回对应套利策略的每份必然赔付倍数（1.0 或 2.0）。
func StrategyPayoutMultiplier(strategyType string) float64 {
	switch strings.ToUpper(strings.TrimSpace(strategyType)) {
	case StrategyTypeOneX2NoTriple, StrategyTypeOneX2NoVsHalfSpread3Leg:
		return 2.0
	default:
		return 1.0
	}
}
