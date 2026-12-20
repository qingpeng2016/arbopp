package broker

import (
	"fmt"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

// SimulateSend 模拟成交：不调用交易所，按委托量全额 FILLED。
func SimulateSend(px, qty float64) watchgroup.SendResult {
	_ = px
	id := fmt.Sprintf("sim-%d", time.Now().UnixNano())
	return watchgroup.SendResult{
		Fill:            qty,
		TradePrice:      px,
		ClientOrderID:   id,
		PlatformOrderID: id,
	}
}
