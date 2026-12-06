package makerarb

import (
	"context"
	"strings"
	"time"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// RefreshOppProfit 用这组订单的真实成交重写利润行。
func RefreshOppProfit(ctx context.Context, profitRepo persistentrepo.MakerArbProfitRepo, orders []*persistententity.ArbBinaryOrder) error {
	if profitRepo == nil || len(orders) == 0 {
		return nil
	}
	opp := strings.TrimSpace(orders[0].ArbOppNo)
	if opp == "" || !persistententity.IsMakerArbMode(orders[0].StrategyMode, orders[0].StrategyType) {
		return nil
	}
	existing, err := profitRepo.FindByArbOppNo(ctx, opp)
	if err != nil {
		return err
	}
	settle := settleTime(ctx, profitRepo, existing, orders[0].MapKey)
	row := RebuildProfitFromOrders(existing, orders, settle)
	return profitRepo.UpdateSettlement(ctx, row)
}

// RecomputeAllProfits 按 orders 重算已有 maker_arb 利润。启动时把对冲瞬间误记的 0 成交改正。
func RecomputeAllProfits(ctx context.Context, orderRepo persistentrepo.ArbBinaryOrderRepo, profitRepo persistentrepo.MakerArbProfitRepo) (int, error) {
	if orderRepo == nil || profitRepo == nil {
		return 0, nil
	}
	rows, err := orderRepo.ListByStrategyMode(ctx, persistententity.StrategyModeMakerArb)
	if err != nil {
		return 0, err
	}
	groups := map[string][]*persistententity.ArbBinaryOrder{}
	for _, row := range rows {
		if row == nil {
			continue
		}
		opp := strings.TrimSpace(row.ArbOppNo)
		if opp == "" {
			continue
		}
		groups[opp] = append(groups[opp], row)
	}
	n := 0
	for _, list := range groups {
		if err := RefreshOppProfit(ctx, profitRepo, list); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func settleTime(ctx context.Context, profitRepo persistentrepo.MakerArbProfitRepo, existing *persistententity.MakerArbProfit, mapKey string) time.Time {
	if existing != nil && existing.SettleAt != nil && !existing.SettleAt.IsZero() {
		return existing.SettleAt.UTC()
	}
	raws, err := profitRepo.EventEndTimes(ctx, strings.TrimSpace(mapKey))
	if err != nil {
		return time.Time{}
	}
	t, ok := LatestEventEnd(raws)
	if !ok {
		return time.Time{}
	}
	return t
}
