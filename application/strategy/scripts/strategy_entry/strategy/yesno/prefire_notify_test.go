package yesno

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
)

func TestPrefireBlockedNotificationRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var notices []string
		r := Entry(&watchgroup.Watch{MapKey: "match", Ops: watchgroup.Ops{
			NotifyPrefireBlocked: func(_ context.Context, _ string, fields []notification.FieldPair) error {
				for _, field := range fields {
					if field.Key == "skip_order_reason" {
						notices = append(notices, field.Value)
					}
				}
				return nil
			},
		}})
		at := time.Now()
		r.notifyPrefireBlocked(FilledPick{}, .95, "fb_poly_jump_short_window", at)
		synctest.Wait()
		r.notifyPrefireBlocked(FilledPick{}, .95, "fb_poly_jump_short_window", at.Add(time.Second))
		r.notifyPrefireBlocked(FilledPick{}, .95, "fb_poly_rest_cost_limit", at.Add(time.Second))
		synctest.Wait()
		// 封盘已有独立通知，不重复发；成功通过风控也不发拦截消息。
		r.notifyPrefireBlocked(FilledPick{}, .95, "fb_sale_closed", at.Add(time.Second))
		r.notifyPrefireBlocked(FilledPick{}, .95, "", at.Add(time.Second))
		synctest.Wait()
		if len(notices) != 2 {
			t.Fatalf("notices=%v", notices)
		}
		r.notifyPrefireBlocked(FilledPick{}, .95, "fb_poly_jump_short_window", at.Add(prefireNotifyInterval))
		synctest.Wait()
		if len(notices) != 3 {
			t.Fatalf("notices=%v", notices)
		}
	})
}
