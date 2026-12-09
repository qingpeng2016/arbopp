package yesno

import (
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

// BlockFireIfFBPrecheck live Fire 前：读策略内存校准位 + 封盘；任一 FB 腿不通过则双腿（含 Poly）均不发。
func BlockFireIfFBPrecheck(ops *watchgroup.Ops, legs ...ExecSide) (blocked bool, reason string) {
	for _, leg := range legs {
		if !strings.EqualFold(strings.TrimSpace(leg.Platform), appcommon.PlatformFB) {
			continue
		}
		if leg.Index < 0 {
			continue
		}
		if ops == nil || ops.FBFirePrecheck == nil {
			return true, "fb_fire_precheck_unconfigured"
		}
		blocked, why := ops.FBFirePrecheck(leg.Index)
		if blocked {
			if strings.TrimSpace(why) == "" {
				why = "fb_fire_precheck_failed"
			}
			return true, why
		}
	}
	return false, ""
}

// BlockFireIfFBLegLocked 兼容旧名；实现已改为内存门禁。
func BlockFireIfFBLegLocked(ops *watchgroup.Ops, legs ...ExecSide) (blocked bool, reason string) {
	return BlockFireIfFBPrecheck(ops, legs...)
}