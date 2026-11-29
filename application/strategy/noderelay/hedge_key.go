package noderelay

import "strings"

// HedgeLegDedupeKey 幂等键：同 arb 多腿（1×2 双 Poly）按腿区分，防网络重传仍用整键。
func HedgeLegDedupeKey(cmd HedgeCmd) string {
	arb := strings.TrimSpace(cmd.ArbID)
	leg := hedgeLegBookKey(cmd)
	if arb == "" {
		return leg
	}
	if leg == "" {
		return arb
	}
	return arb + "|" + leg
}

func hedgeLegBookKey(cmd HedgeCmd) string {
	if b := strings.TrimSpace(cmd.BookID); b != "" {
		return b
	}
	if t := strings.TrimSpace(cmd.LegTokenID); t != "" {
		return t
	}
	return strings.TrimSpace(cmd.PlatformMarketOutcomeID)
}

// LegClientOrderID HEDGE 腿关联键；对端 RELAY_IN 落库 client_order_id 与之对齐（共享库成对）。
func LegClientOrderID(arbID string, cmd HedgeCmd) string {
	if cid := strings.TrimSpace(cmd.ClientOrderID); cid != "" {
		return cid
	}
	arbID = strings.TrimSpace(arbID)
	leg := hedgeLegBookKey(cmd)
	if arbID == "" {
		return leg
	}
	if leg == "" {
		return arbID
	}
	return arbID + "|" + leg
}