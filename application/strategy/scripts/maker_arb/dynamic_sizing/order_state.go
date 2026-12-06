package dynamicsizing

import (
	"math"
	"strings"
)

// OrderConservation 单笔 SX 挂单的四项守恒状态快照（全部统一用 SX 下注本金 USDC 口径，同时给出折算份额）。
// 恒等守恒式：
//
//	InitialStakeUSDC = RestingStakeUSDC + ConfirmedFilledStakeUSDC + ConfirmedCancelledStakeUSDC + VanishedStakeUSDC
type OrderConservation struct {
	OrderID                     string  `json:"order_id"`
	Price                       float64 `json:"price"`
	MakerFee                    float64 `json:"maker_fee"`
	InitialStakeUSDC            float64 `json:"initial_stake_usdc"`
	MinOrderUpdateRemUSDC       float64 `json:"min_order_update_rem_usdc"`
	RestingStakeUSDC            float64 `json:"resting_stake_usdc"`
	ConfirmedFilledStakeUSDC    float64 `json:"confirmed_filled_stake_usdc"`
	ConfirmedFilledShares       float64 `json:"confirmed_filled_shares"`
	ConfirmedCancelledStakeUSDC float64 `json:"confirmed_cancelled_stake_usdc"`
	VanishedStakeUSDC           float64 `json:"vanished_stake_usdc"`
	Terminal                    bool    `json:"terminal"`
}

func (c OrderConservation) RestingShares() float64 {
	return StakeToExpectedNetShares(c.RestingStakeUSDC, c.Price, c.MakerFee)
}

func (c OrderConservation) VanishedShares() float64 {
	return StakeToExpectedNetShares(c.VanishedStakeUSDC, c.Price, c.MakerFee)
}

// OrderStateMachine 按 orderID 维护单调四项守恒状态机，彻底消除 orders_v3 / fills_v3 乱序双扣与重启重冻。
type OrderStateMachine struct {
	OrderID               string             `json:"order_id"`
	Price                 float64            `json:"price"`
	MakerFee              float64            `json:"maker_fee"`
	InitialStakeUSDC      float64            `json:"initial_stake_usdc"`
	MinOrderUpdateRemUSDC float64            `json:"min_order_update_rem_usdc"`
	ConfirmedFilledStake  float64            `json:"confirmed_filled_stake"`
	ConfirmedFilledShares float64            `json:"confirmed_filled_shares"`
	ConfirmedCancelled    float64            `json:"confirmed_cancelled"`
	Terminal              bool               `json:"terminal"`
	SeenFillIDs           map[string]float64 `json:"seen_fill_ids"`
}

// NewOrderStateMachine 初始化一笔 SX 挂单的四项守恒状态机。
func NewOrderStateMachine(orderID string, price, makerFee, initialStakeUSDC float64) *OrderStateMachine {
	if initialStakeUSDC < 0 {
		initialStakeUSDC = 0
	}
	return &OrderStateMachine{
		OrderID:               strings.TrimSpace(orderID),
		Price:                 price,
		MakerFee:              makerFee,
		InitialStakeUSDC:      initialStakeUSDC,
		MinOrderUpdateRemUSDC: initialStakeUSDC,
		SeenFillIDs:           make(map[string]float64),
	}
}

// OnOrderUpdate 处理 account:orders_v3 的 ACTIVE 剩余量快照。
// 严格单调不增：乱序到达的旧快照（remainingUSDC > 当前最小值）直接忽略，绝不倒灌。
func (m *OrderStateMachine) OnOrderUpdate(remainingUSDC float64) OrderConservation {
	if m == nil {
		return OrderConservation{}
	}
	if remainingUSDC < 0 {
		remainingUSDC = 0
	}
	if remainingUSDC < m.MinOrderUpdateRemUSDC {
		m.MinOrderUpdateRemUSDC = remainingUSDC
	}
	return m.Snapshot()
}

// OnFill 处理一笔去重后的 SX 成交（来自 fills_v3 或 REST 对账补偿）。
// 幂等：相同 fillID 重复调用不会重复累加。返回是否为新成交。
func (m *OrderStateMachine) OnFill(fillID string, fillStakeUSDC, fillShares float64) (applied bool, snap OrderConservation) {
	if m == nil {
		return false, OrderConservation{}
	}
	fid := strings.TrimSpace(fillID)
	if fid != "" {
		if m.SeenFillIDs == nil {
			m.SeenFillIDs = make(map[string]float64)
		}
		if _, exists := m.SeenFillIDs[fid]; exists {
			return false, m.Snapshot()
		}
	}
	if fillStakeUSDC < 0 {
		fillStakeUSDC = 0
	}
	if fillShares < 0 {
		fillShares = 0
	}
	if fillStakeUSDC <= 0 && fillShares > 0 && m.Price > 0 {
		fillStakeUSDC = fillShares * m.Price
	}
	if fillShares <= 0 && fillStakeUSDC > 0 && m.Price > 0 {
		fillShares = StakeToExpectedNetShares(fillStakeUSDC, m.Price, m.MakerFee)
	}
	if fid != "" {
		m.SeenFillIDs[fid] = fillStakeUSDC
	}
	m.ConfirmedFilledStake += fillStakeUSDC
	if m.ConfirmedFilledStake > m.InitialStakeUSDC+1e-6 {
		// 容忍极小浮点舍入
		m.ConfirmedFilledStake = m.InitialStakeUSDC
	}
	m.ConfirmedFilledShares += fillShares
	// 如果曾因提前撤单估计了 ConfirmedCancelled，成交优先核实，保证四项和不超过 Initial。
	maxCancel := math.Max(0, m.InitialStakeUSDC-m.ConfirmedFilledStake)
	if m.ConfirmedCancelled > maxCancel {
		m.ConfirmedCancelled = maxCancel
	}
	return true, m.Snapshot()
}

// OnCancelConfirmed 在交易所明确确认撤单/过期且核清累计真实成交后调用。
// 若 exchangeTotalFilledStake >= 0，表示已通过交易所核实该单最终累计成交本金，据此精确计算确认撤销未成交余量；
// 若仅撤单回执到达、尚未核清成交（exchangeTotalFilledStake < 0），调用方应传入 -1，此时只将 MinOrderUpdateRem 归零，
// 尚未确认的差额自动留在 VanishedStakeUSDC 冻结等待对账，绝不提前释放。
func (m *OrderStateMachine) OnCancelConfirmed(exchangeTotalFilledStake float64) OrderConservation {
	if m == nil {
		return OrderConservation{}
	}
	m.MinOrderUpdateRemUSDC = 0
	if exchangeTotalFilledStake >= 0 {
		effectiveFilled := math.Max(m.ConfirmedFilledStake, exchangeTotalFilledStake)
		if effectiveFilled > m.InitialStakeUSDC {
			effectiveFilled = m.InitialStakeUSDC
		}
		cancelled := math.Max(0, m.InitialStakeUSDC-effectiveFilled)
		if cancelled > m.ConfirmedCancelled {
			m.ConfirmedCancelled = cancelled
		}
		m.Terminal = true
	}
	return m.Snapshot()
}

// Snapshot 计算严格满足四项守恒的当前快照。
func (m *OrderStateMachine) Snapshot() OrderConservation {
	if m == nil {
		return OrderConservation{}
	}
	capAfterDone := math.Max(0, m.InitialStakeUSDC-m.ConfirmedFilledStake-m.ConfirmedCancelled)
	resting := math.Min(m.MinOrderUpdateRemUSDC, capAfterDone)
	if resting < 1e-9 {
		resting = 0
	}
	vanished := m.InitialStakeUSDC - resting - m.ConfirmedFilledStake - m.ConfirmedCancelled
	if vanished < 1e-9 {
		vanished = 0
	}
	return OrderConservation{
		OrderID:                     m.OrderID,
		Price:                       m.Price,
		MakerFee:                    m.MakerFee,
		InitialStakeUSDC:            m.InitialStakeUSDC,
		MinOrderUpdateRemUSDC:       m.MinOrderUpdateRemUSDC,
		RestingStakeUSDC:            resting,
		ConfirmedFilledStakeUSDC:    m.ConfirmedFilledStake,
		ConfirmedFilledShares:       m.ConfirmedFilledShares,
		ConfirmedCancelledStakeUSDC: m.ConfirmedCancelled,
		VanishedStakeUSDC:           vanished,
		Terminal:                    m.Terminal,
	}
}
