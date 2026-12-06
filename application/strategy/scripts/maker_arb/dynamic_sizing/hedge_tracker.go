package dynamicsizing

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// IntentStatus 单笔 Poly 对冲意图的生命周期状态（发 HTTP 请求前强持久化）。
type IntentStatus string

const (
	IntentPending  IntentStatus = "PENDING"  // 已签名落盘、即将或正在发出 HTTP 请求
	IntentDelayed  IntentStatus = "DELAYED"  // 交易所返回 delayed，成交待确认
	IntentUnknown  IntentStatus = "UNKNOWN"  // HTTP 回包丢失且重启无法唯一核实：冻结覆盖份额与资金，禁止自动重发
	IntentTerminal IntentStatus = "TERMINAL" // 已确认终态（全部成交/部分成交终结/取消失败）
)

// HedgeActionType <$1 碎单与正常对冲的分流决策类型（P0-5）。
type HedgeActionType string

const (
	HedgeSkip            HedgeActionType = "SKIP"              // dispatchableDeficit <= 0，无需发新单
	HedgeNormal          HedgeActionType = "NORMAL"            // 常规达标（>= $1），按签名级规范发 FAK
	HedgeRoundup         HedgeActionType = "ROUNDUP"           // 分支 1：微超买凑 $1.01 立即平掉高本金碎单
	HedgeDustPool        HedgeActionType = "DUST_POOL"         // 分支 2：小本金受控碎单池（不触发全局熔断）
	HedgeHaltAndEscalate HedgeActionType = "HALT_AND_ESCALATE" // 分支 3：无法凑单且 SX 裸露 > $3，停挂+保留风险+紧急告警
)

// HedgeIntent 单笔 Poly 对冲发单的强持久化记录（携带唯一签名指纹，绝不受 200 条裁剪）。
type HedgeIntent struct {
	Fingerprint           string       `json:"fingerprint"`             // 唯一标识（EIP-712 orderHash 或 salt 指纹）
	OrderID               string       `json:"order_id,omitempty"`      // 交易所返回的 Poly orderID（丢回包时可能为空）
	AccountKey            string       `json:"account_key"`             // Poly 账号标识（如 proxyAddress）
	MapKey                string       `json:"map_key"`
	SXOrderID             string       `json:"sx_order_id"`
	PolyTokenID           string       `json:"poly_token_id"`
	LimitPrice            float64      `json:"limit_price"`
	RequestedShares       float64      `json:"requested_shares"`
	MakerAmountUSDC       float64      `json:"maker_amount_usdc"`
	ConfirmedFilledShares float64      `json:"confirmed_filled_shares"` // 已确认净成交份额
	ConfirmedSpentUSDC    float64      `json:"confirmed_spent_usdc"`    // 已确认实际支出
	Status                IntentStatus `json:"status"`
	CreatedAt             time.Time    `json:"created_at"`
	UpdatedAt             time.Time    `json:"updated_at"`
}

// UnconfirmedCoverage 返回该未决意图尚未确认的剩余覆盖份额（不与已确认成交重复相减）。
func (hi HedgeIntent) UnconfirmedCoverage() float64 {
	if hi.Status == IntentTerminal {
		return 0
	}
	rem := hi.RequestedShares - hi.ConfirmedFilledShares
	if rem < 0 {
		return 0
	}
	return rem
}

// TokenPositionState 单个 (account, polyTokenID) 的净持仓与缺口台账。
type TokenPositionState struct {
	AccountKey                string  `json:"account_key"`
	MapKey                    string  `json:"map_key"`
	PolyTokenID               string  `json:"poly_token_id"`
	CumSXConfirmedShares      float64 `json:"cum_sx_confirmed_shares"`
	CumSXConfirmedStakeUSDC   float64 `json:"cum_sx_confirmed_stake_usdc"`
	CumPolyConfirmedShares    float64 `json:"cum_poly_confirmed_shares"`
	CumPolyConfirmedSpentUSDC float64 `json:"cum_poly_confirmed_spent_usdc"`
	HaltedForEscalation       bool    `json:"halted_for_escalation"`
	SeenSXFillIDs             map[string]float64 `json:"seen_sx_fill_ids"`
}

// DeficitSnapshot 严格分离“已确认缺口”（报表/风控）与“当前可新发量”（防重复发单）。
type DeficitSnapshot struct {
	AccountKey                  string
	PolyTokenID                 string
	CumSXConfirmedShares        float64
	CumPolyConfirmedShares      float64
	ConfirmedDeficitShares      float64 // 报表与风险用：SX确认 - Poly确认
	InFlightUnconfirmedCoverage float64 // 所有非终态意图的未确认剩余覆盖之和
	DispatchableDeficitShares   float64 // 发单防重用：max(0, ConfirmedDeficit - InFlightUnconfirmedCoverage)
	UnhedgedSXStakeUSDC         float64 // 按均价估算的未配平 SX 裸露本金
	HaltedForEscalation         bool
}

// HedgePlan 本次针对 (account, polyTokenID) 的对冲执行计划。
type HedgePlan struct {
	Action               HedgeActionType
	Reason               string
	Deficit              DeficitSnapshot
	TargetLimitPrice     float64
	SignedPoly           SignedPolyBuy
	ExtraRoundupUSDC     float64 // 若为 ROUNDUP，相对理论净缺口需要额外动用的应急缓冲
	EstimatedMinPnLUSDC  float64 // 计入估算 Taker 费后的预估保底盈亏
	ShouldHaltDirection  bool    // 分支 3：必须立即停止该方向新增挂单
	ShouldCountHedgeFail bool    // 分支 2 受控碎单池为 false，绝不误触全局熔断
}

// RestartRecoveryResult 单条 (account, polyTokenID) 在重启核对所有未决单后的真实可补腿缺口。
type RestartRecoveryResult struct {
	AccountKey                string
	MapKey                    string
	PolyTokenID               string
	ConfirmedDeficitShares    float64
	DispatchableDeficitShares float64
	UnknownIntentsCount       int
}

type hedgeStoreDisk struct {
	Positions map[string]*TokenPositionState `json:"positions"`
	Intents   map[string]*HedgeIntent        `json:"intents"`
	BoundMeta map[string]BoundOrderJournal   `json:"bound_meta"`
}

// BoundOrderJournal 每笔活跃 SX 挂单的持久化绑定参数（解决 quote_journal 不存绑定限价问题）。
type BoundOrderJournal struct {
	SXOrderID             string    `json:"sx_order_id"`
	MapKey                string    `json:"map_key"`
	PolyTokenID           string    `json:"poly_token_id"`
	SXPrice               float64   `json:"sx_price"`
	PolyMaxSignPrice      float64   `json:"poly_max_sign_price"`
	BoundWalkWorstAsk     float64   `json:"bound_walk_worst_ask"`
	BoundWorstMakerAmount float64   `json:"bound_worst_maker_amount"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// HedgeTracker 强持久化对冲意图与净持仓缺口追踪器（P0-3 & P0-5 核心组件）。
// 关键保证：
//   - 写入失败必须向上返回 error，调用方中止发单（fail-closed）；
//   - 永不裁剪活跃/未决/有缺口的记录（不受 quoteJournalCap=200 限制）；
//   - 同一 (account, polyTokenID) 的可新发量计算与占用在同一把锁内原子完成。
type HedgeTracker struct {
	mu        sync.Mutex
	path      string
	failWrite bool // 仅单测注入磁盘写入失败

	positions map[string]*TokenPositionState
	intents   map[string]*HedgeIntent
	boundMeta map[string]BoundOrderJournal
}

// NewHedgeTracker 创建或从磁盘恢复强持久化对冲追踪器（path 为空时仅内存模式，适合纯模拟盘/单测）。
func NewHedgeTracker(path string) (*HedgeTracker, error) {
	t := &HedgeTracker{
		path:      strings.TrimSpace(path),
		positions: make(map[string]*TokenPositionState),
		intents:   make(map[string]*HedgeIntent),
		boundMeta: make(map[string]BoundOrderJournal),
	}
	if t.path != "" {
		if err := t.loadFromDisk(); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// SetFailWriteForTest 仅单测使用：模拟磁盘落盘失败，验证 fail-closed 行为。
func (t *HedgeTracker) SetFailWriteForTest(fail bool) {
	t.mu.Lock()
	t.failWrite = fail
	t.mu.Unlock()
}

func posKey(accountKey, polyTokenID string) string {
	return strings.ToLower(strings.TrimSpace(accountKey)) + "|" + strings.TrimSpace(polyTokenID)
}

func (t *HedgeTracker) ensurePosLocked(accountKey, mapKey, polyTokenID string) *TokenPositionState {
	k := posKey(accountKey, polyTokenID)
	p := t.positions[k]
	if p == nil {
		p = &TokenPositionState{
			AccountKey:    strings.TrimSpace(accountKey),
			MapKey:        strings.TrimSpace(mapKey),
			PolyTokenID:   strings.TrimSpace(polyTokenID),
			SeenSXFillIDs: make(map[string]float64),
		}
		t.positions[k] = p
	}
	if p.MapKey == "" && mapKey != "" {
		p.MapKey = strings.TrimSpace(mapKey)
	}
	if p.SeenSXFillIDs == nil {
		p.SeenSXFillIDs = make(map[string]float64)
	}
	return p
}

// SaveBoundOrderMeta 持久化挂单的绑定 PolyMaxSignPrice 等元数据。
func (t *HedgeTracker) SaveBoundOrderMeta(meta BoundOrderJournal) error {
	id := strings.TrimSpace(meta.SXOrderID)
	if id == "" {
		return fmt.Errorf("empty sx_order_id")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	meta.SXOrderID = id
	if meta.UpdatedAt.IsZero() {
		meta.UpdatedAt = time.Now().UTC()
	}
	t.boundMeta[id] = meta
	return t.persistLocked()
}

// GetBoundOrderMeta 查询挂单绑定元数据。
func (t *HedgeTracker) GetBoundOrderMeta(sxOrderID string) (BoundOrderJournal, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	m, ok := t.boundMeta[strings.TrimSpace(sxOrderID)]
	return m, ok
}

// RecordSXConfirmedFill 幂等登记一笔已确认的 SX 成交到净持仓台账。
func (t *HedgeTracker) RecordSXConfirmedFill(accountKey, mapKey, polyTokenID, fillID string, netShares, stakeUSDC float64) (bool, error) {
	if netShares <= 0 {
		return false, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.ensurePosLocked(accountKey, mapKey, polyTokenID)
	fid := strings.TrimSpace(fillID)
	if fid != "" {
		if _, seen := p.SeenSXFillIDs[fid]; seen {
			return false, nil
		}
		p.SeenSXFillIDs[fid] = netShares
	}
	p.CumSXConfirmedShares += netShares
	p.CumSXConfirmedStakeUSDC += math.Max(0, stakeUSDC)
	return true, t.persistLocked()
}

// DeficitFor 返回指定 (account, polyTokenID) 的已确认缺口与当前可新发量快照。
func (t *HedgeTracker) DeficitFor(accountKey, polyTokenID string) DeficitSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.deficitLocked(accountKey, polyTokenID)
}

func (t *HedgeTracker) deficitLocked(accountKey, polyTokenID string) DeficitSnapshot {
	k := posKey(accountKey, polyTokenID)
	p := t.positions[k]
	out := DeficitSnapshot{
		AccountKey:  strings.TrimSpace(accountKey),
		PolyTokenID: strings.TrimSpace(polyTokenID),
	}
	if p == nil {
		return out
	}
	out.CumSXConfirmedShares = p.CumSXConfirmedShares
	out.CumPolyConfirmedShares = p.CumPolyConfirmedShares
	out.HaltedForEscalation = p.HaltedForEscalation
	if p.CumSXConfirmedShares > p.CumPolyConfirmedShares {
		out.ConfirmedDeficitShares = p.CumSXConfirmedShares - p.CumPolyConfirmedShares
	}
	if p.CumSXConfirmedShares > 1e-9 && out.ConfirmedDeficitShares > 0 {
		avgSXPrice := p.CumSXConfirmedStakeUSDC / p.CumSXConfirmedShares
		out.UnhedgedSXStakeUSDC = out.ConfirmedDeficitShares * avgSXPrice
	}
	var inFlight float64
	for _, intent := range t.intents {
		if posKey(intent.AccountKey, intent.PolyTokenID) != k {
			continue
		}
		inFlight += intent.UnconfirmedCoverage()
	}
	out.InFlightUnconfirmedCoverage = inFlight
	if out.ConfirmedDeficitShares > inFlight {
		out.DispatchableDeficitShares = out.ConfirmedDeficitShares - inFlight
	}
	return out
}

// PlanAndReserveIntent 同一 (account, polyTokenID) 锁内原子完成：
//   1. 计算 confirmedDeficit 与 dispatchableDeficit；
//   2. 按 P0-2 / P0-5 三分支规划本次对冲（NORMAL / ROUNDUP / DUST_POOL / HALT_AND_ESCALATE / SKIP）；
//   3. 若决定发单（NORMAL 或 ROUNDUP），在发 HTTP 请求前把唯一签名指纹强持久化为 PENDING 意图；
//      若持久化落盘失败，直接返回 error，调用方绝不发单（fail-closed）！
func (t *HedgeTracker) PlanAndReserveIntent(
	accountKey, mapKey, sxOrderID, polyTokenID, fingerprint string,
	asks []PriceLevel,
	boundMaxSignPrice float64,
	emergencyPolyBufferUSDC float64,
	cfg Config,
	now time.Time,
) (HedgePlan, *HedgeIntent, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	p := t.ensurePosLocked(accountKey, mapKey, polyTokenID)
	def := t.deficitLocked(accountKey, polyTokenID)
	if def.DispatchableDeficitShares <= 1e-6 {
		return HedgePlan{
			Action:  HedgeSkip,
			Reason:  "no_dispatchable_deficit",
			Deficit: def,
		}, nil, nil
	}

	limitPx, signed := SelectFirstShotPolySign(asks, boundMaxSignPrice, def.DispatchableDeficitShares, cfg.PolyFirstHedgeSlippage, cfg.WalkLevels())
	if !signed.Valid || !(limitPx > 0 && limitPx < 1) {
		return HedgePlan{
			Action:               HedgeHaltAndEscalate,
			Reason:               "invalid_poly_sign_params",
			Deficit:              def,
			ShouldHaltDirection:  true,
			ShouldCountHedgeFail: true,
		}, nil, nil
	}

	// 判断是否达到 Poly $1 最低下单额
	ask1 := limitPx
	if len(asks) > 0 && asks[0].Price > 0 && asks[0].Price < 1 {
		ask1 = asks[0].Price
	}
	needAtAsk1 := def.DispatchableDeficitShares * ask1

	var plan HedgePlan
	if signed.MakerAmountUSDC >= polyMinNotionalUSDC-1e-9 && needAtAsk1 >= polyMinNotionalUSDC-1e-9 {
		plan = HedgePlan{
			Action:           HedgeNormal,
			Reason:           "normal_hedge",
			Deficit:          def,
			TargetLimitPrice: limitPx,
			SignedPoly:       signed,
		}
	} else {
		// 不足 $1：进入 P0-5 三分支完备分流
		roundupShares := AdjustSharesForMinNotional(limitPx, def.DispatchableDeficitShares, polyRoundupTargetUSD)
		roundupSigned := ComputePolySignedBuy(limitPx, roundupShares)
		extraUSDC := math.Max(0, roundupSigned.MakerAmountUSDC-needAtAsk1)

		// 估算计入 Poly Taker 费后的凑单保底盈亏（热门队赢按 SX 净份额兑付；冷门队赢按 Poly 凑单份额兑付）
		estFee := PolyWorstFixedBudgetFee(roundupSigned.MakerAmountUSDC, ask1, cfg.PolyTakerFeeCoef)
		avgSXPrice := 0.0
		if p.CumSXConfirmedShares > 1e-9 {
			avgSXPrice = p.CumSXConfirmedStakeUSDC / p.CumSXConfirmedShares
		}
		sxStakeForDeficit := def.DispatchableDeficitShares * avgSXPrice
		estMinPnL := def.DispatchableDeficitShares - (sxStakeForDeficit + roundupSigned.MakerAmountUSDC + estFee)

		canRoundup := roundupSigned.Valid &&
			roundupSigned.MakerAmountUSDC >= polyMinNotionalUSDC-1e-9 &&
			extraUSDC <= cfg.DustRoundupMaxExtraUSDC+1e-9 &&
			extraUSDC <= emergencyPolyBufferUSDC+1e-9 &&
			estMinPnL >= -cfg.DustRoundupMaxLossUSDC-1e-9

		if canRoundup {
			plan = HedgePlan{
				Action:              HedgeRoundup,
				Reason:              "dust_roundup_immediate_hedge",
				Deficit:             def,
				TargetLimitPrice:    limitPx,
				SignedPoly:          roundupSigned,
				ExtraRoundupUSDC:    extraUSDC,
				EstimatedMinPnLUSDC: estMinPnL,
			}
		} else if def.UnhedgedSXStakeUSDC <= cfg.DustMaxUnhedgedLossUSDC+1e-9 {
			// 分支 2：极小本金受控碎单池，绝不误触全局熔断
			return HedgePlan{
				Action:               HedgeDustPool,
				Reason:               "dust_accumulated_in_pool",
				Deficit:              def,
				EstimatedMinPnLUSDC:  estMinPnL,
				ShouldCountHedgeFail: false,
			}, nil, nil
		} else {
			// 分支 3：无法凑单且 SX 裸露 > $3 -> 停挂该方向 + 保留风险占用 + 紧急告警
			p.HaltedForEscalation = true
			_ = t.persistLocked()
			return HedgePlan{
				Action:               HedgeHaltAndEscalate,
				Reason:               fmt.Sprintf("dust_high_exposure_escalate_sx_%.2f_gt_%.2f", def.UnhedgedSXStakeUSDC, cfg.DustMaxUnhedgedLossUSDC),
				Deficit:              t.deficitLocked(accountKey, polyTokenID),
				EstimatedMinPnLUSDC:  estMinPnL,
				ShouldHaltDirection:  true,
				ShouldCountHedgeFail: false,
			}, nil, nil
		}
	}

	// 发单前强持久化 PENDING 意图（携带唯一签名指纹；写入失败直接中止发单！）
	fp := strings.TrimSpace(fingerprint)
	if fp == "" {
		return plan, nil, fmt.Errorf("missing unique intent fingerprint")
	}
	if _, dup := t.intents[fp]; dup {
		return plan, nil, fmt.Errorf("duplicate intent fingerprint %q", fp)
	}
	intent := &HedgeIntent{
		Fingerprint:     fp,
		AccountKey:      strings.TrimSpace(accountKey),
		MapKey:          strings.TrimSpace(mapKey),
		SXOrderID:       strings.TrimSpace(sxOrderID),
		PolyTokenID:     strings.TrimSpace(polyTokenID),
		LimitPrice:      plan.TargetLimitPrice,
		RequestedShares: plan.SignedPoly.RequestShares,
		MakerAmountUSDC: plan.SignedPoly.MakerAmountUSDC,
		Status:          IntentPending,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	t.intents[fp] = intent
	if err := t.persistLocked(); err != nil {
		// 落盘失败回滚内存占位，严禁在无持久化记录的情况下发单。
		delete(t.intents, fp)
		return plan, nil, fmt.Errorf("persist pending hedge intent failed (aborted send): %w", err)
	}
	cp := *intent
	return plan, &cp, nil
}

// ReserveChaseIntent 第二枪止损补腿专用：在锁内原子读取当前可新发缺口，严格按调用方指定的 chaseLimitPrice
// （不经第一枪压价逻辑改写）计算无截断签单并 fail-closed 持久化 PENDING 意图。
func (t *HedgeTracker) ReserveChaseIntent(
	accountKey, mapKey, sxOrderID, polyTokenID, fingerprint string,
	chaseLimitPrice float64,
	now time.Time,
) (*HedgeIntent, SignedPolyBuy, DeficitSnapshot, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	t.ensurePosLocked(accountKey, mapKey, polyTokenID)
	def := t.deficitLocked(accountKey, polyTokenID)
	if def.DispatchableDeficitShares <= 1e-6 {
		return nil, SignedPolyBuy{}, def, nil
	}
	alignedPx := AlignPolyBuyPrice(chaseLimitPrice)
	reqShares := AdjustSharesNoTruncation(alignedPx, def.DispatchableDeficitShares)
	signed := ComputePolySignedBuy(alignedPx, reqShares)
	if !signed.Valid || signed.MakerAmountUSDC < polyMinNotionalUSDC-1e-9 {
		return nil, signed, def, nil
	}
	fp := strings.TrimSpace(fingerprint)
	if fp == "" {
		return nil, signed, def, fmt.Errorf("missing unique chase intent fingerprint")
	}
	if _, dup := t.intents[fp]; dup {
		return nil, signed, def, fmt.Errorf("duplicate chase intent fingerprint %q", fp)
	}
	intent := &HedgeIntent{
		Fingerprint:     fp,
		AccountKey:      strings.TrimSpace(accountKey),
		MapKey:          strings.TrimSpace(mapKey),
		SXOrderID:       strings.TrimSpace(sxOrderID),
		PolyTokenID:     strings.TrimSpace(polyTokenID),
		LimitPrice:      alignedPx,
		RequestedShares: signed.RequestShares,
		MakerAmountUSDC: signed.MakerAmountUSDC,
		Status:          IntentPending,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	t.intents[fp] = intent
	if err := t.persistLocked(); err != nil {
		delete(t.intents, fp)
		return nil, signed, def, fmt.Errorf("persist pending chase intent failed (aborted send): %w", err)
	}
	cp := *intent
	return &cp, signed, def, nil
}

// UpdateIntentResult 按交易所实查确认结果更新意图状态（只按增量 confirmedFilled 累加至净持仓，绝不重复加或提前清零）。
func (t *HedgeTracker) UpdateIntentResult(
	fingerprint, polyOrderID string,
	status IntentStatus,
	totalConfirmedFilledShares, totalConfirmedSpentUSDC float64,
	now time.Time,
) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	intent := t.intents[strings.TrimSpace(fingerprint)]
	if intent == nil {
		return fmt.Errorf("unknown hedge intent fingerprint %q", fingerprint)
	}
	if oid := strings.TrimSpace(polyOrderID); oid != "" {
		intent.OrderID = oid
	}
	if totalConfirmedFilledShares > intent.ConfirmedFilledShares {
		deltaShares := totalConfirmedFilledShares - intent.ConfirmedFilledShares
		deltaSpent := math.Max(0, totalConfirmedSpentUSDC-intent.ConfirmedSpentUSDC)
		intent.ConfirmedFilledShares = totalConfirmedFilledShares
		intent.ConfirmedSpentUSDC = math.Max(intent.ConfirmedSpentUSDC, totalConfirmedSpentUSDC)

		p := t.ensurePosLocked(intent.AccountKey, intent.MapKey, intent.PolyTokenID)
		p.CumPolyConfirmedShares += deltaShares
		p.CumPolyConfirmedSpentUSDC += deltaSpent
	}
	intent.Status = status
	intent.UpdatedAt = now
	return t.persistLocked()
}

// ReconcileOnRestart 重启恢复核心流程（P0-3）：
//   1. 先按唯一指纹/订单号逐条核对所有非终态 Poly 意图；
//   2. 若回包丢失且无法唯一核实，置为 IntentUnknown 并保留其覆盖份额与资金占用，绝不自动重发；
//   3. 最后汇总每条 (account, polyTokenID) 的真实已确认缺口与安全可新发量。
func (t *HedgeTracker) ReconcileOnRestart(
	queryIntent func(intent HedgeIntent) (orderID string, confirmedFilled float64, confirmedSpent float64, terminal bool, known bool),
	now time.Time,
) ([]RestartRecoveryResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	t.mu.Lock()
	snapshotIntents := make([]HedgeIntent, 0, len(t.intents))
	for _, it := range t.intents {
		if it.Status != IntentTerminal {
			snapshotIntents = append(snapshotIntents, *it)
		}
	}
	t.mu.Unlock()

	for _, it := range snapshotIntents {
		if queryIntent == nil {
			_ = t.UpdateIntentResult(it.Fingerprint, it.OrderID, IntentUnknown, it.ConfirmedFilledShares, it.ConfirmedSpentUSDC, now)
			continue
		}
		oid, filled, spent, terminal, known := queryIntent(it)
		if !known {
			// 无法唯一核实：必须置为 UNKNOWN，保留未确认覆盖与资金占用，绝不自动补发第二枪！
			_ = t.UpdateIntentResult(it.Fingerprint, oid, IntentUnknown, it.ConfirmedFilledShares, it.ConfirmedSpentUSDC, now)
			continue
		}
		st := IntentDelayed
		if terminal {
			st = IntentTerminal
		}
		_ = t.UpdateIntentResult(it.Fingerprint, oid, st, filled, spent, now)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]RestartRecoveryResult, 0, len(t.positions))
	for k, p := range t.positions {
		def := t.deficitLocked(p.AccountKey, p.PolyTokenID)
		unk := 0
		for _, it := range t.intents {
			if posKey(it.AccountKey, it.PolyTokenID) == k && it.Status == IntentUnknown {
				unk++
			}
		}
		if def.ConfirmedDeficitShares > 1e-6 || unk > 0 {
			out = append(out, RestartRecoveryResult{
				AccountKey:                p.AccountKey,
				MapKey:                    p.MapKey,
				PolyTokenID:               p.PolyTokenID,
				ConfirmedDeficitShares:    def.ConfirmedDeficitShares,
				DispatchableDeficitShares: def.DispatchableDeficitShares,
				UnknownIntentsCount:       unk,
			})
		}
	}
	return out, t.persistLocked()
}

func (t *HedgeTracker) loadFromDisk() error {
	b, err := os.ReadFile(t.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(b) == 0 {
		return nil
	}
	var disk hedgeStoreDisk
	if err := json.Unmarshal(b, &disk); err != nil {
		return fmt.Errorf("parse hedge tracker store %s: %w", t.path, err)
	}
	if disk.Positions != nil {
		t.positions = disk.Positions
	}
	if disk.Intents != nil {
		t.intents = disk.Intents
	}
	if disk.BoundMeta != nil {
		t.boundMeta = disk.BoundMeta
	}
	return nil
}

func (t *HedgeTracker) persistLocked() error {
	if t.failWrite {
		return fmt.Errorf("injected disk write failure")
	}
	if t.path == "" {
		return nil
	}
	disk := hedgeStoreDisk{
		Positions: t.positions,
		Intents:   t.intents,
		BoundMeta: t.boundMeta,
	}
	b, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(t.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := t.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, t.path)
}
