package orderfillsync

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// syncFB 只回查已提交的注单，查不到、缺少实际本金或赔率均不能推断成交。
func (s *Sync) syncFB(ctx context.Context, row *entity.ArbBinaryOrder) (bool, error) {
	if s.platformRepo == nil {
		return false, errUnavailable("FB")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	p, err := s.platformRepo.FindOne(ctx, nil, map[string]interface{}{"slug = ?": "FB"}, "")
	if err != nil {
		return false, err
	}
	var session struct {
		APIBase string `json:"api_base"`
		Token   string `json:"token"`
	}
	if p.UserToken == nil || json.Unmarshal([]byte(*p.UserToken), &session) != nil ||
		session.Token == "" || session.APIBase == "" {
		return false, errUnavailable("FB")
	}
	hit, ok := broker.LookupFBOrder(ctx, strings.TrimRight(strings.TrimSpace(session.APIBase), "/"),
		strings.TrimSpace(session.Token), strings.TrimSpace(row.PlatformOrderID), true)
	if !ok {
		return false, ctx.Err()
	}
	fill, price, status, reason := fbResult(hit, row.Qty.InexactFloat64())
	if status == "PENDING" {
		return false, nil
	}
	err = s.orderRepo.UpdateFill(ctx, row.ID, fill, 0, price, status, reason)
	return err == nil, err
}

func fbResult(hit broker.FBOrderHit, qty float64) (float64, float64, string, string) {
	switch hit.Status {
	case 2, 3:
		return 0, 0, "ERROR", strings.TrimSpace(fmt.Sprintf("fb bet rejected: order status %d %s", hit.Status, hit.Reason))
	case 4, 5:
		if hit.Stake > 0 && hit.Odds > 1 {
			fill := broker.FBUSDSharesFromCNYPayout(hit.Stake * hit.Odds)
			if fill > 0 {
				return fill, 1 / hit.Odds, statusFromFill(fill, qty), ""
			}
		}
	}
	return 0, 0, "PENDING", ""
}
