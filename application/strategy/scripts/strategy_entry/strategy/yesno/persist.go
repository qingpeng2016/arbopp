package yesno

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
)

const (
	thresholdKeyMaxCost = "binary_yes_no_max_cost"
	strategyTypeYesNo   = "BINARY_YES_NO"
	emptyLegJSON        = "{}\n"
)

// PersistGrab 抢单落库依赖。
type PersistGrab struct {
	ScopeForOutcomeIDs func(yesMoID, noMoID uint) watchgroup.FixtureScope
	OppRepo            persistentrepo.ArbBinaryOpportunityRepo
	OrderRepo          persistentrepo.ArbBinaryOrderRepo
	MonitorOrderRepo   persistentrepo.MonitorOrderRepo
	YesLegInfo         func(outcomeIndex int, buyYes bool) string
	NoLegInfo          func(outcomeIndex int, buyYes bool) string
	LegOrderBooks      func(outcomeIndex int, buyYes bool) string
	// OnOrdersWritten 实盘写 orders 成功后回调（刷新内存未终态集合）。
	OnOrdersWritten func(mapKey string)
	// SimOrders 写入 monitor_order，不进入实盘订单表。
	SimOrders              bool
	SkipUnsentOrders       bool // serial FB-first failure only persists legs that were actually attempted
	ResolveFireOpportunity watchgroup.FireOpportunityResolver

	BacktestTaskID    uint
	BacktestOppRepo   persistentrepo.BacktestArbBinaryOpportunityRepo
	BacktestOrderRepo persistentrepo.BacktestOrderRepo
	SnapshotAt        func() time.Time
	SnapshotAtMs      func() int64
}

func NotifyGrab(ctx context.Context, mapKey string, hit GrabHit) {
	a, b := hit.Pick.Yes, hit.Pick.No
	errA, errB := "", ""
	if hit.YesErr != nil {
		errA = hit.YesErr.Error()
	}
	check := decodeSizeCheckFields(hit.ExtData)
	if hit.NoErr != nil {
		errB = hit.NoErr.Error()
	}
	title := "strategy_entry 跨所下单"
	mode := "live"
	urgent := false
	if check["execution_mode"] == "sim" {
		mode = "sim"
	} else if hit.Pick.mockOnly() {
		title = "strategy_entry FB 模拟成交"
		mode = "fb_mock"
	} else if hit.YesSend.Pending || hit.NoSend.Pending {
		title = "strategy_entry 订单待确认：本场暂停开仓"
		urgent = (hit.YesFill > 0) != (hit.NoFill > 0)
	} else if !hit.YesSend.RoutedPeer && !hit.NoSend.RoutedPeer && (hit.YesFill > 0) != (hit.NoFill > 0) {
		title = "strategy_entry 单边成交：本场暂停开仓，请核对持仓"
		urgent = true
	}
	fields := []notification.FieldPair{
		{Key: "arb_opp_no", Value: hit.ArbOppNo},
		{Key: "order_a", Value: hit.YesSend.PlatformOrderID},
		{Key: "order_b", Value: hit.NoSend.PlatformOrderID},
		{Key: "mode", Value: mode},
		{Key: "map_key", Value: mapKey},
		{Key: "side_a", Value: sideLabel(a.Platform, hit.Pick.YesBuyYes)},
		{Key: "side_b", Value: sideLabel(b.Platform, hit.Pick.NoBuyYes)},
		{Key: "qty", Value: strconv.FormatFloat(hit.Pick.Qty, 'f', -1, 64)},
		{Key: "match", Value: firstNonEmpty(a.MatchName, b.MatchName)},
		{Key: "board_a", Value: a.Board},
		{Key: "board_b", Value: b.Board},
		{Key: "per_share", Value: strconv.FormatFloat(hit.Pick.Per, 'f', -1, 64)},
		{Key: "fill_a", Value: strconv.FormatFloat(hit.YesFill, 'f', -1, 64)},
		{Key: "fill_b", Value: strconv.FormatFloat(hit.NoFill, 'f', -1, 64)},
		{Key: "err_a", Value: errA},
		{Key: "err_b", Value: errB},
	}
	if hit.SkipOrderReason == "fb_order_failed_poly_not_sent" || hit.SkipOrderReason == "fb_poly_serial_price_limit" {
		fields = appendOrderBlockFields(fields, check, hit.SkipOrderReason)
		alert := "strategy_entry 串行下单未完成 POLY：本场已拦截"
		if serial, ok := check["serial_execution"].(map[string]any); ok && serial["match_released_after_fb_rejection"] == true {
			alert = "strategy_entry FB 已拒单，未发 POLY，本次开仓占位已释放"
		}
		if check["skip_order_detail"] == "fb_market_closed_quote_invalidated" {
			alert = "strategy_entry FB 盘口已关闭，等待新可售报价"
		}
		_ = notification.GetGlobalNotificationManager().SendErrorAlertWithOrder(ctx, alert, fields)
		return
	}
	if ShouldAlertBlockedReason(hit.SkipOrderReason) {
		SendBlockedOpportunityAlert(ctx, appendOrderBlockFields(fields, check, hit.SkipOrderReason))
		return
	}
	if urgent {
		_ = notification.GetGlobalNotificationManager().SendErrorAlertWithOrder(ctx, title, fields)
	}
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, title, fields)
}

// decodeSizeCheckFields extracts the compact diagnostics that are useful in an
// alert. The full snapshot remains in arb_binary_opportunity.ext_data.
func decodeSizeCheckFields(extData string) map[string]any {
	var data map[string]any
	if strings.TrimSpace(extData) == "" || json.Unmarshal([]byte(extData), &data) != nil {
		return nil
	}
	return data
}

func appendSizeCheckFields(fields []notification.FieldPair, data map[string]any) []notification.FieldPair {
	if len(data) == 0 {
		return fields
	}
	for _, key := range []string{"fail_reason", "qty_low", "qty_high", "poly_full_slip_max_qty", "platform_min_qty", "qty_rule", "depth_shortfall_qty", "depth_shortfall_pct", "max_share_mismatch_pct"} {
		if value, ok := data[key]; ok {
			fields = append(fields, notification.FieldPair{Key: "size_" + key, Value: formatAlertValue(value)})
		}
	}
	if data["fail_reason"] == "no_qty_satisfies_share_and_amount_limits" {
		limits, _ := data["amount_limits"].(map[string]any)
		if minStake, _ := limits["FBMinStake"].(float64); minStake > 0 {
			fields = append(fields, notification.FieldPair{Key: "size_fb_min_stake_usd", Value: formatAlertValue(minStake)})
		}
		if capUSD, _ := limits["MaxOrderAmount"].(float64); capUSD > 0 {
			fields = append(fields, notification.FieldPair{Key: "size_max_order_amount_usd", Value: formatAlertValue(capUSD)})
		}
		if capQty, _ := data["max_order_qty"].(float64); capQty > 0 {
			fields = append(fields, notification.FieldPair{Key: "size_max_order_qty", Value: formatAlertValue(capQty)})
		}
	}
	if legs, ok := data["legs"].([]any); ok {
		parts := make([]string, 0, len(legs))
		for _, raw := range legs {
			leg, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			platform := formatAlertValue(leg["platform"])
			ask := formatAlertValue(leg["best_ask"])
			if priceOnly, ok := leg["price_only"].(bool); ok && priceOnly {
				parts = append(parts, platform+" ask="+ask+" price_only=true")
				continue
			}
			parts = append(parts, platform+" ask="+ask+" size="+formatAlertValue(leg["ask_size"]))
		}
		if len(parts) > 0 {
			fields = append(fields, notification.FieldPair{Key: "size_legs", Value: strings.Join(parts, "; ")})
		}
	}
	return fields
}

func formatAlertValue(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return strings.TrimSpace(string(mustJSON(v)))
	}
}

func mustJSON(value any) []byte {
	b, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return b
}

// ShouldAlertBlockedReason 判断是否属于实际下单前拦截。候选未被选中不属于异常。
func ShouldAlertBlockedReason(reason string) bool {
	reason = strings.TrimSpace(reason)
	switch reason {
	case "", "not_selected_for_order", "strategy_sim_disabled", "mock_execution_unavailable", "mock_repeat":
		return false
	default:
		return true
	}
}

// OrderBlockDetail identifies the specific check behind a top-level reporting category.
func OrderBlockDetail(reason, sizeFailure, orderSource string) string {
	switch reason {
	case "size_check_failed":
		return sizeFailure
	case "non_terminal_orders":
		return orderSource
	default:
		return ""
	}
}

// SetOrderBlockAudit writes the codes and the explanation reused in alerts.
func SetOrderBlockAudit(audit map[string]any, reason, detail string) {
	audit["skip_order_reason"] = reason
	if !ShouldAlertBlockedReason(reason) {
		return
	}
	audit["skip_order_reason_desc"] = blockedReasonDescription(reason, detail)
	if detail != "" {
		audit["skip_order_detail"] = detail
	}
}

func blockedReasonDescription(reason, detail string) string {
	if desc := blockDetailDescriptions[detail]; desc != "" {
		return desc
	}
	switch strings.TrimSpace(reason) {
	case "fb_sale_check_failed":
		return "FB 开盘状态检查失败"
	case "fb_sale_closed":
		return "FB 已封盘"
	case fbMarketClosedWaitingQuote:
		return "FB 下单返回盘口关闭，等待该盘口的新可售报价"
	case "fb_order_failed_poly_not_sent":
		return "FB 下单失败，未继续下 POLY"
	case "fb_poly_serial_price_limit":
		return "FB 成交价与 POLY 最新卖一相加达到串行阈值"
	case "poly_market_unavailable":
		return "POLY 市场订单簿不可用，未发送 FB，避免形成单腿暴露"
	case "size_check_failed":
		return "下单份额、金额或盘口深度检查失败"
	case "predict_fee_shares_gt_book":
		return "手续费后所需份额超过当前盘口深度"
	case "non_terminal_orders":
		return "本场订单保护生效，暂停继续开仓"
	case "map_key_lock_unavailable":
		return "本场 map_key 下单锁被占用"
	case "max_order_count_reached":
		return "达到进程下单数量上限"
	default:
		return "下单前拦截：" + strings.TrimSpace(reason)
	}
}

var blockDetailDescriptions = map[string]string{
	"database_order_protection":                "本场有数据库订单保护，存在待确认订单、未补齐单腿或尚未终态的补腿单",
	"in_flight_order":                          "同一比赛的同一策略已有订单在途，避免重复下单",
	"fire_cooldown":                            "本场处于下单后的短冷却",
	"awaiting_order_sync":                      "本场订单正在落库或等待终态同步",
	"fb_rejected_zero_fill_released":           "FB 明确拒单且零成交，未下 POLY，本次同场下单占位已释放",
	"fb_order_too_frequent_cooldown":           "FB 返回投注过于频繁，本场进入短冷却，避免重复请求",
	"fb_market_closed_quote_invalidated":       "FB 拒单确认盘口已关闭，本次未下 POLY，等待该盘口的新可售报价",
	"fb_quote_not_newer_than_closed_rejection": "FB 报价早于或等于封盘回执时间，本次未发送订单",
	"fb_order_rejected_zero_fill":              "FB 明确拒单且零成交，未下 POLY",
	"fb_order_pending_confirmation":            "FB 订单结果待确认，未下 POLY",
	"fb_order_filled_below_target":             "FB 已有成交但订单未确认足额完成，未下 POLY",
	"fb_order_error":                           "FB 下单返回错误，未下 POLY",
	"fb_order_zero_fill":                       "FB 零成交，未下 POLY",
	"poly_latest_ask_unavailable":              "FB 已成交，POLY 最新卖一不可用，未下 POLY",
	"poly_combined_cost_at_or_above_limit":     "FB 成交价加 POLY 最新卖一达到或超过串行成本阈值，未下 POLY",
	"invalid_legs":                             "下单腿数量与盘口数据不一致",
	"best_ask_invalid":                         "下单腿卖一价格无效",
	"ask_size_invalid":                         "下单腿卖一深度无效",
	"missing_counterparty_depth":               "缺少可用于计算下单量的对手盘深度",
	"no_qty_satisfies_share_and_amount_limits": "各腿无法按同一份额下单，最低所需份额超过金额或份额上限",
	"platform_depth_below_min_qty":             "盘口深度低于最低可下单量，未通过份额差异检查",
	"net_qty_invalid":                          "计划下单份额无效",
	"limit_px_invalid":                         "下单限价无效",
	"fb_buy_no_unsupported":                    "FB 不支持下 NO 方向",
	"fb_odds_invalid":                          "FB 赔率无效",
	"below_platform_min_payout_qty":            "计划兑付份额低于平台下限",
	"fb_stake_zero":                            "FB 本金取整后为零",
	"fb_stake_below_min":                       "FB 计划本金低于配置下限",
	"fb_stake_above_max":                       "FB 计划本金超过配置上限",
	"fb_net_qty_below_min_stake":               "FB 计划份额不足以满足最低本金",
	"poly_notional_above_max":                  "POLY 计划金额超过配置上限",
	"poly_notional_below_min":                  "POLY 计划金额低于最低下单金额",
	"sx_stake_zero":                            "SX Bet 计划投注金额无效",
	"below_platform_min_order_size":            "计划下单份额低于平台最小订单量",
}

// AppendOrderBlockAlert preserves the persisted description and evidence in the Lark alert.
func AppendOrderBlockAlert(fields []notification.FieldPair, extData, reason string) []notification.FieldPair {
	return appendOrderBlockFields(fields, decodeSizeCheckFields(extData), reason)
}

func appendOrderBlockFields(fields []notification.FieldPair, data map[string]any, reason string) []notification.FieldPair {
	fields = appendSizeCheckFields(fields, data)
	desc, _ := data["skip_order_reason_desc"].(string)
	if desc == "" {
		desc = blockedReasonDescription(reason, "")
	}
	fields = append(fields, notification.FieldPair{Key: "skip_order_reason", Value: reason},
		notification.FieldPair{Key: "skip_order_reason_desc", Value: desc})
	for _, key := range []string{"skip_order_detail", "order_block_source"} {
		if value, ok := data[key].(string); ok && value != "" {
			fields = append(fields, notification.FieldPair{Key: key, Value: value})
		}
	}
	if serial, ok := data["serial_execution"].(map[string]any); ok {
		for _, key := range []string{"fb_price", "poly_best_ask", "combined_cost", "max_combined_cost", "fb_market_id", "fb_quote_at_ms", "fb_closed_at_ms"} {
			if value, ok := serial[key]; ok {
				fields = append(fields, notification.FieldPair{Key: key, Value: formatAlertValue(value)})
			}
		}
	}
	return fields
}

// SendBlockedOpportunityAlert 将真实下单前拦截发送到异常报警机器人。
func SendBlockedOpportunityAlert(ctx context.Context, fields []notification.FieldPair) {
	nm := notification.GetGlobalNotificationManager()
	if nm == nil || !nm.IsAlertEnabled() {
		return
	}
	_ = nm.SendErrorAlertWithOrder(ctx, "strategy_entry 机会被拦截", fields)
}

// EstProfitMaxQtyMinusCost 预计利润 = max(trade_qty) - Σtrade_amount - Σfee。
func EstProfitMaxQtyMinusCost(tradeQtys, tradeAmounts, fees []float64) float64 {
	var maxQ, sumAmt, sumFee float64
	for i, q := range tradeQtys {
		if q < 0 {
			q = 0
		}
		if q > maxQ {
			maxQ = q
		}
		a := 0.0
		if i < len(tradeAmounts) {
			a = tradeAmounts[i]
		}
		if a < 0 {
			a = 0
		}
		sumAmt += a
		f := 0.0
		if i < len(fees) {
			f = fees[i]
		}
		if f < 0 {
			f = 0
		}
		sumFee += f
	}
	return maxQ - sumAmt - sumFee
}

// FillsAligned 各腿成交份额是否对齐：均 >0 且 (max-min)/max ≤ mismatchPct。
// mismatchPct≤0 时要求严格相等（eps）。返回匹配份额 = min(fills)。
func FillsAligned(fills []float64, mismatchPct float64) (matched float64, ok bool) {
	const eps = 1e-6
	if len(fills) == 0 {
		return 0, false
	}
	minF, maxF := fills[0], fills[0]
	for _, f := range fills {
		if f <= eps {
			return 0, false
		}
		if f < minF {
			minF = f
		}
		if f > maxF {
			maxF = f
		}
	}
	if mismatchPct <= 0 {
		if maxF-minF > eps {
			return 0, false
		}
		return minF, true
	}
	if (maxF-minF)/maxF > mismatchPct+1e-12 {
		return 0, false
	}
	return minF, true
}

// ArbOppNoFrom 实盘关联键：GrabHit.ArbOppNo 或 ext_data.arb_id（ALL / 双节点通用）。
func ArbOppNoFrom(arbOppNo, extData string) string {
	if no := strings.TrimSpace(arbOppNo); no != "" {
		return no
	}
	return fireArbIDFromExt(extData)
}

func arbOppNoForHit(hit GrabHit) string {
	return ArbOppNoFrom(hit.ArbOppNo, hit.ExtData)
}

func fireArbIDFromExt(ext string) string {
	ext = strings.TrimSpace(ext)
	if ext == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(ext), &m); err != nil {
		return ""
	}
	if s, _ := m["arb_id"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return ""
}

// ResolveFireOppID uses a supplied reservation ID before consulting the runtime's resolver.
func ResolveFireOppID(ctx context.Context, d PersistGrab, mapKey string, reservedOppID uint, arbOppNo, extData string, maxWait time.Duration) uint {
	if reservedOppID == 0 && d.ResolveFireOpportunity != nil {
		return d.ResolveFireOpportunity(ctx, mapKey, arbOppNo, extData, maxWait)
	}
	return reservedOppID
}

// SaveGrabHitAsync 异步保存机会；只有已尝试发单的机会会写 orders。
func SaveGrabHitAsync(d PersistGrab, mapKey string, hit GrabHit) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if !SaveGrabHit(ctx, d, mapKey, hit) {
			notification.SendErrorLog(ctx, "strategy_entry-SaveGrabHitAsyncFailed",
				zap.String("map_key", mapKey),
				zap.Bool("dry_run", hit.DryRun),
				zap.String("skip", hit.SkipOrderReason))
		}
	}()
}

func SaveGrabHit(ctx context.Context, d PersistGrab, mapKey string, hit GrabHit) bool {
	if !hit.Pick.At.IsZero() && (!hit.Leg1.OK || !hit.Leg2.OK) {
		return false
	}
	if d.BacktestTaskID > 0 && d.BacktestOppRepo != nil {
		return saveBacktestGrabHit(ctx, d, mapKey, hit)
	}
	if d.OppRepo == nil {
		return false
	}
	a, b := hit.Pick.Yes, hit.Pick.No
	aYes, bYes := hit.Pick.YesBuyYes, hit.Pick.NoBuyYes
	qty, maxCost := hit.Pick.Qty, hit.MaxCost
	aPx, bPx := SidePx(a.Side, aYes), SidePx(b.Side, bYes)
	yesPx, noPx := legAskPrices(hit, a, b, aYes, bYes, aPx, bPx)
	now := hit.Pick.At
	if now.IsZero() {
		now, _ = snapshotTimes(d)
	}
	now = now.UTC()
	snapMs := now.UnixMilli()
	yesMoID, noMoID := comboLegMarketOutcomeIDs(a, b, aYes)
	scope := fixtureScopeForGrab(d, yesMoID, noMoID)
	yesInfo, noInfo, yesBooks, noBooks := legPersistFields(d, a, b, aYes, bYes, hit.Leg1, hit.Leg2)
	perShare := hit.Pick.Per
	if !persistableBinarySnap(perShare, maxCost) {
		return false
	}
	profitSpace := 1 - perShare
	yesLeg, noLeg, yesBuy, noBuy := comboLegSides(a, b, aYes, bYes)
	arbQty, arbProfit := binaryPickProfit(hit.Pick, profitSpace, yesLeg.Side, noLeg.Side, yesBuy, noBuy)
	yes := decimal.NewFromFloat(yesPx).Round(8)
	no := decimal.NewFromFloat(noPx).Round(8)
	row := &persistententity.ArbBinaryOpportunity{
		ArbOppNo: arbOppNoForHit(hit), OppKind: "BINARY_YES_NO", MapKey: strPtr(mapKey),
		Category: scope.Category, SubCategory: scope.SubCategory,
		Competition: scope.Competition, CompetitionEn: scope.CompetitionEn,
		Leg1Platform: watchgroup.LegPlatform(yesLeg.Platform),
		Leg1Info:     yesInfo, Leg1OrderBooks: yesBooks, Leg1BestAsk: &yes,
		Leg2Platform: watchgroup.LegPlatform(noLeg.Platform),
		Leg2Info:     noInfo, Leg2OrderBooks: noBooks, Leg2BestAsk: &no,
		Leg3Info: emptyLegJSON, Leg3OrderBooks: emptyLegJSON,
		TotalCost: decimal.NewFromFloat(perShare).Round(8), ProfitSpace: decimal.NewFromFloat(profitSpace).Round(8),
		ArbQty: arbQty, ArbProfit: arbProfit,
		ThresholdKey: thresholdKeyMaxCost, ThresholdValue: decimal.NewFromFloat(maxCost).Round(8),
		BookUpdatedAt: &now, SnapshotAt: now, SnapshotAtMs: snapMs,
		ExtData: extDataPtr(hit.ExtData),
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	oppID := ResolveFireOppID(runCtx, d, mapKey, hit.ReservedOppID, hit.ArbOppNo, hit.ExtData, 2*time.Second)
	if oppID > 0 {
		row.ID = oppID
		if err := d.OppRepo.Save(runCtx, nil, row); err != nil {
			notification.SendErrorLog(runCtx, "strategy_entry-OppSaveFailed", zap.Error(err))
			return false
		}
	} else if err := d.OppRepo.BatchCreate(runCtx, nil, []*persistententity.ArbBinaryOpportunity{row}); err != nil {
		notification.SendErrorLog(runCtx, "strategy_entry-OppCreateFailed", zap.Error(err))
		return false
	} else {
		oppID = row.ID
	}
	arbNo := arbOppNoForHit(hit)
	if !hit.DryRun && d.OrderRepo != nil && arbNo != "" {
		aQty := hit.Pick.SizeCheck.qtyForLeg(0, a.Platform, qty)
		bQty := hit.Pick.SizeCheck.qtyForLeg(1, b.Platform, qty)
		orders := appendLocalGrabOrders(d, strategyTypeYesNo, mapKey, arbNo, hit.TimeListJSON, now,
			a, aYes, aQty, aPx, hit.YesFill, hit.YesErr, hit.YesSend,
			b, bYes, bQty, bPx, hit.NoFill, hit.NoErr, hit.NoSend)
		if len(orders) == 0 {
			// 两腿均 relay：仅对端写 RELAY_IN
		} else if d.SimOrders {
			if d.MonitorOrderRepo == nil {
				notification.SendErrorLog(runCtx, "strategy_entry-MonitorOrderRepoMissing", zap.String("map_key", mapKey))
				return false
			}
			monitorOrders := make([]*persistententity.MonitorOrder, 0, len(orders))
			for _, order := range orders {
				copy := persistententity.MonitorOrder(*order)
				copy.IsSim = 1
				monitorOrders = append(monitorOrders, &copy)
			}
			if err := d.MonitorOrderRepo.BatchCreate(runCtx, nil, monitorOrders); err != nil {
				notification.SendErrorLog(runCtx, "strategy_entry-MonitorOrderCreateFailed", zap.Error(err))
			} else if d.OnOrdersWritten != nil {
				d.OnOrdersWritten(watchgroup.StrategyLockKey(mapKey, strategyTypeYesNo))
			}
		} else if err := d.OrderRepo.BatchCreate(runCtx, nil, orders); err != nil {
			notification.SendErrorLog(runCtx, "strategy_entry-OrderCreateFailed", zap.Error(err))
		} else {
			if d.OnOrdersWritten != nil {
				d.OnOrdersWritten(watchgroup.StrategyLockKey(mapKey, strategyTypeYesNo))
			}
		}
	}
	return true
}

// BacktestOrderForSide 回测组合腿（写 backtest_orders）。
func BacktestOrderForSide(strategyType string, backtestTaskID uint, mapKey string, oppID uint, sentAt time.Time, sideNo uint8, s ExecSide, buyYes bool, qty, px, fill float64, sendErr error) *persistententity.BacktestOrder {
	return backtestOrderForSide(strategyType, backtestTaskID, mapKey, oppID, sentAt, sideNo, s, buyYes, qty, px, fill, sendErr)
}

func backtestOrderForSide(strategyType string, backtestTaskID uint, mapKey string, oppID uint, sentAt time.Time, sideNo uint8, s ExecSide, buyYes bool, qty, px, fill float64, sendErr error) *persistententity.BacktestOrder {
	side := "NO"
	if buyYes {
		side = "YES"
	}
	status, errMsg := orderStatus(fill, qty, sendErr, watchgroup.SendResult{})
	return &persistententity.BacktestOrder{
		BacktestTaskID: backtestTaskID, StrategyType: strategyType,
		ArbOppID: oppID, MapKey: mapKey, SideNo: sideNo,
		Platform: s.Platform, PlatformMarketOutcomeID: s.MarketID,
		TokenID: sideToken(s.Platform, s.YesToken, s.NoToken, buyYes),
		Side:    side, Action: "BUY",
		Price: decimal.NewFromFloat(px).Round(8), Qty: decimal.NewFromFloat(qty).Round(8),
		FillQty: decimal.NewFromFloat(fill).Round(8), Status: status, ErrMsg: errMsg, SentAt: sentAt,
	}
}

// OrderForSide 实盘组合腿（写 orders）。
func OrderForSide(d PersistGrab, strategyType string, backtestTaskID uint, mapKey, arbOppNo, timeListJSON string, sentAt time.Time, sideNo uint8, s ExecSide, buyYes bool, qty, px, fill float64, sendErr error, send watchgroup.SendResult) *persistententity.ArbBinaryOrder {
	return orderForSide(d, strategyType, backtestTaskID, mapKey, arbOppNo, timeListJSON, sentAt, sideNo, s, buyYes, qty, px, fill, sendErr, send)
}

func appendLocalGrabOrders(d PersistGrab, strategyType, mapKey, arbOppNo, timeListJSON string, sentAt time.Time,
	a ExecSide, aYes bool, qty, aPx, aFill float64, aErr error, aSend watchgroup.SendResult,
	b ExecSide, bYes bool, bQty, bPx, bFill float64, bErr error, bSend watchgroup.SendResult) []*persistententity.ArbBinaryOrder {
	var out []*persistententity.ArbBinaryOrder
	if !d.SkipUnsentOrders || orderAttempted(aFill, aErr, aSend) {
		if o := orderForSide(d, strategyType, 0, mapKey, arbOppNo, timeListJSON, sentAt, 1, a, aYes, qty, aPx, aFill, aErr, aSend); o != nil {
			out = append(out, o)
		}
	}
	if !d.SkipUnsentOrders || orderAttempted(bFill, bErr, bSend) {
		if o := orderForSide(d, strategyType, 0, mapKey, arbOppNo, timeListJSON, sentAt, 2, b, bYes, bQty, bPx, bFill, bErr, bSend); o != nil {
			out = append(out, o)
		}
	}
	return out
}

func orderAttempted(fill float64, sendErr error, send watchgroup.SendResult) bool {
	return fill > 0 || sendErr != nil || send.Pending || send.RoutedPeer || send.PlatformOrderID != "" || send.ClientOrderID != ""
}

func orderForSide(d PersistGrab, strategyType string, backtestTaskID uint, mapKey, arbOppNo, timeListJSON string, sentAt time.Time, sideNo uint8, s ExecSide, buyYes bool, qty, px, fill float64, sendErr error, send watchgroup.SendResult) *persistententity.ArbBinaryOrder {
	if send.RoutedPeer {
		return nil
	}
	side := "NO"
	if buyYes {
		side = "YES"
	}
	if send.OrderedQty > 0 {
		qty = send.OrderedQty
	}
	status, errMsg := orderStatus(fill, qty, sendErr, send)
	executionPrice := px
	if send.TradePrice > 0 {
		executionPrice = send.TradePrice
	} else if send.PolyBuy != nil {
		// Before trade sync, reserve the actual FAK ceiling, not a stale ask.
		executionPrice = send.PolyBuy.Limit
	}
	tp, ta, tq := OrderTradeFill(executionPrice, fill)
	isSim := OrderSimFlag(d.SimOrders, send)
	if isSim == 0 && backtestTaskID == 0 {
		timeListJSON = persistententity.WithRepairVersion(timeListJSON)
		// SX IOC acknowledges stake. The fill worker reconciles net shares and
		// terminal order state before a partial can trigger a second order.
		if s.Platform == appcommon.PlatformSxbet && send.PlatformOrderID != "" {
			status = "PENDING"
		}
	}
	return &persistententity.ArbBinaryOrder{
		BacktestTaskID: backtestTaskID, StrategyType: strategyType, StrategyMode: persistententity.StrategyModeWSTaker,
		ArbOppNo: strings.TrimSpace(arbOppNo), TimeList: strings.TrimSpace(timeListJSON), MapKey: mapKey, SideNo: sideNo,
		Platform: s.Platform, PlatformMarketOutcomeID: s.MarketID,
		TokenID:       sideToken(s.Platform, s.YesToken, s.NoToken, buyYes),
		ClientOrderID: send.ClientOrderID, PlatformOrderID: send.PlatformOrderID,
		Side: side, Action: "BUY",
		Price: decimal.NewFromFloat(px).Round(8), Qty: decimal.NewFromFloat(qty).Round(8),
		TradePrice: tp, TradeQty: tq, TradeAmount: ta,
		Fee:          decimal.NewFromFloat(send.Fee).Round(8),
		Status:       status,
		OrderTrigger: persistententity.OrderTriggerLocal,
		IsSim:        isSim,
		Node:         strings.ToUpper(strings.TrimSpace(conf.GetRunNode())),
		ErrMsg:       errMsg,
		SentAt:       sentAt,
	}
}

// OrderSimFlag is shared by local and relayed order rows.
func OrderSimFlag(sim bool, send watchgroup.SendResult) int {
	if sim {
		return 1
	}
	oid := strings.TrimSpace(send.PlatformOrderID)
	cid := strings.TrimSpace(send.ClientOrderID)
	if strings.HasPrefix(oid, "sim-") || strings.HasPrefix(cid, "sim-") {
		return 1
	}
	return 0
}

func sideLabel(platform string, buyYes bool) string {
	s := "NO"
	if buyYes {
		s = "YES"
	}
	return strings.ToUpper(strings.TrimSpace(platform)) + " " + s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func sideToken(platform, yesToken, noToken string, buyYes bool) string {
	if !strings.EqualFold(platform, appcommon.PlatformPolymarket) {
		return ""
	}
	if buyYes {
		return strings.TrimSpace(yesToken)
	}
	return strings.TrimSpace(noToken)
}

// OrderTradeFill 落库成交快照：无平台回补时（尤其 is_sim=1）用限价 px 作成交均价。
func OrderTradeFill(px, fill float64) (tradePrice, tradeAmount, tradeQty decimal.Decimal) {
	tradeQty = decimal.NewFromFloat(fill).Round(8)
	if fill <= 0 {
		return decimal.Zero, decimal.Zero, tradeQty
	}
	tradePrice = decimal.NewFromFloat(px).Round(8)
	tradeAmount = tradePrice.Mul(tradeQty).Round(8)
	return tradePrice, tradeAmount, tradeQty
}

// OrderStatusFromSend 落库与 relay 日志共用口径。
func OrderStatusFromSend(fill, qty float64, sendErr error, send watchgroup.SendResult) (status, errMsg string) {
	return orderStatus(fill, qty, sendErr, send)
}

func orderStatus(fill, qty float64, sendErr error, send watchgroup.SendResult) (status, errMsg string) {
	if send.Pending {
		if sendErr != nil {
			errMsg = sendErr.Error()
		}
		return "PENDING", errMsg[:min(len(errMsg), 1000)]
	}
	if sendErr != nil {
		msg := sendErr.Error()
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
		return "ERROR", msg
	}
	if send.RoutedPeer {
		if send.Fill > 0 {
			return "FILLED", ""
		}
		return "ROUTED_PEER", ""
	}
	if fill <= 0 {
		return "NO_FILL", ""
	}
	if qty > 0 && fill+1e-8 < qty {
		return "PARTIAL", ""
	}
	return "FILLED", ""
}

func strPtr(s string) *string { return &s }

func extDataPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func fixtureScopeForGrab(d PersistGrab, yesMoID, noMoID uint) watchgroup.FixtureScope {
	if d.ScopeForOutcomeIDs == nil {
		return watchgroup.FixtureScope{}
	}
	return d.ScopeForOutcomeIDs(yesMoID, noMoID)
}

// comboLegMarketOutcomeIDs 组合语义：YES 价腿 / NO 价腿对应的 market_outcome.id。
func comboLegMarketOutcomeIDs(a, b ExecSide, aBuysYes bool) (yesLegID, noLegID uint) {
	if aBuysYes {
		return a.OutcomeID, b.OutcomeID
	}
	return b.OutcomeID, a.OutcomeID
}

func snapshotTimes(d PersistGrab) (time.Time, int64) {
	if d.SnapshotAtMs != nil {
		if ms := d.SnapshotAtMs(); ms > 0 {
			t := time.UnixMilli(ms).UTC()
			return t, ms
		}
	}
	now := time.Now()
	if d.SnapshotAt != nil {
		now = d.SnapshotAt()
	}
	return now, now.UnixMilli()
}

func comboLegSides(a, b ExecSide, aBuysYes, bBuysYes bool) (yesLeg, noLeg ExecSide, yesBuy, noBuy bool) {
	if aBuysYes {
		return a, b, true, bBuysYes
	}
	return b, a, true, aBuysYes
}

func legAskPrices(_ GrabHit, a, b ExecSide, aYes, bYes bool, aPx, bPx float64) (yesPx, noPx float64) {
	if aYes {
		return aPx, bPx
	}
	return bPx, aPx
}

func binaryPickProfit(pick FilledPick, profitSpace float64, _ Side, _ Side, _, _ bool) (decimal.Decimal, decimal.Decimal) {
	// Qty is the quantity selected by the same amount/depth checks used by the
	// order path. FB quotes are price-only, so their raw top size can be zero
	// even when the calculated order quantity is valid.
	q := pick.Qty
	if q <= 0 {
		q = arbQtyFromPick(pick)
	}
	if q <= 0 {
		return decimal.Zero, decimal.Zero
	}
	return decimal.NewFromFloat(q).Round(8), decimal.NewFromFloat(q * profitSpace).Round(8)
}

// arbQtyFromPick 各腿卖一原始挂单量的最小值（多腿对齐可下单上限）。
func arbQtyFromPick(pick FilledPick) float64 {
	if pick.TopSizes[0] > 0 && pick.TopSizes[1] > 0 {
		return math.Min(pick.TopSizes[0], pick.TopSizes[1])
	}
	_, yesSz := SideTopAskSz(pick.Yes.Side, pick.YesBuyYes)
	_, noSz := SideTopAskSz(pick.No.Side, pick.NoBuyYes)
	if yesSz <= 0 || noSz <= 0 {
		return 0
	}
	return math.Min(yesSz, noSz)
}

func legPersistFields(d PersistGrab, a, b ExecSide, aBuysYes, bBuysYes bool, snap1, snap2 watchgroup.LegPersistSnap) (yesInfo, noInfo, yesBooks, noBooks string) {
	yesLeg, noLeg, yesBuy, noBuy := comboLegSides(a, b, aBuysYes, bBuysYes)
	if !aBuysYes {
		snap1, snap2 = snap2, snap1
	}
	yesInfo, noInfo, yesBooks, noBooks = emptyLegJSON, emptyLegJSON, emptyLegJSON, emptyLegJSON
	if d.YesLegInfo != nil {
		yesInfo = d.YesLegInfo(yesLeg.Index, yesBuy)
	}
	if d.NoLegInfo != nil {
		noInfo = d.NoLegInfo(noLeg.Index, noBuy)
	}
	if strings.TrimSpace(snap1.OrderBooks) != "" {
		yesBooks = snap1.OrderBooks
	} else if d.LegOrderBooks != nil {
		yesBooks = d.LegOrderBooks(yesLeg.Index, yesBuy)
	}
	if strings.TrimSpace(snap2.OrderBooks) != "" {
		noBooks = snap2.OrderBooks
	} else if d.LegOrderBooks != nil {
		noBooks = d.LegOrderBooks(noLeg.Index, noBuy)
	}
	if strings.TrimSpace(yesInfo) == "" {
		yesInfo = emptyLegJSON
	}
	if strings.TrimSpace(noInfo) == "" {
		noInfo = emptyLegJSON
	}
	if strings.TrimSpace(yesBooks) == "" {
		yesBooks = emptyLegJSON
	}
	if strings.TrimSpace(noBooks) == "" {
		noBooks = emptyLegJSON
	}
	return yesInfo, noInfo, yesBooks, noBooks
}

func saveBacktestGrabHit(ctx context.Context, d PersistGrab, mapKey string, hit GrabHit) bool {
	a, b := hit.Pick.Yes, hit.Pick.No
	aYes, bYes := hit.Pick.YesBuyYes, hit.Pick.NoBuyYes
	qty, maxCost := hit.Pick.Qty, hit.MaxCost
	aPx, bPx := SidePx(a.Side, aYes), SidePx(b.Side, bYes)
	yesPx, noPx := legAskPrices(hit, a, b, aYes, bYes, aPx, bPx)
	now := hit.Pick.At
	if now.IsZero() {
		now, _ = snapshotTimes(d)
	}
	now = now.UTC()
	snapMs := now.UnixMilli()
	yesMoID, noMoID := comboLegMarketOutcomeIDs(a, b, aYes)
	scope := fixtureScopeForGrab(d, yesMoID, noMoID)
	yesInfo, noInfo, yesBooks, noBooks := legPersistFields(d, a, b, aYes, bYes, hit.Leg1, hit.Leg2)
	perShare := hit.Pick.Per
	if !persistableBinarySnap(perShare, maxCost) {
		return false
	}
	profitSpace := 1 - perShare
	yesLeg, noLeg, yesBuy, noBuy := comboLegSides(a, b, aYes, bYes)
	arbQty, arbProfit := binaryPickProfit(hit.Pick, profitSpace, yesLeg.Side, noLeg.Side, yesBuy, noBuy)
	yes := decimal.NewFromFloat(yesPx).Round(8)
	no := decimal.NewFromFloat(noPx).Round(8)
	row := &persistententity.BacktestArbBinaryOpportunity{
		BacktestTaskID: d.BacktestTaskID,
		OppKind:        "BINARY_YES_NO", MapKey: strPtr(mapKey),
		Category: scope.Category, SubCategory: scope.SubCategory,
		Competition: scope.Competition, CompetitionEn: scope.CompetitionEn,
		Leg1Platform: watchgroup.LegPlatform(yesLeg.Platform),
		Leg1Info:     yesInfo, Leg1OrderBooks: yesBooks, Leg1BestAsk: &yes,
		Leg2Platform: watchgroup.LegPlatform(noLeg.Platform),
		Leg2Info:     noInfo, Leg2OrderBooks: noBooks, Leg2BestAsk: &no,
		Leg3Info: emptyLegJSON, Leg3OrderBooks: emptyLegJSON,
		TotalCost: decimal.NewFromFloat(perShare).Round(8), ProfitSpace: decimal.NewFromFloat(profitSpace).Round(8),
		ArbQty: arbQty, ArbProfit: arbProfit,
		ThresholdKey: thresholdKeyMaxCost, ThresholdValue: decimal.NewFromFloat(maxCost).Round(8),
		BookUpdatedAt: &now, SnapshotAt: now, SnapshotAtMs: snapMs,
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := d.BacktestOppRepo.BatchCreate(runCtx, nil, []*persistententity.BacktestArbBinaryOpportunity{row}); err != nil {
		notification.SendErrorLog(runCtx, "backtest-OppCreateFailed", zap.Error(err))
		return false
	}
	if d.BacktestOrderRepo != nil && row.ID > 0 {
		yesQty := hit.Pick.SizeCheck.qtyForLeg(0, a.Platform, qty)
		noQty := hit.Pick.SizeCheck.qtyForLeg(1, b.Platform, qty)
		yesFill, noFill := hit.YesFill, hit.NoFill
		if yesFill <= 0 {
			yesFill = yesQty
		}
		if noFill <= 0 {
			noFill = noQty
		}
		orders := []*persistententity.BacktestOrder{
			backtestOrderForSide(strategyTypeYesNo, d.BacktestTaskID, mapKey, row.ID, now, 1, a, aYes, yesQty, aPx, yesFill, nil),
			backtestOrderForSide(strategyTypeYesNo, d.BacktestTaskID, mapKey, row.ID, now, 2, b, bYes, noQty, bPx, noFill, nil),
		}
		if err := d.BacktestOrderRepo.BatchCreate(runCtx, nil, orders); err != nil {
			notification.SendErrorLog(runCtx, "backtest-OrderCreateFailed", zap.Error(err))
		}
	}
	return true
}

// persistableBinarySnap TopHit 的 pick.Per 仍满足阈值（与落库 total_cost 同源）。
func persistableBinarySnap(perShare, maxCost float64) bool {
	// TEST: 不强制 profit_space>0（原 1-perShare<=0 为兑付硬顶）
	if maxCost > 0 && perShare >= maxCost {
		return false
	}
	return true
}

// ArbQtyProfitFromSnaps 回填脚本：各腿快照 TopSz 最小值（与落库 arb_qty 口径一致）。
func ArbQtyProfitFromSnaps(profitSpace float64, legs ...watchgroup.LegPersistSnap) (decimal.Decimal, decimal.Decimal) {
	qty := watchgroup.MinLegTopAskQty(legs...)
	return decimal.NewFromFloat(qty).Round(8), decimal.NewFromFloat(qty * profitSpace).Round(8)
}
