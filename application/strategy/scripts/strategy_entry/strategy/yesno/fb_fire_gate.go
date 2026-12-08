package yesno

import (
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

// BlockFireIfFBLegLocked live Fire 前：任一 FB 腿封盘则双腿（含 Poly）均不发。
func BlockFireIfFBLegLocked(ops *watchgroup.Ops, legs ...ExecSide) (blocked bool, reason string) {
	if ops == nil || ops.FBLegMarketLocked == nil {
		return false, ""
	}
	for _, leg := range legs {
		if !strings.EqualFold(strings.TrimSpace(leg.Platform), appcommon.PlatformFB) {
			continue
		}
		if leg.Index < 0 {
			continue
		}
		locked, why := ops.FBLegMarketLocked(leg.Index)
		if locked {
			if strings.TrimSpace(why) == "" {
				why = "fb_market_locked"
			}
			return true, why
		}
	}
	return false, ""
}