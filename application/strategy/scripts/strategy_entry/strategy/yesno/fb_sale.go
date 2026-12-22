package yesno

import (
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

// FBSaleSkipReason 保留通用 FB 开盘检查，具体成交由串行发单结果确认。
func FBSaleSkipReason(ops *watchgroup.Ops, legs ...ExecSide) string {
	return FBSaleCheck(ops, map[string]any{}, legs...)
}

func FBSaleCheck(ops *watchgroup.Ops, detail map[string]any, legs ...ExecSide) string {
	if ops == nil || ops.FBSaleOpen == nil {
		return ""
	}
	var checks []map[string]any
	for _, leg := range legs {
		if !strings.EqualFold(leg.Platform, appcommon.PlatformFB) {
			continue
		}
		detail["stage"] = "fb_sale"
		check := map[string]any{"outcome_index": leg.Index}
		start := time.Now()
		open, err := ops.FBSaleOpen(leg.Index, check)
		check["open"] = open
		check["error"] = err != nil
		check["elapsed_ms"] = time.Since(start).Milliseconds()
		checks = append(checks, check)
		detail["fb_sale"] = checks
		if err != nil {
			return "fb_sale_check_failed"
		}
		if !open {
			return "fb_sale_closed"
		}
	}
	return ""
}

// PolyMarketCheck verifies the CLOB market still exists before the FB leg is
// sent. It intentionally accepts an empty book because a maker market may have
// no resting asks while still accepting orders.
func PolyMarketCheck(ops *watchgroup.Ops, detail map[string]any, legs ...ExecSide) string {
	if ops == nil || ops.PolyMarketOpen == nil {
		return ""
	}
	hasFB, hasPoly := false, false
	for _, leg := range legs {
		if strings.EqualFold(leg.Platform, appcommon.PlatformFB) {
			hasFB = true
		}
		if strings.EqualFold(leg.Platform, appcommon.PlatformPolymarket) {
			hasPoly = true
		}
	}
	if !hasFB || !hasPoly {
		return ""
	}
	checks := make([]map[string]any, 0, len(legs))
	for _, leg := range legs {
		if !strings.EqualFold(leg.Platform, appcommon.PlatformPolymarket) {
			continue
		}
		token := leg.YesToken
		if strings.TrimSpace(token) == "" {
			token = leg.NoToken
		}
		check := map[string]any{"outcome_index": leg.Index, "token_id": token}
		start := time.Now()
		err := ops.PolyMarketOpen(strings.TrimSpace(token))
		check["open"] = err == nil
		check["error"] = err != nil
		check["elapsed_ms"] = time.Since(start).Milliseconds()
		if err != nil {
			check["error_text"] = err.Error()
		}
		checks = append(checks, check)
		if err != nil {
			if detail != nil {
				detail["stage"] = "poly_market"
				detail["poly_market"] = checks
			}
			return "poly_market_unavailable"
		}
	}
	if detail != nil {
		detail["poly_market"] = checks
	}
	return ""
}
