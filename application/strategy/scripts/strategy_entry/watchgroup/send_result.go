package watchgroup

// LegTiming 单腿耗时（毫秒 Unix）；合并进 orders.time_list。
type LegTiming struct {
	PreAPIMS   int64
	ExchangeMS int64
	KnownMS    int64
}

// PolyBuyPlan records the exact FAK request separately from the hedge target.
type PolyBuyPlan struct {
	Limit  float64 `json:"limit_price"`
	Size   float64 `json:"request_size"`
	Budget float64 `json:"maker_usdc"`
	Target float64 `json:"target_qty"`
}

// SendResult 单腿发单回报（fill 已折成策略净兑付口径）。
type SendResult struct {
	PolyBuy *PolyBuyPlan
	Pending bool // 已提交但结果未明；即使有部分成交也不能按终态处理。
	Fill    float64
	// TradePrice is the accepted execution price in strategy probability terms.
	// FB derives it from the accepted decimal odds (1 / odds).
	TradePrice float64
	// OrderedQty 本腿实际下出的份额。FB 本金取整后小于策略 qty 时用它判成交，避免整注吃满仍被记成 PARTIAL。0 表示沿用策略 qty。
	OrderedQty      float64
	PlatformOrderID string // Poly orderID / Predict orderHash / SX orderId
	ClientOrderID   string
	Fee             float64 // 结算币手续费；下单瞬间常为 0，由 sync_order_fills 回补
	RoutedPeer      bool    // 对端节点代发单（HEDGE），本进程无直连平台回报
	Timing          LegTiming
}

// FBConfirmed requires a confirmed full fill. A relay send acknowledgement
// or a requested quantity alone does not confirm execution.
func (r SendResult) FBConfirmed(err error, qty float64) bool {
	if err != nil || r.Pending || r.RoutedPeer {
		return false
	}
	if r.OrderedQty > 0 {
		qty = r.OrderedQty
	}
	return qty > 0 && r.Fill > 0 && r.Fill+1e-8 >= qty
}
