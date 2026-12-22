package entity

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

const StrategyTypeLegRepair = "LEG_REPAIR"

func StrategyLegCount(kind string) int {
	switch kind {
	case StrategyTypeBinaryYesNo, StrategyTypeHandicapHalfYesNo, StrategyTypeTotalHalfYesNo, StrategyTypeOneX2VsHalfSpread2Leg:
		return 2
	case StrategyTypeOneX2YesTriple, StrategyTypeOneX2NoTriple, StrategyTypeOneX2VsHalfSpread3Leg, StrategyTypeOneX2NoVsHalfSpread3Leg:
		return 3
	}
	return 0
}

// GuaranteedPayout considers every settlement. With three NO legs exactly
// one loses, so the worst case excludes the largest fill.
func GuaranteedPayout(kind string, fills []float64) float64 {
	if len(fills) == 0 {
		return 0
	}
	var total, highest float64
	lowest := math.Inf(1)
	for _, q := range fills {
		total += q
		lowest = math.Min(lowest, q)
		highest = math.Max(highest, q)
	}
	if StrategyPayoutMultiplier(kind) == 2 {
		return total - highest
	}
	return lowest
}

func RepairOrderNo(id uint) string { return fmt.Sprintf("leg-repair-%d", id) }

// Mark new live sources explicitly. Deploying wider eligibility must never
// turn pre-upgrade history into new orders, even after a restart.
func WithRepairVersion(timeline string) string {
	m := make(map[string]json.RawMessage)
	if timeline != "" && (json.Unmarshal([]byte(timeline), &m) != nil || m == nil) {
		return timeline
	}
	m["repair_version"] = json.RawMessage("2")
	b, _ := json.Marshal(m)
	return string(b)
}

func (o *ArbBinaryOrder) RepairSource() bool {
	if o == nil || o.ID == 0 || o.IsSim != 0 || o.OrderTrigger != OrderTriggerLocal || o.StrategyMode != StrategyModeWSTaker || o.Action != "BUY" || StrategyLegCount(o.StrategyType) == 0 || o.MapKey == "" || o.ArbOppNo == "" {
		return false
	}
	var m struct {
		Version int `json:"repair_version"`
	}
	return json.Unmarshal([]byte(o.TimeList), &m) == nil && m.Version == 2
}

func (o *ArbBinaryOrder) RetryableTickRejection(id string) bool {
	return o.ArbOppNo == id && o.Status == "ERROR" && o.PlatformOrderID == "" && o.TradeQty.IsZero() && strings.Contains(strings.ToLower(o.ErrMsg), "minimum tick size rule")
}
