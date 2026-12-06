package dynamicsizing

import (
	"fmt"
	"math"
	"sync"
)

// ReservationEntry 单个挂单槽位或订单在原子预留台账中的四态资金占用。
type ReservationEntry struct {
	SlotKey  string
	OrderID  string
	MapKey   string
	PolyRate float64 // 每 $1 SX 本金对应的最大 Poly 签单额比例（worstMakerAmount / initialSXStake）

	PendingPlaceSX   float64
	PendingPlacePoly float64

	RestingSX   float64
	RestingPoly float64

	VanishedOrCancelSX   float64
	VanishedOrCancelPoly float64

	PendingHedgeSX   float64
	PendingHedgePoly float64
}

// LedgerSnapshot 原子台账审计快照（可精确复算还挂多少、待核多少、待对冲多少、还占多少钱）。
type LedgerSnapshot struct {
	SXWalletUSDC   float64
	PolyWalletUSDC float64

	PendingPlaceSX       float64
	PendingPlacePoly     float64
	RestingSX            float64
	RestingPoly          float64
	VanishedOrCancelSX   float64
	VanishedOrCancelPoly float64
	PendingHedgeSX       float64
	PendingHedgePoly     float64

	TotalSXReservedUSDC   float64
	RawPolyReservedUSDC   float64
	EffPolyReservedUSDC   float64 // 考虑杠杆折算后的普通挂单占用
	NormalFreeSXUSDC      float64 // wallet*0.85 - reserved
	NormalFreePolyUSDC    float64 // wallet*0.85 - effReserved
	EmergencyBufferPoly   float64 // 禁止普通挂单占用的应急缓冲可用额（wallet - rawReserved）
	SettledTotalExposure  float64
	ReservedTotalExposure float64
}

// ReservationLedger 四态原子资金与敞口预留台账（发 SX 单前在锁内原子扣减，杜绝并发多槽位重复消费余额）。
type ReservationLedger struct {
	mu                    sync.Mutex
	sxWalletUSDC          float64
	polyWalletUSDC        float64
	safetyRatio           float64
	restingLeverage       float64
	maxMarketExposureUSDC float64
	maxTotalExposureUSDC  float64

	bySlot               map[string]*ReservationEntry
	byOrderID            map[string]*ReservationEntry
	settledMarketExpUSDC map[string]float64
	settledTotalExpUSDC  float64
	extraPolyBufferUsed  float64 // 应急缓冲已动用额（凑 $1.01 碎单或二枪止损补腿）
}

// NewReservationLedger 创建四态原子预留台账。
func NewReservationLedger(sxWallet, polyWallet, safetyRatio, restingLeverage, maxMarketExp, maxTotalExp float64) *ReservationLedger {
	if safetyRatio <= 0 || safetyRatio > 1 {
		safetyRatio = 0.85
	}
	if restingLeverage < 1.0 {
		restingLeverage = 1.0
	}
	return &ReservationLedger{
		sxWalletUSDC:          math.Max(0, sxWallet),
		polyWalletUSDC:        math.Max(0, polyWallet),
		safetyRatio:           safetyRatio,
		restingLeverage:       restingLeverage,
		maxMarketExposureUSDC: math.Max(0, maxMarketExp),
		maxTotalExposureUSDC:  math.Max(0, maxTotalExp),
		bySlot:                make(map[string]*ReservationEntry),
		byOrderID:             make(map[string]*ReservationEntry),
		settledMarketExpUSDC:  make(map[string]float64),
	}
}

// UpdateConfigAndWallets 热刷新钱包余额与风控参数。
func (l *ReservationLedger) UpdateConfigAndWallets(sxWallet, polyWallet, safetyRatio, restingLeverage, maxMarketExp, maxTotalExp float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if sxWallet >= 0 {
		l.sxWalletUSDC = sxWallet
	}
	if polyWallet >= 0 {
		l.polyWalletUSDC = polyWallet
	}
	if safetyRatio > 0 && safetyRatio <= 1 {
		l.safetyRatio = safetyRatio
	}
	if restingLeverage >= 1.0 {
		l.restingLeverage = restingLeverage
	} else {
		l.restingLeverage = 1.0
	}
	l.maxMarketExposureUSDC = math.Max(0, maxMarketExp)
	l.maxTotalExposureUSDC = math.Max(0, maxTotalExp)
}

// HardCapContextForSlot 返回指定槽位用于计算硬上限的上下文。
// 若 excludeSlotResting=true（用于检查旧单还能不能留），会剔除该槽位自身当前的 Resting 占用，避免旧单自己挤掉自己。
func (l *ReservationLedger) HardCapContextForSlot(slotKey, mapKey string, isLive bool, sxBestAsk float64, excludeSlotResting bool) HardCapInput {
	l.mu.Lock()
	defer l.mu.Unlock()

	snap := l.snapshotLocked()
	sxRes := snap.TotalSXReservedUSDC
	polyRes := snap.EffPolyReservedUSDC
	mktRes := l.reservedMarketExposureLocked(mapKey)
	totRes := snap.ReservedTotalExposure

	if excludeSlotResting {
		if e := l.bySlot[slotKey]; e != nil {
			sxRes = math.Max(0, sxRes-e.RestingSX)
			polyRes = math.Max(0, polyRes-e.RestingPoly/l.restingLeverage)
			exclExp := e.RestingSX + e.RestingPoly
			mktRes = math.Max(0, mktRes-exclExp)
			totRes = math.Max(0, totRes-exclExp)
		}
	}

	remBudget := math.MaxFloat64
	if l.maxMarketExposureUSDC > 0 {
		remMkt := math.Max(0, l.maxMarketExposureUSDC-l.settledMarketExpUSDC[mapKey]-mktRes)
		remBudget = math.Min(remBudget, remMkt)
	}
	if l.maxTotalExposureUSDC > 0 {
		remTot := math.Max(0, l.maxTotalExposureUSDC-l.settledTotalExpUSDC-totRes)
		remBudget = math.Min(remBudget, remTot)
	}

	return HardCapInput{
		IsLive:              isLive,
		RemainingBudgetUSDC: remBudget,
		SXWalletUSDC:        l.sxWalletUSDC,
		SXReservedUSDC:      sxRes,
		PolyWalletUSDC:      l.polyWalletUSDC,
		PolyReservedUSDC:    polyRes,
		SXBestAsk:           sxBestAsk,
	}
}

// TryReservePlace 在发 SX 挂单前原子预留 SX 与 Poly 额度（状态：PendingPlace）。
// 任一约束（单场敞口、全局敞口、SX 普通余额、Poly 普通余额）不足时原子拒绝，绝不超花。
func (l *ReservationLedger) TryReservePlace(slotKey, mapKey string, sxStakeUSDC, polyWorstMakerUSDC float64) (bool, string) {
	if sxStakeUSDC <= 0 || polyWorstMakerUSDC <= 0 {
		return false, "invalid_reserve_amount"
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if prev := l.bySlot[slotKey]; prev != nil && (prev.PendingPlaceSX > 0 || prev.RestingSX > 0) {
		return false, "slot_already_reserved"
	}

	snap := l.snapshotLocked()
	if sxStakeUSDC > snap.NormalFreeSXUSDC+1e-9 {
		return false, fmt.Sprintf("sx_cash_insufficient_need_%.2f_free_%.2f", sxStakeUSDC, snap.NormalFreeSXUSDC)
	}
	// PendingPlace 恒按 1:1 校验（哪怕高杠杆模式下，发单瞬间也不得超额）
	if polyWorstMakerUSDC > snap.NormalFreePolyUSDC+1e-9 {
		return false, fmt.Sprintf("poly_cash_insufficient_need_%.2f_free_%.2f", polyWorstMakerUSDC, snap.NormalFreePolyUSDC)
	}

	combined := sxStakeUSDC + polyWorstMakerUSDC
	if l.maxMarketExposureUSDC > 0 {
		usedMkt := l.settledMarketExpUSDC[mapKey] + l.reservedMarketExposureLocked(mapKey)
		if usedMkt+combined > l.maxMarketExposureUSDC+1e-9 {
			return false, "market_exposure_cap_exceeded"
		}
	}
	if l.maxTotalExposureUSDC > 0 {
		usedTot := l.settledTotalExpUSDC + snap.ReservedTotalExposure
		if usedTot+combined > l.maxTotalExposureUSDC+1e-9 {
			return false, "total_exposure_cap_exceeded"
		}
	}

	rate := polyWorstMakerUSDC / sxStakeUSDC
	e := &ReservationEntry{
		SlotKey:          slotKey,
		MapKey:           mapKey,
		PolyRate:         rate,
		PendingPlaceSX:   sxStakeUSDC,
		PendingPlacePoly: polyWorstMakerUSDC,
	}
	l.bySlot[slotKey] = e
	return true, "ok"
}

// PromotePlaceToResting SX 挂单成功落簿后，将预留从 PendingPlace 无缝转入 Resting 并绑定 orderID。
func (l *ReservationLedger) PromotePlaceToResting(slotKey, orderID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.bySlot[slotKey]
	if e == nil {
		return
	}
	e.OrderID = orderID
	e.RestingSX = e.PendingPlaceSX
	e.RestingPoly = e.PendingPlacePoly
	e.PendingPlaceSX = 0
	e.PendingPlacePoly = 0
	if orderID != "" {
		l.byOrderID[orderID] = e
	}
}

// AbortPendingPlace SX 发单失败时释放 PendingPlace 预留。
func (l *ReservationLedger) AbortPendingPlace(slotKey string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.bySlot[slotKey]
	if e == nil {
		return
	}
	e.PendingPlaceSX = 0
	e.PendingPlacePoly = 0
	l.cleanupIfEmptyLocked(e)
}

// MarkCancelInFlight 撤单发出但尚未确认时，将 Resting 无缝转入 VanishedOrCancel，绝不在撤单途中释放额度。
func (l *ReservationLedger) MarkCancelInFlight(orderID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.byOrderID[orderID]
	if e == nil {
		return
	}
	e.VanishedOrCancelSX += e.RestingSX
	e.VanishedOrCancelPoly += e.RestingPoly
	e.RestingSX = 0
	e.RestingPoly = 0
}

// SyncOrderConservation 根据 OrderStateMachine 的四项守恒快照同步 Resting / Vanished 占用，
// 并按增量 deltaNewFilledSXStake 将新确认成交额度无空窗转入 PendingHedge。
// 关键保证：
//   - OnOrderUpdate / OnCancelConfirmed 传入 delta=0，绝不覆盖/清零正在对冲中的 PendingHedge；
//   - 同一订单连续多笔部分成交时 PendingHedge 累加而非覆盖；
//   - ConfirmedCancelled 部分释放一次，且后续重复同步/重启重放绝不重复释放或重新冻结。
func (l *ReservationLedger) SyncOrderConservation(orderID string, c OrderConservation, deltaNewFilledSXStake float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.byOrderID[orderID]
	if e == nil {
		return
	}
	if deltaNewFilledSXStake < 0 {
		deltaNewFilledSXStake = 0
	}
	e.RestingSX = c.RestingStakeUSDC
	e.RestingPoly = c.RestingStakeUSDC * e.PolyRate

	e.VanishedOrCancelSX = c.VanishedStakeUSDC
	e.VanishedOrCancelPoly = c.VanishedStakeUSDC * e.PolyRate

	if deltaNewFilledSXStake > 0 {
		e.PendingHedgeSX += deltaNewFilledSXStake
		e.PendingHedgePoly = e.PendingHedgeSX * e.PolyRate
	}

	l.cleanupIfEmptyLocked(e)
}

// RecordSettledHedge 对冲确认完成后，从 PendingHedge 释放对应预留并计入已成交敞口。
func (l *ReservationLedger) RecordSettledHedge(orderID, mapKey string, settledSXStake, actualCombinedCostUSDC float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.byOrderID[orderID]; e != nil {
		e.PendingHedgeSX = math.Max(0, e.PendingHedgeSX-settledSXStake)
		e.PendingHedgePoly = e.PendingHedgeSX * e.PolyRate
		l.cleanupIfEmptyLocked(e)
	}
	if actualCombinedCostUSDC > 0 {
		l.settledMarketExpUSDC[mapKey] += actualCombinedCostUSDC
		l.settledTotalExpUSDC += actualCombinedCostUSDC
	}
}

// TryConsumeEmergencyPolyBuffer 从禁止普通挂单占用的 15% 应急缓冲中原子申请增量资金（用于碎单凑 $1.01 或二枪止损补腿）。
func (l *ReservationLedger) TryConsumeEmergencyPolyBuffer(extraPolyUSDC float64) bool {
	if extraPolyUSDC <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	snap := l.snapshotLocked()
	if extraPolyUSDC > snap.EmergencyBufferPoly+1e-9 {
		return false
	}
	l.extraPolyBufferUsed += extraPolyUSDC
	return true
}

// ReleaseEmergencyPolyBuffer 释放已结算或未成交的应急缓冲占用。
func (l *ReservationLedger) ReleaseEmergencyPolyBuffer(amount float64) {
	if amount <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.extraPolyBufferUsed = math.Max(0, l.extraPolyBufferUsed-amount)
}

// Snapshot 返回完整可审计资金占用快照。
func (l *ReservationLedger) Snapshot() LedgerSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.snapshotLocked()
}

func (l *ReservationLedger) snapshotLocked() LedgerSnapshot {
	var s LedgerSnapshot
	s.SXWalletUSDC = l.sxWalletUSDC
	s.PolyWalletUSDC = l.polyWalletUSDC
	s.SettledTotalExposure = l.settledTotalExpUSDC

	seen := make(map[*ReservationEntry]struct{})
	addEntry := func(e *ReservationEntry) {
		if e == nil {
			return
		}
		if _, ok := seen[e]; ok {
			return
		}
		seen[e] = struct{}{}
		s.PendingPlaceSX += e.PendingPlaceSX
		s.PendingPlacePoly += e.PendingPlacePoly
		s.RestingSX += e.RestingSX
		s.RestingPoly += e.RestingPoly
		s.VanishedOrCancelSX += e.VanishedOrCancelSX
		s.VanishedOrCancelPoly += e.VanishedOrCancelPoly
		s.PendingHedgeSX += e.PendingHedgeSX
		s.PendingHedgePoly += e.PendingHedgePoly
	}
	for _, e := range l.bySlot {
		addEntry(e)
	}
	for _, e := range l.byOrderID {
		addEntry(e)
	}

	s.TotalSXReservedUSDC = s.PendingPlaceSX + s.RestingSX + s.VanishedOrCancelSX + s.PendingHedgeSX
	s.RawPolyReservedUSDC = s.PendingPlacePoly + s.RestingPoly + s.VanishedOrCancelPoly + s.PendingHedgePoly + l.extraPolyBufferUsed
	// 仅 RestingPoly 可按 restingLeverage 折算（leverage=1.0 时恒 1:1）；PendingPlace / Vanished / PendingHedge 恒 100% 实扣。
	s.EffPolyReservedUSDC = s.PendingPlacePoly + s.RestingPoly/l.restingLeverage + s.VanishedOrCancelPoly + s.PendingHedgePoly + l.extraPolyBufferUsed
	s.ReservedTotalExposure = s.TotalSXReservedUSDC + (s.PendingPlacePoly + s.RestingPoly + s.VanishedOrCancelPoly + s.PendingHedgePoly)
	s.NormalFreeSXUSDC = ComputeFreeCash(l.sxWalletUSDC, s.TotalSXReservedUSDC, l.safetyRatio)
	s.NormalFreePolyUSDC = ComputeFreeCash(l.polyWalletUSDC, s.EffPolyReservedUSDC, l.safetyRatio)
	s.EmergencyBufferPoly = math.Max(0, l.polyWalletUSDC-s.RawPolyReservedUSDC)
	return s
}

func (l *ReservationLedger) reservedMarketExposureLocked(mapKey string) float64 {
	seen := make(map[*ReservationEntry]struct{})
	sum := 0.0
	add := func(e *ReservationEntry) {
		if e == nil || e.MapKey != mapKey {
			return
		}
		if _, ok := seen[e]; ok {
			return
		}
		seen[e] = struct{}{}
		sum += e.PendingPlaceSX + e.PendingPlacePoly +
			e.RestingSX + e.RestingPoly +
			e.VanishedOrCancelSX + e.VanishedOrCancelPoly +
			e.PendingHedgeSX + e.PendingHedgePoly
	}
	for _, e := range l.bySlot {
		add(e)
	}
	for _, e := range l.byOrderID {
		add(e)
	}
	return sum
}

func (l *ReservationLedger) cleanupIfEmptyLocked(e *ReservationEntry) {
	if e == nil {
		return
	}
	rem := e.PendingPlaceSX + e.PendingPlacePoly +
		e.RestingSX + e.RestingPoly +
		e.VanishedOrCancelSX + e.VanishedOrCancelPoly +
		e.PendingHedgeSX + e.PendingHedgePoly
	if rem > 1e-9 {
		return
	}
	if cur := l.bySlot[e.SlotKey]; cur == e {
		delete(l.bySlot, e.SlotKey)
	}
	if e.OrderID != "" {
		if cur := l.byOrderID[e.OrderID]; cur == e {
			delete(l.byOrderID, e.OrderID)
		}
	}
}
