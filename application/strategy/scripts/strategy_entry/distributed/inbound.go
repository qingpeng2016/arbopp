package distributed

import (
	"fmt"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/ordertimelist"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

// HandleHedge executes the routed leg on its owning node and records its inbound timeline.
func (r *Runtime) HandleHedge(cmd noderelay.HedgeCmd, mapKey string, outcomes []persistententity.MarketOutcome, send watchgroup.LegSender, simOrders func() bool, orders InboundOrders) {
	if send == nil {
		logger.GetLogger().Warn("relay-hedge-rejected", zap.String("map_key", mapKey), zap.String("arb_id", cmd.ArbID),
			zap.Error(fmt.Errorf("no watch for map_key=%s", mapKey)))
		return
	}
	idx := ResolveHedgeOutcomeIndex(outcomes, cmd)
	if idx < 0 {
		logger.GetLogger().Warn("relay-hedge-rejected",
			zap.String("map_key", mapKey),
			zap.String("platform", cmd.Platform),
			zap.String("arb_id", cmd.ArbID),
			zap.Error(fmt.Errorf("hedge leg not in watch: book_id=%s token=%s pmo=%s",
				cmd.BookID, cmd.LegTokenID, cmd.PlatformMarketOutcomeID)))
		return
	}
	logger.GetLogger().Info("relay-hedge-recv",
		zap.String("map_key", mapKey),
		zap.String("platform", cmd.Platform),
		zap.String("arb_id", cmd.ArbID),
		zap.String("client_order_id", cmd.ClientOrderID),
		zap.Int("outcome_index", idx),
		zap.Bool("buy_yes", cmd.BuyYes),
		zap.Float64("px", cmd.Px),
		zap.Float64("qty", cmd.Qty),
		zap.Bool("sim", simOrders()))
	prof := r.Profile()
	if prof != nil && !prof.IsLocalPlatform(cmd.Platform) {
		logger.GetLogger().Warn("relay-hedge-rejected",
			zap.String("map_key", mapKey),
			zap.String("platform", cmd.Platform),
			zap.Error(fmt.Errorf("hedge platform %s not local on this node", cmd.Platform)))
		return
	}
	recvMs := cmd.HedgeRecvUnixMs
	if recvMs <= 0 {
		recvMs = time.Now().UnixMilli()
	}
	tl := ordertimelist.NewHedge(recvMs)
	platform := strings.ToUpper(strings.TrimSpace(cmd.Platform))
	tl.SetPreAPI(platform, time.Now().UnixMilli())
	res, err := send(idx, cmd.BuyYes, cmd.Px, cmd.Qty, cmd.SideNo)
	known := res.Timing.KnownMS
	if known == 0 {
		known = time.Now().UnixMilli()
	}
	var exPtr *int64
	if res.Timing.ExchangeMS > 0 {
		ex := res.Timing.ExchangeMS
		exPtr = &ex
	} else if res.Timing.KnownMS > 0 && platform != appcommon.PlatformPredict {
		ex := res.Timing.KnownMS
		exPtr = &ex
	}
	tl.SetTerminal(platform, exPtr, known)
	orders.SimOrders = simOrders()
	SaveInboundHedgeAsync(orders, mapKey, cmd, res, err, tl.JSON())
	status, errMsg := yesno.OrderStatusFromSend(res.Fill, cmd.Qty, err, res)
	logger.GetLogger().Info("relay-hedge-done",
		zap.String("map_key", mapKey),
		zap.String("arb_id", cmd.ArbID),
		zap.String("status", status),
		zap.Float64("fill", res.Fill),
		zap.String("platform_order_id", res.PlatformOrderID),
		zap.String("err", errMsg))
}
