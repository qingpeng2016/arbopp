package orderfillsync

import (
	"context"
	"sort"
	"strconv"
	"strings"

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
func SendArbOppOrderResultAlert(ctx context.Context, orders []*persistententity.ArbBinaryOrder, mismatchPct float64) error {
	if len(orders) == 0 {
		return nil
	}
	sort.Slice(orders, func(i, j int) bool { return orders[i].SideNo < orders[j].SideNo })
	if !allOrdersTerminal(orders) {
		return nil
	}
	strat := strings.TrimSpace(orders[0].StrategyType)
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
			_ = s.orderRepo.MarkNotifySentByArbOppNo(ctx, no)
			continue
		}
		if ordersAlreadyNotified(orders) {
			continue
		}
		if err := SendArbOppOrderResultAlert(ctx, orders, mismatch); err != nil {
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