// Package orderresultnotify 扫描真实成交订单并发送最终套利结果。
package orderresultnotify

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
)

// TaskName 是订单结果扫描任务在 bot_schedule_config 中的名称。
const TaskName = "order_result_notify"

const defaultBatch = 100

// resultFillMismatchPct mirrors the default entry fill-alignment tolerance.
// The result alert is deliberately more descriptive than a binary success
// flag, so a fully filled but materially unbalanced opportunity is visible.
const resultFillMismatchPct = 0.01

// Sync 扫描同一 arb_opp_no 下的原始腿和补腿，检测至少两个平台均有成交后发送一次套利盈亏通知。
type Sync struct {
	orders persistentrepo.ArbBinaryOrderRepo
	runMu  sync.Mutex
}

// New 创建订单结果扫描器。
func New(orders persistentrepo.ArbBinaryOrderRepo) *Sync {
	return &Sync{orders: orders}
}

// Run 执行一次扫描。发送成功后通过订单表标志幂等，后续补腿行不会再次触发同一机会的通知。
func (s *Sync) Run(ctx context.Context) {
	if s == nil || s.orders == nil || !s.runMu.TryLock() {
		return
	}
	defer s.runMu.Unlock()
	nos, err := s.orders.ListArbOppNosPendingSuccessNotify(ctx, defaultBatch)
	if err != nil {
		notification.SendErrorLog(ctx, "order_result_notify-list", zap.Error(err))
		return
	}
	for _, no := range nos {
		rows, err := s.orders.ListAllByArbOppNo(ctx, no)
		if err != nil {
			notification.SendErrorLog(ctx, "order_result_notify-orders", zap.String("arb_opp_no", no), zap.Error(err))
			continue
		}
		result, ok := buildResult(rows)
		if !ok {
			continue
		}
		if err := notification.GetGlobalNotificationManager().SendOrderAlert(ctx, "strategy_entry 套利成交结果", result.fields()); err != nil {
			notification.SendErrorLog(ctx, "order_result_notify-send", zap.String("arb_opp_no", no), zap.Error(err))
			continue
		}
		if err := s.orders.MarkSuccessNotifySentByArbOppNo(ctx, no); err != nil {
			notification.SendErrorLog(ctx, "order_result_notify-mark", zap.String("arb_opp_no", no), zap.Error(err))
			continue
		}
	}
}

type result struct {
	mapKey    string
	arbOppNo  string
	strategy  string
	platforms []string
	legs      []*leg
	cost      float64
	worst     float64
	best      float64
	outcomes  []float64
	complete  bool
	aligned   bool
}

type leg struct {
	sideNo   uint8
	label    string
	fill     float64
	platform string
}

// buildResult 只接受至少两个交易平台存在真实成交的机会，补腿成交会合并到对应 side_no。
func buildResult(rows []*persistententity.ArbBinaryOrder) (result, bool) {
	if len(rows) == 0 || rows[0] == nil {
		return result{}, false
	}
	base := make(map[uint8]*persistententity.ArbBinaryOrder)
	platformQty := make(map[string]float64)
	platforms := make(map[string]struct{})
	var cost float64
	for _, row := range rows {
		if row == nil {
			continue
		}
		if row.StrategyType != persistententity.StrategyTypeLegRepair && row.SideNo > 0 {
			if _, exists := base[row.SideNo]; !exists {
				base[row.SideNo] = row
			}
		}
		fill := nonNeg(row.TradeQty.InexactFloat64())
		if fill <= 0 {
			continue
		}
		platform := strings.ToUpper(strings.TrimSpace(row.Platform))
		if platform == "" {
			platform = "_UNKNOWN"
		}
		platformQty[platform] += fill
		platforms[platform] = struct{}{}
		cost += tradeAmount(row) + nonNeg(row.Fee.InexactFloat64())
	}
	if len(platforms) < 2 {
		return result{}, false
	}
	first := rows[0]
	for _, row := range rows {
		if row != nil && row.StrategyType != persistententity.StrategyTypeLegRepair {
			first = row
			break
		}
	}
	strategy := strings.TrimSpace(first.StrategyType)
	count := persistententity.StrategyLegCount(strategy)
	if count <= 0 || len(base) != count {
		return fallbackResult(rows, strategy, platforms, platformQty, cost)
	}

	// 先按 side_no 聚合原始成交，再把补腿成交叠加到同一 side_no。
	qtyBySide := make(map[uint8]float64)
	for _, row := range rows {
		if row == nil || row.SideNo == 0 {
			continue
		}
		qtyBySide[row.SideNo] += nonNeg(row.TradeQty.InexactFloat64())
	}
	legs := make([]*leg, 0, count)
	for i := 1; i <= count; i++ {
		row := base[uint8(i)]
		if row == nil {
			return result{}, false
		}
		legs = append(legs, &leg{sideNo: uint8(i), label: legLabel(row), fill: qtyBySide[uint8(i)], platform: strings.ToUpper(strings.TrimSpace(row.Platform))})
	}
	complete := true
	for _, item := range legs {
		if item.fill <= 0 {
			complete = false
			break
		}
	}
	aligned := complete && fillsAligned(legs, resultFillMismatchPct)
	outcomes := make([]float64, len(legs))
	for i, item := range legs {
		if persistententity.StrategyPayoutMultiplier(strategy) == 2 {
			var total float64
			for _, x := range legs {
				total += x.fill
			}
			outcomes[i] = total - item.fill
		} else {
			outcomes[i] = item.fill
		}
	}
	worst, best := outcomes[0]-cost, outcomes[0]-cost
	for _, payout := range outcomes[1:] {
		pnl := payout - cost
		worst = math.Min(worst, pnl)
		best = math.Max(best, pnl)
	}
	platformList := make([]string, 0, len(platforms))
	for p := range platforms {
		platformList = append(platformList, p)
	}
	sort.Strings(platformList)
	return result{mapKey: first.MapKey, arbOppNo: first.ArbOppNo, strategy: strategy, platforms: platformList, legs: legs, cost: cost, worst: worst, best: best, outcomes: outcomes, complete: complete, aligned: aligned}, true
}

func fallbackResult(rows []*persistententity.ArbBinaryOrder, strategy string, platforms map[string]struct{}, platformQty map[string]float64, cost float64) (result, bool) {
	if len(platformQty) < 2 {
		return result{}, false
	}
	minQty := math.Inf(1)
	for _, qty := range platformQty {
		minQty = math.Min(minQty, qty)
	}
	if math.IsInf(minQty, 1) {
		return result{}, false
	}
	platformList := make([]string, 0, len(platforms))
	for p := range platforms {
		platformList = append(platformList, p)
	}
	sort.Strings(platformList)
	pnl := minQty - cost
	first := rows[0]
	for _, row := range rows {
		if row != nil && row.StrategyType != persistententity.StrategyTypeLegRepair {
			first = row
			break
		}
	}
	return result{mapKey: first.MapKey, arbOppNo: first.ArbOppNo, strategy: strategy, platforms: platformList, cost: cost, worst: pnl, best: pnl, complete: true, aligned: platformQtyAligned(platformQty, resultFillMismatchPct)}, true
}

func (r result) fields() []notification.FieldPair {
	status := "部分成交"
	if r.complete && r.aligned {
		status = "各腿均有成交，份额匹配"
	} else if r.complete {
		status = "各腿均有成交，份额不一致"
	}
	fields := []notification.FieldPair{
		{Key: "成交状态", Value: status},
		{Key: "map_key", Value: r.mapKey},
		{Key: "arb_opp_no", Value: r.arbOppNo},
		{Key: "strategy", Value: r.strategy},
		{Key: "成交平台", Value: strings.Join(r.platforms, ", ")},
		{Key: "总成本", Value: formatUSDC(r.cost)},
		{Key: "最坏赛果盈亏", Value: formatSignedUSDC(r.worst)},
		{Key: "最好赛果盈亏", Value: formatSignedUSDC(r.best)},
	}
	for i, leg := range r.legs {
		fields = append(fields,
			notification.FieldPair{Key: "side_" + strconv.Itoa(i+1), Value: leg.label},
			notification.FieldPair{Key: "fill_" + strconv.Itoa(i+1), Value: formatNum(leg.fill)},
		)
		if i < len(r.outcomes) {
			fields = append(fields, notification.FieldPair{Key: "赛果_" + strconv.Itoa(i+1) + "盈亏", Value: formatSignedUSDC(r.outcomes[i] - r.cost)})
		}
	}
	return fields
}

func fillsAligned(legs []*leg, mismatchPct float64) bool {
	if len(legs) == 0 {
		return false
	}
	minFill, maxFill := legs[0].fill, legs[0].fill
	for _, item := range legs {
		if item == nil || item.fill <= 0 {
			return false
		}
		minFill = math.Min(minFill, item.fill)
		maxFill = math.Max(maxFill, item.fill)
	}
	return maxFill > 0 && (maxFill-minFill)/maxFill <= mismatchPct+1e-12
}

func platformQtyAligned(platformQty map[string]float64, mismatchPct float64) bool {
	if len(platformQty) < 2 {
		return false
	}
	minFill, maxFill := math.Inf(1), 0.0
	for _, fill := range platformQty {
		if fill <= 0 {
			return false
		}
		minFill = math.Min(minFill, fill)
		maxFill = math.Max(maxFill, fill)
	}
	return maxFill > 0 && (maxFill-minFill)/maxFill <= mismatchPct+1e-12
}

func legLabel(row *persistententity.ArbBinaryOrder) string {
	platform := strings.ToUpper(strings.TrimSpace(row.Platform))
	side := strings.TrimSpace(row.Side)
	if side == "" {
		return platform
	}
	return platform + " " + side
}

func tradeAmount(row *persistententity.ArbBinaryOrder) float64 {
	if row == nil {
		return 0
	}
	fill := nonNeg(row.TradeQty.InexactFloat64())
	amount := row.TradeAmount.InexactFloat64()
	if amount > 0 {
		return amount
	}
	price := row.TradePrice.InexactFloat64()
	if price <= 0 {
		price = row.Price.InexactFloat64()
	}
	return nonNeg(price) * fill
}

func nonNeg(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func formatNum(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', 4, 64)
}

func formatUSDC(v float64) string { return formatNum(v) + " USDC" }

func formatSignedUSDC(v float64) string {
	if v > 0 {
		return "+" + formatUSDC(v)
	}
	return formatUSDC(v)
}
