package orderfillsync

import (
	"context"
	"math"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// Count outcomes separately even when multiple legs have the same venue and
// side. Repair fills add to, rather than replace, the original partial fill.
func positions(legs, repairs []*entity.ArbBinaryOrder) (qty []float64, cost, floor float64, ok bool) {
	if len(legs) < 2 || legs[0] == nil || len(legs) != entity.StrategyLegCount(legs[0].StrategyType) {
		return
	}
	bySide := map[uint8]*entity.ArbBinaryOrder{}
	qty = make([]float64, len(legs))
	for _, o := range legs {
		if o == nil || o.StrategyType != legs[0].StrategyType || o.ArbOppNo != legs[0].ArbOppNo || o.SideNo == 0 || int(o.SideNo) > len(legs) || bySide[o.SideNo] != nil {
			return
		}
		bySide[o.SideNo] = o
		qty[o.SideNo-1] = nonNegFloat(o.TradeQty.InexactFloat64())
		cost += orderTradeAmount(o) + nonNegFloat(o.Fee.InexactFloat64())
	}
	for _, r := range repairs {
		if r == nil || r.Action != "BUY" || r.IsSim != 0 || r.StrategyType != entity.StrategyTypeLegRepair || repairSourceArbOppNo(r.TimeList) != legs[0].ArbOppNo {
			return
		}
		o := bySide[r.SideNo]
		if o == nil || r.MapKey != o.MapKey || r.Platform != o.Platform || o.Side != r.Side || o.TokenID != r.TokenID || o.PlatformMarketOutcomeID != r.PlatformMarketOutcomeID {
			return
		}
		qty[r.SideNo-1] += nonNegFloat(r.TradeQty.InexactFloat64())
		cost += orderTradeAmount(r) + nonNegFloat(r.Fee.InexactFloat64())
	}
	floor = entity.GuaranteedPayout(legs[0].StrategyType, qty)
	ok = true
	return
}

func (s *Sync) repairedPosition(ctx context.Context, source string) ([]notification.FieldPair, error) {
	legs, err := s.orderRepo.ListByArbOppNo(ctx, source)
	if err != nil {
		return nil, err
	}
	repairs, err := s.orderRepo.ListRepairs(ctx, source)
	if err != nil {
		return nil, err
	}
	q, cost, floor, ok := positions(legs, repairs)
	if !ok {
		return nil, nil
	}
	if s.oppRepo != nil {
		id, err := s.oppRepo.FindIDByArbOppNo(ctx, source)
		if err != nil {
			return nil, err
		}
		if id != 0 {
			if err = s.oppRepo.UpdateArbProfitAmount(ctx, id, floor-cost); err != nil {
				return nil, err
			}
		}
	}
	minQ, maxQ := math.Inf(1), 0.0
	for _, v := range q {
		minQ = math.Min(minQ, v)
		maxQ = math.Max(maxQ, v)
	}
	return []notification.FieldPair{
		{Key: "source_arb_opp_no", Value: source}, {Key: "strategy", Value: legs[0].StrategyType},
		{Key: "总成本", Value: formatUSDC(cost)}, {Key: "最低兑付", Value: formatUSDC(floor)},
		{Key: "最坏赛果盈亏", Value: formatSignedUSDC(floor - cost)}, {Key: "各腿份额差", Value: formatNum(maxQ - minQ)},
	}, nil
}
