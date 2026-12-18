package orderfillsync

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	makerarb "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

const strategyTypeBinary = "BINARY_YES_NO"
const strategyTypeYesTriple = "ONE_X2_YES_TRIPLE"
const strategyTypeNoTriple = "ONE_X2_NO_TRIPLE"

// SendArbOppOrderResultAlert 同一 arb_opp 下 orders 均已终态：按 trade_qty 对齐判定并发 Lark（含模拟盘）。
func SendArbOppOrderResultAlert(ctx context.Context, orders []*persistententity.ArbBinaryOrder, mismatchPct float64, settle time.Time) error {
	if len(orders) == 0 {
		return nil
	}
	sort.Slice(orders, func(i, j int) bool { return orders[i].SideNo < orders[j].SideNo })
	if !allOrdersTerminal(orders) {
		return nil
	}
	strat := strings.TrimSpace(orders[0].StrategyType)
	if persistententity.IsMakerArbMode(orders[0].StrategyMode, strat) {
		title, fields := makerArbAlertFields(orders, settle)
		if err := notification.GetGlobalNotificationManager().SendOrderAlert(ctx, title, fields); err != nil {
			return err
		}
		logger.GetLogger().Info("order_fill_sync-order-notify",
			zap.String("arb_opp_no", strings.TrimSpace(orders[0].ArbOppNo)),
			zap.String("map_key", strings.TrimSpace(orders[0].MapKey)),
			zap.String("strategy_mode", persistententity.StrategyModeMakerArb),
			zap.String("strategy", persistententity.NormalizeMakerArbStrategyType(strat)),
			zap.Bool("sim", orders[0].IsSim != 0))
		return nil
	}
	mapKey := strings.TrimSpace(orders[0].MapKey)
	fills := make([]float64, len(orders))
	limits := make([]float64, len(orders))
	fees := make([]float64, len(orders))
	oppKey := strings.TrimSpace(orders[0].ArbOppNo)
	fields := []notification.FieldPair{
		{Key: "map_key", Value: mapKey},
		{Key: "arb_opp_no", Value: oppKey},
		{Key: "strategy", Value: strat},
	}
	sim := false
	for i, o := range orders {
		fills[i] = o.TradeQty.InexactFloat64()
		if fills[i] < 0 {
			fills[i] = 0
		}
		limits[i] = o.Price.InexactFloat64()
		fees[i] = o.Fee.InexactFloat64()
		if o.IsSim != 0 {
			sim = true
		}
		label := legLabel(o)
		fields = append(fields,
			notification.FieldPair{Key: "side_" + strconv.Itoa(i+1), Value: label},
			notification.FieldPair{Key: "limit_" + strconv.Itoa(i+1), Value: strconv.FormatFloat(limits[i], 'f', -1, 64)},
			notification.FieldPair{Key: "fill_" + strconv.Itoa(i+1), Value: strconv.FormatFloat(fills[i], 'f', -1, 64)},
		)
		if o.ErrMsg != "" {
			fields = append(fields, notification.FieldPair{Key: "err_" + strconv.Itoa(i+1), Value: o.ErrMsg})
		}
	}
	if len(orders) >= 2 {
		qty := orders[0].Qty.InexactFloat64()
		fields = append(fields, notification.FieldPair{Key: "order_qty", Value: strconv.FormatFloat(qty, 'f', -1, 64)})
	}
	if sim {
		fields = append(fields, notification.FieldPair{Key: "is_sim", Value: "1"})
	}

	title := "strategy_entry 下单结果：未套利成功"
	matched, ok := yesno.FillsAligned(fills, mismatchPct)
	if ok {
		title = successTitle(strat)
		profit, _ := calcArbProfitAmount(orders)
		costSum := legCostSum(fills, limits)
		if strat == strategyTypeYesTriple || strat == strategyTypeNoTriple {
			settle := 1.0
			if strat == strategyTypeNoTriple {
				settle = 2.0
			}
			profit = settle*matched - costSum
		}
		fields = append(fields,
			notification.FieldPair{Key: "matched_qty", Value: strconv.FormatFloat(matched, 'f', -1, 64)},
			notification.FieldPair{Key: "cost_sum", Value: strconv.FormatFloat(costSum, 'f', -1, 64)},
			notification.FieldPair{Key: "arb_profit", Value: strconv.FormatFloat(profit, 'f', -1, 64)},
		)
		if strat == strategyTypeYesTriple || strat == strategyTypeNoTriple {
			settle := 1.0
			if strat == strategyTypeNoTriple {
				settle = 2.0
			}
			fields = append(fields, notification.FieldPair{Key: "settle_per_share", Value: strconv.FormatFloat(settle, 'f', -1, 64)})
		}
	} else if strat == strategyTypeBinary && len(fills) == 2 && !sim &&
		orders[0].StrategyMode == persistententity.StrategyModeWSTaker && (fills[0] > 0) != (fills[1] > 0) {
		title = "strategy_entry 单边成交：本场暂停开仓"
		fields = append(fields, notification.FieldPair{Key: "风险", Value: "未自动补单或平仓，请核对实际持仓"})
		if err := notification.GetGlobalNotificationManager().SendErrorAlertWithOrder(ctx, title, fields); err != nil {
			notification.SendErrorLog(ctx, "order_fill_sync-risk-alert", zap.Error(err))
		}
	} else if strat == strategyTypeBinary && len(fills) == 2 && fills[0] > 0 && fills[1] > 0 {
		var rangeFields []notification.FieldPair
		title, rangeFields = binaryFillRangeAlert(orders)
		fields = append(fields, rangeFields...)
	} else {
		amts := make([]float64, len(fills))
		for i := range fills {
			amts[i] = limits[i] * fills[i]
		}
		est := yesno.EstProfitMaxQtyMinusCost(fills, amts, fees)
		fields = append(fields,
			notification.FieldPair{Key: "note", Value: failNote(strat)},
			notification.FieldPair{Key: "预计利润", Value: strconv.FormatFloat(est, 'f', -1, 64)},
		)
	}
	if err := notification.GetGlobalNotificationManager().SendOrderAlert(ctx, title, fields); err != nil {
		return err
	}
	logger.GetLogger().Info("order_fill_sync-order-notify",
		zap.String("arb_opp_no", oppKey),
		zap.String("map_key", mapKey),
		zap.Bool("aligned", ok),
		zap.Bool("sim", sim))
	return nil
}

func (s *Sync) notifyPendingOrderResults(ctx context.Context) int {
	if s == nil || s.orderRepo == nil {
		return 0
	}
	return s.notifyPendingByArbOppNo(ctx, fillShareMismatchPct(ctx, s.thresholdRepo))
}

func (s *Sync) notifyPendingByArbOppNo(ctx context.Context, mismatch float64) int {
	nos, err := s.orderRepo.ListArbOppNosPendingNotify(ctx, defaultBatch)
	if err != nil {
		notification.SendErrorLog(ctx, "order_fill_sync-notify-list-no", zap.Error(err))
		return 0
	}
	var sent int
	for _, no := range nos {
		orders, err := s.orderRepo.ListByArbOppNo(ctx, no)
		if err != nil {
			notification.SendErrorLog(ctx, "order_fill_sync-notify-opp-no", zap.String("arb_opp_no", no), zap.Error(err))
			continue
		}
		if len(orders) == 0 || !allOrdersTerminal(orders) {
			continue
		}
		if len(orders) < 2 {
			if o := orders[0]; o.StrategyType == "RISK_REPAIR" && o.NotifySent == 0 {
				if err := s.notifyRepairOrder(ctx, o); err != nil {
					notification.SendErrorLog(ctx, "order_fill_sync-repair-notify", zap.String("arb_opp_no", no), zap.Error(err))
					continue
				}
			}
			_ = s.orderRepo.MarkNotifySentByArbOppNo(ctx, no)
			continue
		}
		if ordersAlreadyNotified(orders) {
			continue
		}
		settle := s.makerSettleAt(ctx, orders)
		if err := SendArbOppOrderResultAlert(ctx, orders, mismatch, settle); err != nil {
			notification.SendErrorLog(ctx, "order_fill_sync-notify-send", zap.String("arb_opp_no", no), zap.Error(err))
			continue
		}
		if err := s.orderRepo.MarkNotifySentByArbOppNo(ctx, no); err != nil {
			notification.SendErrorLog(ctx, "order_fill_sync-notify-mark", zap.String("arb_opp_no", no), zap.Error(err))
			continue
		}
		sent++
	}
	return sent
}

func (s *Sync) makerSettleAt(ctx context.Context, orders []*persistententity.ArbBinaryOrder) time.Time {
	if s == nil || s.profitRepo == nil || len(orders) == 0 || !persistententity.IsMakerArbMode(orders[0].StrategyMode, orders[0].StrategyType) {
		return time.Time{}
	}
	row, err := s.profitRepo.FindByArbOppNo(ctx, strings.TrimSpace(orders[0].ArbOppNo))
	if err != nil || row == nil || row.SettleAt == nil {
		return time.Time{}
	}
	return row.SettleAt.UTC()
}

func makerArbAlertFields(orders []*persistententity.ArbBinaryOrder, settle time.Time) (string, []notification.FieldPair) {
	sort.Slice(orders, func(i, j int) bool { return orders[i].SideNo < orders[j].SideNo })
	var sxShares, sxNotional, polyNotional, sxFee, polyFee float64
	var polyLegShares []float64
	var filled time.Time
	both := true
	stratType := persistententity.NormalizeMakerArbStrategyType(orders[0].StrategyType)
	fields := []notification.FieldPair{
		{Key: "map_key", Value: strings.TrimSpace(orders[0].MapKey)},
		{Key: "arb_opp_no", Value: strings.TrimSpace(orders[0].ArbOppNo)},
		{Key: "strategy_mode", Value: persistententity.StrategyModeMakerArb},
		{Key: "strategy", Value: stratType},
	}
	if orders[0].IsSim != 0 {
		fields = append(fields, notification.FieldPair{Key: "is_sim", Value: "1"})
	}
	for _, o := range orders {
		fill := nonNegFloat(o.TradeQty.InexactFloat64())
		amt := nonNegFloat(o.TradeAmount.InexactFloat64())
		px := nonNegFloat(o.TradePrice.InexactFloat64())
		fee := nonNegFloat(o.Fee.InexactFloat64())
		if amt <= 0 && px > 0 && fill > 0 {
			amt = px * fill
		}
		if px <= 0 && fill > 0 && amt > 0 {
			px = amt / fill
		}
		plat := strings.ToUpper(strings.TrimSpace(o.Platform))
		switch plat {
		case "SXBET":
			sxShares += fill
			sxNotional += amt
			sxFee += fee
		case "POLYMARKET":
			polyLegShares = append(polyLegShares, fill)
			polyNotional += amt
			polyFee += fee
		}
		if fill <= 1e-8 {
			both = false
		}
		if !o.SentAt.IsZero() && (filled.IsZero() || o.SentAt.Before(filled)) {
			filled = o.SentAt.UTC()
		}
		fields = append(fields,
			notification.FieldPair{Key: legLabel(o), Value: formatLeg(fill, px, amt, fee)},
		)
		if fill <= 1e-8 && strings.TrimSpace(o.ErrMsg) != "" {
			fields = append(fields, notification.FieldPair{Key: legLabel(o) + " 错误", Value: o.ErrMsg})
		}
	}
	st := makerarb.ComputeSettlementMulti(stratType, sxShares, polyLegShares, sxNotional, polyNotional, sxFee, polyFee, filled, settle)
	fields = append(fields,
		notification.FieldPair{Key: "成本", Value: formatUSDC(st.Cost)},
		notification.FieldPair{Key: "手续费", Value: formatUSDC(st.Fee)},
		notification.FieldPair{Key: "最小利润", Value: formatUSDC(st.MinProfit)},
		notification.FieldPair{Key: "最小利润年化", Value: formatAnn(st.HasAnn, st.MinAnn)},
		notification.FieldPair{Key: "最大利润", Value: formatUSDC(st.MaxProfit)},
		notification.FieldPair{Key: "最大利润年化", Value: formatAnn(st.HasAnn, st.MaxAnn)},
		notification.FieldPair{Key: "平均利润", Value: formatUSDC(st.AvgProfit)},
		notification.FieldPair{Key: "平均利润年化", Value: formatAnn(st.HasAnn, st.AvgAnn)},
	)
	title := "maker_arb 对冲结果：有一边没买到"
	note := "有一边没有成交，仓位是裸的。最小利润是裸的这边输，最大利润是裸的这边赢。"
	if both && st.Status == "FULL" {
		title = "maker_arb 对冲结果：各腿均已成交"
		note = "全部赛果均已覆盖兑付。最小利润是最差赛果兑付，最大利润是最好赛果兑付，平均是各赛果均值。"
	}
	fields = append(fields, notification.FieldPair{Key: "说明", Value: note})
	return title, fields
}

func formatLeg(shares, price, amount, fee float64) string {
	return "份额 " + formatNum(shares) + "  价格 " + formatNum(price) + "  金额 " + formatUSDC(amount) + "  手续费 " + formatUSDC(fee)
}

func formatUSDC(v float64) string {
	return formatNum(v) + " USDC"
}

func formatNum(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', 4, 64)
}

func formatAnn(ok bool, rate float64) string {
	if !ok || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return "未知"
	}
	return strconv.FormatFloat(rate*100, 'f', 1, 64) + "%"
}

func nonNegFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func ordersAlreadyNotified(orders []*persistententity.ArbBinaryOrder) bool {
	for _, o := range orders {
		if o.NotifySent != 0 {
			return true
		}
	}
	return false
}

func legLabel(o *persistententity.ArbBinaryOrder) string {
	p := strings.ToUpper(strings.TrimSpace(o.Platform))
	s := strings.TrimSpace(o.Side)
	if s == "" {
		return p
	}
	return p + " " + s
}

// binaryFillRangeAlert 双边都成交但份额未对齐时，按 YES 赢 / NO 赢两种赛果报盈亏区间。
func binaryFillRangeAlert(orders []*persistententity.ArbBinaryOrder) (string, []notification.FieldPair) {
	st, ok := binarySettleRange(orders)
	if !ok {
		return "strategy_entry 双边成交", nil
	}
	return arbPnLTitle, arbPnLFields(st)
}

const arbPnLTitle = "strategy_entry 套利盈亏"

func arbPnLFields(st binarySettle) []notification.FieldPair {
	return []notification.FieldPair{
		{Key: "成本", Value: formatUSDC(st.Cost)},
		{Key: "YES赢", Value: st.YesCause + "  " + formatSignedUSDC(st.YesPnL)},
		{Key: "NO赢", Value: st.NoCause + "  " + formatSignedUSDC(st.NoPnL)},
		{Key: "最大盈利", Value: formatBound(st.MaxProfit)},
		{Key: "最小盈利", Value: formatBound(st.MinProfit)},
		{Key: "最大亏损", Value: formatBound(st.MaxLoss)},
		{Key: "最小亏损", Value: formatBound(st.MinLoss)},
	}
}

// SendRepairResultAlert 补腿结束后告知结果；只要补腿有成交，再发一条补腿后的套利盈亏。
func SendRepairResultAlert(ctx context.Context, in RepairNotify) error {
	title := "strategy_entry 补腿失败"
	if in.Pending {
		title = "strategy_entry 补腿结果未确认"
	} else if in.Success {
		title = "strategy_entry 补腿成功"
	} else if in.Fill > 0 {
		title = "strategy_entry 补腿部分成交"
	}
	fields := []notification.FieldPair{
		{Key: "map_key", Value: in.MapKey},
		{Key: "arb_opp_no", Value: in.ArbOppNo},
		{Key: "动作", Value: in.Action},
		{Key: "状态", Value: in.Status},
		{Key: "委托份额", Value: formatNum(in.Qty)},
		{Key: "成交份额", Value: formatNum(in.Fill)},
		{Key: "order_id", Value: in.OrderID},
	}
	if in.Reason != "" {
		fields = append(fields, notification.FieldPair{Key: "原因", Value: in.Reason})
	}
	if err := notification.GetGlobalNotificationManager().SendOrderAlert(ctx, title, fields); err != nil {
		return err
	}
	if in.Pending || in.Fill <= 0 || len(in.PnLFields) == 0 {
		return nil
	}
	note := "补腿后的盈亏"
	if !in.Success {
		note = "补腿部分成交后的盈亏，未补满的份额仍有敞口"
	}
	pnl := append([]notification.FieldPair{
		{Key: "map_key", Value: in.MapKey},
		{Key: "arb_opp_no", Value: in.ArbOppNo},
		{Key: "说明", Value: note},
	}, in.PnLFields...)
	return notification.GetGlobalNotificationManager().SendOrderAlert(ctx, arbPnLTitle, pnl)
}

// RepairNotify 补腿结果通知。
type RepairNotify struct {
	MapKey    string
	ArbOppNo  string
	Action    string
	Status    string
	Reason    string
	OrderID   string
	Qty       float64
	Fill      float64
	Success   bool
	Pending   bool
	PnLFields []notification.FieldPair
}

// RepairPnLFields 按补腿后的持仓计算套利盈亏字段。
func RepairPnLFields(pair []*persistententity.ArbBinaryOrder, repair *persistententity.ArbBinaryOrder) []notification.FieldPair {
	st, ok := repairSettleRange(pair, repair)
	if !ok {
		return nil
	}
	return arbPnLFields(st)
}

func (s *Sync) notifyRepairOrder(ctx context.Context, repair *persistententity.ArbBinaryOrder) error {
	if repair == nil {
		return nil
	}
	fill := repair.TradeQty.InexactFloat64()
	qty := repair.Qty.InexactFloat64()
	status := strings.ToUpper(strings.TrimSpace(repair.Status))
	in := RepairNotify{
		MapKey: repair.MapKey, ArbOppNo: repair.ArbOppNo, Action: repair.Action, Status: repair.Status,
		Reason: repair.ErrMsg, OrderID: repair.PlatformOrderID, Qty: qty, Fill: fill,
		Success: status == "FILLED" && fill > 0 && (qty <= 0 || fill+1e-6 >= qty),
	}
	if fill > 0 && s != nil && s.orderRepo != nil {
		if source := repairSourceArbOppNo(repair.TimeList); source != "" {
			pair, err := s.orderRepo.ListByArbOppNo(ctx, source)
			if err != nil {
				return err
			}
			in.PnLFields = RepairPnLFields(pair, repair)
		}
	}
	return SendRepairResultAlert(ctx, in)
}

func repairSourceArbOppNo(timeList string) string {
	var meta struct {
		SourceArbOppNo string `json:"source_arb_opp_no"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(timeList)), &meta) != nil {
		return ""
	}
	return strings.TrimSpace(meta.SourceArbOppNo)
}

func repairSettleRange(pair []*persistententity.ArbBinaryOrder, repair *persistententity.ArbBinaryOrder) (binarySettle, bool) {
	if repair == nil || repair.TradeQty.InexactFloat64() <= 0 {
		return binarySettle{}, false
	}
	if strings.EqualFold(repair.Action, "SELL") {
		var poly *persistententity.ArbBinaryOrder
		var cost float64
		for _, o := range pair {
			if o == nil || !strings.EqualFold(o.Platform, "POLYMARKET") {
				continue
			}
			poly = o
			cost += orderTradeAmount(o) + nonNegFloat(o.Fee.InexactFloat64())
		}
		proceeds := orderTradeAmount(repair)
		cost += nonNegFloat(repair.Fee.InexactFloat64())
		if poly == nil || !(cost > 0) || !(proceeds > 0) {
			return binarySettle{}, false
		}
		remain := nonNegFloat(poly.TradeQty.InexactFloat64()) - nonNegFloat(repair.TradeQty.InexactFloat64())
		if remain < 0 {
			remain = 0
		}
		polyWin := proceeds + remain - cost
		otherWin := proceeds - cost
		st := binarySettle{Cost: cost, YesCause: "YES赢", NoCause: "NO赢"}
		if strings.EqualFold(poly.Side, "YES") {
			st.YesPnL, st.NoPnL = polyWin, otherWin
			st.YesCause, st.NoCause = legLabel(poly), "对手方"
		} else {
			st.YesPnL, st.NoPnL = otherWin, polyWin
			st.YesCause, st.NoCause = "对手方", legLabel(poly)
		}
		st.MaxProfit, st.MinProfit, st.MaxLoss, st.MinLoss = profitLossBounds(
			st.YesPnL, st.NoPnL, "YES赢 "+st.YesCause, "NO赢 "+st.NoCause)
		return st, true
	}
	legs := make([]*persistententity.ArbBinaryOrder, 0, 2)
	for _, o := range pair {
		if o == nil {
			continue
		}
		cp := *o
		if strings.EqualFold(cp.Platform, repair.Platform) && strings.EqualFold(cp.Side, repair.Side) {
			cp.TradeQty = repair.TradeQty
			cp.TradePrice = repair.TradePrice
			cp.TradeAmount = repair.TradeAmount
			cp.Fee = repair.Fee
		}
		legs = append(legs, &cp)
	}
	return binarySettleRange(legs)
}

type settleBound struct {
	Amount float64
	Cause  string
}

type binarySettle struct {
	Cost      float64
	YesPnL    float64
	NoPnL     float64
	YesCause  string
	NoCause   string
	MaxProfit settleBound
	MinProfit settleBound
	MaxLoss   settleBound
	MinLoss   settleBound
}

func binarySettleRange(orders []*persistententity.ArbBinaryOrder) (binarySettle, bool) {
	var st binarySettle
	var yesFill, noFill float64
	yesN, noN := 0, 0
	for _, o := range orders {
		if o == nil {
			return st, false
		}
		fill := nonNegFloat(o.TradeQty.InexactFloat64())
		st.Cost += orderTradeAmount(o) + nonNegFloat(o.Fee.InexactFloat64())
		switch strings.ToUpper(strings.TrimSpace(o.Side)) {
		case "YES":
			yesFill += fill
			st.YesCause = legLabel(o)
			yesN++
		case "NO":
			noFill += fill
			st.NoCause = legLabel(o)
			noN++
		default:
			return st, false
		}
	}
	if yesN != 1 || noN != 1 || st.YesCause == "" || st.NoCause == "" {
		return st, false
	}
	st.YesPnL = yesFill - st.Cost
	st.NoPnL = noFill - st.Cost
	st.MaxProfit, st.MinProfit, st.MaxLoss, st.MinLoss = profitLossBounds(
		st.YesPnL, st.NoPnL, "YES赢 "+st.YesCause, "NO赢 "+st.NoCause)
	return st, true
}

func profitLossBounds(yesPnL, noPnL float64, yesCause, noCause string) (maxProfit, minProfit, maxLoss, minLoss settleBound) {
	const eps = 1e-8
	var profits, losses []settleBound
	for _, it := range []settleBound{{yesPnL, yesCause}, {noPnL, noCause}} {
		if it.Amount > eps {
			profits = append(profits, it)
		} else if it.Amount < -eps {
			losses = append(losses, settleBound{Amount: -it.Amount, Cause: it.Cause})
		}
	}
	maxProfit, minProfit = boundEnds(profits)
	maxLoss, minLoss = boundEnds(losses)
	return maxProfit, minProfit, maxLoss, minLoss
}

func boundEnds(items []settleBound) (settleBound, settleBound) {
	if len(items) == 0 {
		return settleBound{Cause: "无"}, settleBound{Cause: "无"}
	}
	maxI, minI := items[0], items[0]
	for _, it := range items[1:] {
		if it.Amount > maxI.Amount {
			maxI = it
		}
		if it.Amount < minI.Amount {
			minI = it
		}
	}
	return maxI, minI
}

func orderTradeAmount(o *persistententity.ArbBinaryOrder) float64 {
	fill := nonNegFloat(o.TradeQty.InexactFloat64())
	amount := o.TradeAmount.InexactFloat64()
	if amount > 0 {
		return amount
	}
	if tp := o.TradePrice.InexactFloat64(); tp > 0 && fill > 0 {
		return tp * fill
	}
	px := o.Price.InexactFloat64()
	if px < 0 {
		px = 0
	}
	return px * fill
}

func formatBound(b settleBound) string {
	if b.Amount <= 0 {
		return "0"
	}
	return formatUSDC(b.Amount) + "  " + b.Cause
}

func formatSignedUSDC(v float64) string {
	if v > 0 {
		return "+" + formatUSDC(v)
	}
	return formatUSDC(v)
}

func legCostSum(fills, limits []float64) float64 {
	var s float64
	for i := range fills {
		s += fills[i] * limits[i]
	}
	return s
}

func successTitle(strat string) string {
	if strat == strategyTypeYesTriple || strat == strategyTypeNoTriple {
		return "strategy_entry 1X2 下单结果：套利成功"
	}
	return "strategy_entry 下单结果：套利成功"
}

func failNote(strat string) string {
	if strat == strategyTypeYesTriple || strat == strategyTypeNoTriple {
		return "三腿成交份额差异超出容忍或未成交，未形成完整套利"
	}
	return "各平台成交份额差异超出容忍或未成交，未形成完整套利"
}
