package yesno

import (
	"context"
	"strconv"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"go.uber.org/zap"
)

const prefireNotifyInterval = 30 * time.Second

// notifyPrefireBlocked 在 Runner.orderMu 内调用。每场比赛、每个拦截原因 30 秒内只报一次，
// 避免行情持续突变时每次 WS 更新都刷屏；其它原因立即通知。
// fb_sale_closed 已由 FB 实时报价封盘通知处理，避免对同一次封盘重复发消息。
func (r *Runner) notifyPrefireBlocked(pick FilledPick, maxCost float64, reason string, now time.Time) {
	send := r.w.Ops.NotifyPrefireBlocked
	if send == nil || reason == "" || reason == "fb_sale_closed" {
		return
	}
	if last := r.prefireNotified[reason]; !last.IsZero() && now.Sub(last) < prefireNotifyInterval {
		return
	}
	if r.prefireNotified == nil {
		r.prefireNotified = make(map[string]time.Time)
	}
	r.prefireNotified[reason] = now
	fields := prefireBlockedFields(r.w.MapKey, pick, maxCost, reason)
	mapKey := r.w.MapKey
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := send(ctx, "strategy_entry 发现套利机会，下单前风控拦截", fields); err != nil {
			if log := logger.GetLogger(); log != nil {
				log.Warn("strategy_entry-prefire-notify-failed", zap.String("map_key", mapKey),
					zap.String("skip_order_reason", reason), zap.Error(err))
			}
		}
	}()
}

func prefireBlockedFields(mapKey string, pick FilledPick, maxCost float64, reason string) []notification.FieldPair {
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', 4, 64) }
	return []notification.FieldPair{
		{Key: "map_key", Value: mapKey},
		{Key: "比赛", Value: firstNonEmpty(pick.Yes.MatchName, pick.No.MatchName)},
		{Key: "拦截原因", Value: prefireReasonText(reason)},
		{Key: "skip_order_reason", Value: reason},
		{Key: "结果", Value: "两腿均未下单"},
		{Key: "side_a", Value: sideLabel(pick.Yes.Platform, pick.YesBuyYes)},
		{Key: "board_a", Value: pick.Yes.Board},
		{Key: "side_b", Value: sideLabel(pick.No.Platform, pick.NoBuyYes)},
		{Key: "board_b", Value: pick.No.Board},
		{Key: "发现机会价格 A / B", Value: f(SidePx(pick.Yes.Side, pick.YesBuyYes)) + " / " + f(SidePx(pick.No.Side, pick.NoBuyYes))},
		{Key: "计划份额", Value: f(pick.Qty)},
		{Key: "发现机会时每份成本 / 上限", Value: f(pick.Per) + " / " + f(maxCost)},
		{Key: "发现机会时预计利润 USD", Value: f(pick.Qty * (1 - pick.Per))},
	}
}

// prefireReasonText 与机会表 skip_order_reason 对应，通知中同时保留原始代码供排查。
func prefireReasonText(reason string) string {
	labels := map[string]string{
		"fb_sale_check_failed":            "FB 开盘状态查询失败",
		"fb_sale_closed":                  "FB 已封盘",
		"fb_poly_jump_short_window":       "Poly 卖一短周期价格突变，冷却中",
		"fb_poly_jump_long_window":        "Poly 卖一长周期价格突变，冷却中",
		"fb_poly_jump_rest_difference":    "Poly REST 卖一与发现机会时价格差异过大",
		"fb_poly_jump_warming_up":         "Poly 行情历史尚未积累完整窗口",
		"fb_poly_jump_history_overflow":   "Poly 突变检测窗口内历史记录不足",
		"fb_poly_jump_book_unavailable":   "Poly 盘口不可用或行情中断",
		"fb_poly_jump_token_missing":      "缺少实际买入方向的 Poly token",
		"fb_poly_jump_invalid_config":     "突变风控参数无效",
		"fb_poly_jump_unavailable":        "突变风控不可用",
		"fb_poly_rest_invalid_config":     "REST 复核参数无效",
		"fb_poly_rest_unavailable":        "REST 复核接口或下单标的不可用",
		"fb_poly_rest_quote_failed":       "FB 或 Poly REST 行情查询失败或超时",
		"fb_poly_rest_invalid_quote":      "REST 行情或原下单参数无效",
		"fb_poly_rest_stale_book":         "Poly REST 盘口过期",
		"fb_poly_rest_fb_odds_changed":    "FB 实时赔率低于允许下单赔率",
		"fb_poly_rest_fb_stake_limit":     "FB 实时本金限额不足或不满足最小本金",
		"fb_poly_rest_poly_tick_changed":  "Poly 实时价格精度不符合限价",
		"fb_poly_rest_poly_min_order":     "Poly 不满足最小金额或份额",
		"fb_poly_rest_poly_price_invalid": "Poly 含滑点及签名取整后的限价无效",
		"fb_poly_rest_poly_depth":         "Poly 当前限价范围内盘口深度不足",
		"fb_poly_rest_amount_limit":       "重新计算后的订单金额超过上限",
		"fb_poly_rest_qty_limit":          "计划下单份额超过当前上限",
		"fb_poly_rest_invalid_fee":        "复核手续费参数或预期兑付无效",
		"fb_poly_rest_cost_limit":         "按实时盘口及最差可接受赔率重算后成本超限",
	}
	if label, ok := labels[reason]; ok {
		return label
	}
	return reason
}
