package strategyentry

import (
	"context"
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// CheckFBLegMarketLocked asks fb_browser_executor whether the 1X2 selection is locked (fail-closed on error).
func CheckFBLegMarketLocked(ctx context.Context, exec httprepo.FBExecutorRepo, oc *persistententity.MarketOutcome) (locked bool, detail string, err error) {
	if exec == nil || oc == nil {
		return false, "", nil
	}
	if !strings.EqualFold(strings.TrimSpace(oc.Platform), appcommon.PlatformFB) {
		return false, "", nil
	}
	cfg, err := broker.ParseFBOutcomeConfig(oc)
	if err != nil {
		return true, err.Error(), err
	}
	req := httpentity.FBMarketLockReq{
		MatchID:       cfg.MatchID,
		MarketID:      cfg.MarketID,
		MarketType:    cfg.MarketType,
		Period:        cfg.Period,
		SelectionType: cfg.Selection,
	}
	resp, err := exec.MarketLocked(ctx, req)
	if err != nil {
		return true, err.Error(), err
	}
	if !resp.OK {
		reason := strings.TrimSpace(resp.Reason)
		if reason == "" {
			reason = "market_lock_check_failed"
		}
		return true, reason, nil
	}
	if resp.Locked {
		reason := strings.TrimSpace(resp.Reason)
		if reason == "" {
			reason = "market_locked"
		}
		return true, reason, nil
	}
	return false, "", nil
}