package makerarb

import (
	"context"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

// recoveryFillEvent 把重启前已经发生、但本地还没记过的成交切成一笔待对冲事件。
// already 是 orders 表里该 SX 单号已经落库的份额，避免把对冲过的部分再买一次。
func recoveryFillEvent(meta journalQuote, fill *httprepo.SxbetOrderFill, already float64, now time.Time) (SXFillEvent, bool) {
	if fill == nil || fill.NetPayoutQty <= 0 {
		return SXFillEvent{}, false
	}
	delta := fill.NetPayoutQty - already
	if delta <= 0.01 {
		return SXFillEvent{}, false
	}
	avg := fill.AvgPrice
	if !(avg > 0 && avg < 1) {
		avg = meta.Price
	}
	if !(avg > 0 && avg < 1) {
		return SXFillEvent{}, false
	}
	fee := 0.0
	if fill.FeeUSDT > 0 && fill.NetPayoutQty > 0 {
		fee = fill.FeeUSDT * delta / fill.NetPayoutQty
	}
	hash := strings.TrimSpace(meta.MarketHash)
	if hash == "" {
		hash = strings.TrimSpace(meta.Pair.SXMarketHash)
	}
	if hash == "" || strings.TrimSpace(meta.OrderID) == "" {
		return SXFillEvent{}, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return SXFillEvent{
		FillID:                "startup:" + meta.OrderID + ":" + strconv.FormatInt(now.UnixNano(), 36),
		OrderID:               meta.OrderID,
		MarketHash:            hash,
		IsBettingOutcomeOne:   meta.BuyYes,
		IsMaker:               true,
		Status:                "MATCHED",
		StakeUSDC:             delta * avg,
		FillOdds:              avg,
		NetShares:             delta,
		AvgPrice:              avg,
		CeRefundFeeUSDC:       fee,
		ClientOrderID:         meta.ClientOrderID,
		ReceivedAt:            now,
		ForceLive:             true,
		BoundPolyMaxSignPrice: meta.PolyMaxSignPrice,
	}, true
}

// sweepStartupSX 在订阅成交之前撤掉 SX 上残留挂单，并把宕机期间已经成交、本地还没记过的部分拿去对冲。
// 撤单失败时返回错误，调用方不要开私有成交流、也不要续心跳，避免把旧单又续活。
func (r *Runner) sweepStartupSX(ctx context.Context, creds AccountCreds) error {
	if r == nil || r.sxRepo == nil || !creds.SXOK {
		return nil
	}
	known := map[string]journalQuote{}
	if r.journal != nil {
		for _, q := range r.journal.List() {
			id := strings.TrimSpace(q.OrderID)
			if id == "" {
				continue
			}
			q.OrderID = id
			known[id] = q
			if strings.TrimSpace(q.Pair.SXMarketHash) != "" {
				r.engine.RememberPair(q.Pair)
			}
		}
	}
	if active, aerr := r.sxRepo.GetActiveOrders(ctx, creds.SX, ""); aerr != nil {
		logger.WarnZ(ctx, "maker_arb-startup-list-orders-err", zap.Error(aerr))
	} else {
		for _, o := range active {
			id := strings.TrimSpace(o.EffectiveOrderID())
			if id == "" {
				continue
			}
			if _, ok := known[id]; ok {
				continue
			}
			known[id] = journalQuote{
				OrderID:       id,
				ClientOrderID: o.ClientOrderID,
				MarketHash:    strings.TrimSpace(o.MarketHash),
				BuyYes:        o.IsBettingOutcomeOne,
			}
		}
	}
	if err := r.sxRepo.CancelAllOrders(ctx, creds.SX); err != nil {
		return err
	}
	logger.InfoZ(ctx, "maker_arb-startup-cancelled-leftover", zap.Int("tracked_orders", len(known)))

	keep := map[string]struct{}{}
	now := time.Now().UTC()
	for id, meta := range known {
		fill, ferr := r.sxRepo.GetFillsByOrderID(ctx, creds.SX, id)
		if ferr != nil {
			keep[id] = struct{}{}
			logger.WarnZ(ctx, "maker_arb-startup-fill-lookup-err", zap.String("order_id", id), zap.Error(ferr))
			continue
		}
		already := 0.0
		if r.orderRepo != nil {
			sum, serr := r.orderRepo.SumTradeQtyByPlatformOrder(ctx, persistententity.StrategyModeMakerArb, appcommon.PlatformSxbet, id)
			if serr != nil {
				keep[id] = struct{}{}
				logger.WarnZ(ctx, "maker_arb-startup-hedged-lookup-err", zap.String("order_id", id), zap.Error(serr))
				continue
			}
			already = sum
		}
		ev, ok := recoveryFillEvent(meta, fill, already, now)
		if !ok {
			continue
		}
		if !r.engine.hasKnownPair(ev.MarketHash) {
			keep[id] = struct{}{}
			notification.SendErrorLog(ctx, "maker_arb-startup-unhedged-unknown-market",
				zap.String("order_id", id),
				zap.String("market_hash", ev.MarketHash),
				zap.Float64("shares", ev.NetShares))
			continue
		}
		out := r.engine.OnSXFill(ctx, ev)
		if out.Failed {
			keep[id] = struct{}{}
			logger.WarnZ(ctx, "maker_arb-startup-hedge-failed",
				zap.String("order_id", id),
				zap.Float64("shares", ev.NetShares),
				zap.String("err", out.ErrMsg))
		}
	}
	if r.journal != nil {
		r.journal.Retain(keep)
	}
	return nil
}
