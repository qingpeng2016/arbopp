package yesno

import (
	"context"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

// BuildHedgeAck 对端执单回报，走与本地 orderStatus 同一套口径。
func legAckClientOrderID(cmd noderelay.HedgeCmd, send watchgroup.SendResult) string {
	if cid := strings.TrimSpace(send.ClientOrderID); cid != "" {
		return cid
	}
	return noderelay.LegClientOrderID(cmd.ArbID, cmd)
}

func BuildHedgeAck(cmd noderelay.HedgeCmd, send watchgroup.SendResult, sendErr error) noderelay.HedgeAck {
	status, errMsg := orderStatus(send.Fill, cmd.Qty, sendErr, send)
	return noderelay.HedgeAck{
		Type:              "HEDGE_ACK",
		ArbID:             strings.TrimSpace(cmd.ArbID),
		MapKey:            strings.TrimSpace(cmd.MapKey),
		Platform:          strings.TrimSpace(cmd.Platform),
		BookID:            strings.TrimSpace(cmd.BookID),
		BuyYes:            cmd.BuyYes,
		Px:                cmd.Px,
		Qty:               cmd.Qty,
		Status:            status,
		ErrMsg:            errMsg,
		Fill:              send.Fill,
		Fee:               send.Fee,
		ClientOrderID:     legAckClientOrderID(cmd, send),
		PlatformOrderID:   strings.TrimSpace(send.PlatformOrderID),
		TSUnixMs:          time.Now().UnixMilli(),
	}
}

// ApplyOutboundHedgeAckAsync 发起节点收到 HEDGE_ACK 后回填 orders（等 Fire 异步落库 ROUTED_PEER 行）。
func ApplyOutboundHedgeAckAsync(d PersistGrab, ack noderelay.HedgeAck) {
	if d.OrderRepo == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for i := 0; i < 40; i++ {
			done, err := applyOutboundHedgeAck(ctx, d, ack)
			if err != nil {
				notification.SendErrorLog(ctx, "strategy_entry-ApplyHedgeAckFailed",
					zap.String("arb_id", ack.ArbID),
					zap.String("map_key", ack.MapKey),
					zap.String("platform", ack.Platform),
					zap.Error(err))
				return
			}
			if done {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		notification.SendErrorLog(ctx, "strategy_entry-ApplyHedgeAckTimeout",
			zap.String("arb_id", ack.ArbID),
			zap.String("map_key", ack.MapKey),
			zap.String("platform", ack.Platform),
			zap.String("status", ack.Status))
	}()
}

func applyOutboundHedgeAck(ctx context.Context, d PersistGrab, ack noderelay.HedgeAck) (done bool, err error) {
	arbID := strings.TrimSpace(ack.ArbID)
	platform := strings.ToUpper(strings.TrimSpace(ack.Platform))
	mapKey := strings.TrimSpace(ack.MapKey)
	if platform == "" {
		return true, nil
	}
	var row *persistententity.ArbBinaryOrder
	cid := strings.TrimSpace(ack.ClientOrderID)
	if cid != "" {
		row, err = d.OrderRepo.FindByClientOrderID(ctx, cid)
	} else if arbID != "" {
		row, err = d.OrderRepo.FindByClientOrderID(ctx, arbID)
	} else {
		row, err = d.OrderRepo.FindLatestRoutedPeer(ctx, mapKey, platform)
	}
	if err != nil {
		return false, err
	}
	if row == nil {
		return false, nil
	}
	if st := strings.ToUpper(strings.TrimSpace(row.Status)); st != "ROUTED_PEER" && st != "" {
		return true, nil
	}
	tradePx := ack.Px
	if tradePx <= 0 {
		tradePx = row.Price.InexactFloat64()
	}
	status := strings.TrimSpace(ack.Status)
	if status == "DUPLICATE" {
		status = "ERROR"
		if strings.TrimSpace(ack.ErrMsg) == "" {
			ack.ErrMsg = "duplicate hedge leg on peer"
		}
	}
	// 保留发起侧 client_order_id（= arb_id）；只回填对端平台单号。
	err = d.OrderRepo.UpdateFromHedgeAck(ctx, row.ID, ack.Fill, ack.Fee, tradePx, status, ack.ErrMsg, ack.PlatformOrderID, "")
	if err != nil {
		return false, err
	}
	if d.OnOrdersWritten != nil {
		d.OnOrdersWritten(mapKey)
	}
	return true, nil
}