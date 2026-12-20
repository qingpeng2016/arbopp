package yesno

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// pendingDetect 锁忙时只保留最新一票，避免 25ms×N 重试风暴。
type pendingDetect struct {
	outcomeID uint
	platform  string
	start     time.Time
}

// Runner 跨所二元 YES+NO 策略（由 watch 在盘口更新时调用）。
// 仅 moneyline：同一命题 YES+NO；让分/大小球等不入组（与 onextwo 一致）。
// 每个 Watch 对应一个 map_key，orderMu 按场次互斥（试算+发单）；忙时合并 pending。
type Runner struct {
	w             *watchgroup.Watch
	outcomeGroups map[string]OutcomeGroup
	recent        watchgroup.RecentHits
	orderMu       sync.Mutex
	pending       atomic.Pointer[pendingDetect]
}

// Entry 绑定本组 watch，预建 OutcomeGroup 索引。
func Entry(w *watchgroup.Watch) *Runner {
	return &Runner{
		w:             w,
		recent:        make(watchgroup.RecentHits),
		outcomeGroups: buildOutcomeGroups(w),
	}
}

func buildOutcomeGroups(w *watchgroup.Watch) map[string]OutcomeGroup {
	groups := map[string]OutcomeGroup{}
	n := w.OutcomeCount()
	for i := 0; i < n; i++ {
		oc := w.OutcomeAt(i)
		if oc == nil || !outcomeIsMoneyline(oc) {
			continue
		}
		key := w.OutcomeGroupKeyAt(i)
		if key == "" {
			continue
		}
		group := groups[key]
		group.AddMarketOutcome(oc, i, w.OutcomeAt)
		groups[key] = group
	}

	// 这个地方就是outcome的映射关键了，取了outcome的name字符串匹配 队名称，或者平局的draw
	// Runner 里 buildOutcomeGroups 建出来的表
	/*outcomeGroups: map[string]OutcomeGroup{
	"v1|英超|epl-ars-sun-2026-11-21|arsenal": {
		byPlatform: map[string]int{
			"POLYMARKET": 0, // → Outcomes[0] 阿森纳赢
			"KALSHI":     3, // → Outcomes[3] 阿森纳赢
		},
		},
	"v1|英超|epl-ars-sun-2026-11-21|sunderland": {
		byPlatform: map[string]int{
			"POLYMARKET": 1,
			"KALSHI":     2,
		},
		},
	}
	*/
	return groups
}

func (r *Runner) OnBookUpdate(outcomeID uint, platform string, start time.Time) {
	idx, ok := r.outcomeIndex(outcomeID)
	if !ok {
		return
	}
	if oc := r.w.OutcomeAt(idx); oc == nil || !outcomeIsMoneyline(oc) {
		return
	}
	if r.w != nil && r.w.Ops.BacktestMode {
		r.grabOneBacktest(outcomeID)
		return
	}
	r.grabOne(outcomeID, platform, start)
}

func outcomeIsMoneyline(oc *persistententity.MarketOutcome) bool {
	if oc == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(oc.OutcomeType), "moneyline")
}

func (r *Runner) outcomeIndex(outcomeID uint) (int, bool) {
	return r.w.OutcomeIndex(outcomeID)
}

func (r *Runner) outcomeGroupKeyAt(outcomeIndex int) string {
	if outcomeIndex < 0 {
		return ""
	}
	return r.w.OutcomeGroupKeyAt(outcomeIndex)
}

// OutcomeGroupKeyForOutcomeID 同一 OutcomeGroup 去重触发用。
func (r *Runner) OutcomeGroupKeyForOutcomeID(outcomeID uint) string {
	idx, ok := r.outcomeIndex(outcomeID)
	if !ok {
		return ""
	}
	return r.outcomeGroupKeyAt(idx)
}

func (r *Runner) sideTop(outcomeIndex int) (Side, bool) {
	s, ok := r.execSide(outcomeIndex)
	return s.Side, ok
}

func (r *Runner) canTrade(platform string) bool {
	if r.w.Ops.CanTrade == nil {
		return false
	}
	return r.w.Ops.CanTrade(platform)
}

// blockingOpenOrders 该 map_key 仍有未终态单则阻塞新下单（只读内存，不查 DB）。
func (r *Runner) blockingOpenOrders(mapKey string) bool {
	return HasBlockingOpenOrders(&r.w.Ops, mapKey)
}

// SimOrdersEnabled 是否开启模拟盘（config_strategy_threshold.strategy_sim_orders_enabled）。
func SimOrdersEnabled(ops *watchgroup.Ops) bool {
	if ops == nil || ops.SimOrdersEnabled == nil {
		return false
	}
	return ops.SimOrdersEnabled()
}

// GlobalFireLockEnabled 全进程 Fire 串行（config_strategy_threshold.strategy_global_fire_lock_enabled）。
func GlobalFireLockEnabled(ops *watchgroup.Ops) bool {
	if ops == nil || ops.GlobalFireLockEnabled == nil {
		return false
	}
	return ops.GlobalFireLockEnabled()
}

// TryAcquireGlobalFire 开启配置时占全进程 Fire 锁；未开启恒 true。
func TryAcquireGlobalFire(ops *watchgroup.Ops) bool {
	if ops == nil || ops.TryAcquireGlobalFire == nil {
		return true
	}
	return ops.TryAcquireGlobalFire()
}

// ReleaseGlobalFire 与 TryAcquireGlobalFire 配对。
func ReleaseGlobalFire(ops *watchgroup.Ops) {
	if ops == nil || ops.ReleaseGlobalFire == nil {
		return
	}
	ops.ReleaseGlobalFire()
}

// TryReserveFireInterval 两次 Fire 最小间隔；未注入或未配置间隔时恒 true。
func TryReserveFireInterval(ops *watchgroup.Ops) bool {
	if ops == nil || ops.TryReserveFireInterval == nil {
		return true
	}
	return ops.TryReserveFireInterval()
}

// HasBlockingOpenOrders 共享给 1X2：map_key 未终态订单阻塞（Ops 内存缓存；模拟盘不阻塞）。
func HasBlockingOpenOrders(ops *watchgroup.Ops, mapKey string) bool {
	if ops == nil || ops.MapKeyHasOpenOrders == nil || strings.TrimSpace(mapKey) == "" {
		return false
	}
	return ops.MapKeyHasOpenOrders(mapKey)
}

// TryConsumeOrderSlot 实盘 Fire 前占坑；未注入回调时放行（回测等）。
func TryConsumeOrderSlot(ops *watchgroup.Ops) bool {
	if ops == nil || ops.TryConsumeOrderSlot == nil {
		return true
	}
	return ops.TryConsumeOrderSlot()
}

// TryAcquireMapKeyFire Fire 前占 map_key，避免并发 WS 重复下单。
func TryAcquireMapKeyFire(ops *watchgroup.Ops, mapKey string) bool {
	if ops == nil || ops.TryAcquireMapKeyFire == nil {
		return true
	}
	return ops.TryAcquireMapKeyFire(mapKey)
}

// ReleaseMapKeyFire 占 map_key 后未发单时释放。
func ReleaseMapKeyFire(ops *watchgroup.Ops, mapKey string) {
	if ops == nil || ops.ReleaseMapKeyFire == nil {
		return
	}
	ops.ReleaseMapKeyFire(mapKey)
}

// OrderCountSnapshot 已下单次数与内存上限。
func OrderCountSnapshot(ops *watchgroup.Ops) (placed, max int64) {
	if ops == nil || ops.OrderCountSnapshot == nil {
		return 0, 0
	}
	return ops.OrderCountSnapshot()
}

func (r *Runner) grabContext() context.Context {
	return r.w.Context()
}

// AmountLimitsFromOps 从 watch 上的配置回调组装金额规则。未注入的项保持 0。
func AmountLimitsFromOps(ops *watchgroup.Ops) AmountLimits {
	if ops == nil {
		return AmountLimits{}
	}
	var amt AmountLimits
	if ops.FBMinStake != nil {
		amt.FBMinStake = ops.FBMinStake()
	}
	if ops.MaxOrderAmount != nil {
		amt.MaxOrderAmount = ops.MaxOrderAmount()
	}
	return amt
}

func (r *Runner) limits() Limits {
	if r.w.Ops.StrategyParams == nil {
		return Limits{}
	}
	maxCost, maxOrderQty := r.w.Ops.StrategyParams()
	lim := Limits{MaxCost: maxCost, MaxOrderQty: maxOrderQty}
	if r.w.Ops.FillShareMismatchPct != nil {
		lim.FillShareMismatchPct = r.w.Ops.FillShareMismatchPct()
	}
	lim.AmountLimits = AmountLimitsFromOps(&r.w.Ops)
	return lim
}

func (r *Runner) execSide(outcomeIndex int) (ExecSide, bool) {
	if r.w.Store() == nil {
		return ExecSide{}, false
	}
	view, _ := r.w.StrategySnapshot()
	return QuoteExecSide(r.w, view, outcomeIndex)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type outcomeSender struct {
	r          *Runner
	send       watchgroup.LegSender
	notifyLegs bool
}

func (s outcomeSender) Send(side Side, buyYes bool, px, qty float64) (watchgroup.SendResult, error) {
	if s.send == nil {
		return watchgroup.SendResult{}, nil
	}
	res, err := s.send(side.Index, buyYes, px, qty, 0)
	if s.notifyLegs {
		s.notifyLegDone(side, buyYes, px, qty, res, err)
	}
	return res, err
}

func (s outcomeSender) notifyLegDone(side Side, buyYes bool, px, qty float64, res watchgroup.SendResult, err error) {
	if s.r == nil || s.r.w == nil {
		return
	}
	oc := s.r.w.OutcomeAt(side.Index)
	platform := ""
	match := ""
	if oc != nil {
		platform = strings.ToUpper(strings.TrimSpace(oc.Platform))
		match = strings.TrimSpace(deref(oc.MarketName))
	}
	dir := "NO"
	if buyYes {
		dir = "YES"
	}
	state := "未成交"
	title := "strategy_entry " + platform + " 下单完成："
	if res.Pending {
		title = "strategy_entry " + platform + " 下单结果："
		state = "待确认，本场暂停开仓"
		if res.PlatformOrderID == "" {
			state += "，无订单号需人工核对"
		}
	} else if err != nil {
		state = "失败"
	} else if res.Fill > 0 && res.Fill+1e-8 < qty {
		state = "部分成交"
	} else if res.Fill > 0 {
		state = "已成交"
	}
	fields := []notification.FieldPair{
		{Key: "map_key", Value: s.r.w.MapKey},
		{Key: "platform", Value: platform},
		{Key: "side", Value: dir},
		{Key: "state", Value: state},
		{Key: "price", Value: strconv.FormatFloat(px, 'f', -1, 64)},
		{Key: "qty", Value: strconv.FormatFloat(qty, 'f', -1, 64)},
		{Key: "fill", Value: strconv.FormatFloat(res.Fill, 'f', -1, 64)},
		{Key: "order_id", Value: res.PlatformOrderID},
	}
	if match != "" {
		fields = append(fields, notification.FieldPair{Key: "match", Value: match})
	}
	if err != nil {
		fields = append(fields, notification.FieldPair{Key: "err", Value: err.Error()})
	}
	_ = notification.GetGlobalNotificationManager().SendOrderAlert(context.Background(),
		title+state, fields)
}

func (s outcomeSender) LatestPolyAsk(tokenID string) (float64, error) {
	if s.r == nil || s.r.w == nil || s.r.w.Ops.LatestPolyAsk == nil {
		return 0, errors.New("latest polymarket ask provider unavailable")
	}
	return s.r.w.Ops.LatestPolyAsk(tokenID)
}

func (s outcomeSender) Flatten(side Side, boughtYes bool, mine, other float64) {
	if s.r.w.Ops.FlattenOnOutcome == nil {
		return
	}
	s.r.w.Ops.FlattenOnOutcome(side.Index, boughtYes, mine, other)
}

func (r *Runner) snapPickLegs(fp FilledPick) (watchgroup.LegPersistSnap, watchgroup.LegPersistSnap) {
	return fp.Yes.PersistQuote(fp.YesBuyYes, fp.Costs[0], fp.Sizes[0]),
		fp.No.PersistQuote(fp.NoBuyYes, fp.Costs[1], fp.Sizes[1])
}

func (r *Runner) grabPersist() PersistGrab {
	ops := &r.w.Ops
	pg := PersistGrab{
		ResolveFireOpportunity: ops.ResolveFireOpportunity,
		ScopeForOutcomeIDs:     r.w.ScopeForOutcomeIDs,
		OppRepo:                safeOppRepo(ops),
		OrderRepo:              safeOrderRepo(ops),
		YesLegInfo:             func(i int, buyYes bool) string { return r.w.YesLegInfoJSON(i, buyYes) },
		NoLegInfo:              func(i int, buyYes bool) string { return r.w.NoLegInfoJSON(i, buyYes) },
		OnOrdersWritten:        ops.NoteOpenOrdersWritten,
	}
	if ops.BacktestTaskID > 0 {
		pg.BacktestTaskID = ops.BacktestTaskID
		if ops.BacktestOppRepo != nil {
			pg.BacktestOppRepo = ops.BacktestOppRepo()
		}
		if ops.BacktestOrderRepo != nil {
			pg.BacktestOrderRepo = ops.BacktestOrderRepo()
		}
	}
	if ops.SnapshotNow != nil {
		pg.SnapshotAt = ops.SnapshotNow
	}
	if ops.SnapshotAtMs != nil {
		pg.SnapshotAtMs = ops.SnapshotAtMs
	}
	if ops.SimOrdersEnabled != nil {
		pg.SimOrders = ops.SimOrdersEnabled()
	}
	return pg
}

func safeOppRepo(ops *watchgroup.Ops) persistentrepo.ArbBinaryOpportunityRepo {
	if ops.OppRepo == nil {
		return nil
	}
	return ops.OppRepo()
}

func safeOrderRepo(ops *watchgroup.Ops) persistentrepo.ArbBinaryOrderRepo {
	if ops.OrderRepo == nil {
		return nil
	}
	return ops.OrderRepo()
}
