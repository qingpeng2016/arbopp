package makerarb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	cryptoPredictionEnum "github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
)

// PolyHedgeClient Polymarket 对冲发单抽象接口（便于单测 mock）。
type PolyHedgeClient interface {
	PlaceBuyFAK(ctx context.Context, acc httpentity.PolymarketAccount, tokenID string, limitPrice, shares float64, negRisk bool) (orderID string, filledShares float64, avgPrice float64, err error)
}

// realPolyHedgeClient 基于 httprepo.PolymarketRepo 的实盘对冲实现。
type realPolyHedgeClient struct {
	repo httprepo.PolymarketRepo
}

func NewRealPolyHedgeClient(repo httprepo.PolymarketRepo) PolyHedgeClient {
	if repo == nil {
		return nil
	}
	return &realPolyHedgeClient{repo: repo}
}

func alignPolyBuyPrice(p float64) float64 {
	// Polymarket 标准最小变动价位 0.01，买单向上取整确保能吃进卖盘同时避免 breaks minimum tick size。
	aligned := math.Ceil((p-1e-12)*100.0) / 100.0
	if aligned > 0.99 {
		aligned = 0.99
	}
	if aligned < 0.01 {
		aligned = 0.01
	}
	return aligned
}

func alignPolySize(shares float64) float64 {
	// Polymarket 限价单 size 保留 2 位小数（与 signOrder 截断精度对齐）。
	return math.Round(shares*100.0) / 100.0
}

func extractPolyOrderIDFromErr(msg string) string {
	i := strings.IndexByte(msg, '{')
	if i < 0 {
		return ""
	}
	var payload struct {
		OrderID string `json:"orderID"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal([]byte(msg[i:]), &payload); err != nil {
		return ""
	}
	if s := strings.TrimSpace(payload.OrderID); s != "" {
		return s
	}
	return strings.TrimSpace(payload.ID)
}

func (c *realPolyHedgeClient) PlaceBuyFAK(
	ctx context.Context,
	acc httpentity.PolymarketAccount,
	tokenID string,
	limitPrice, shares float64,
	negRisk bool,
) (string, float64, float64, error) {
	if c == nil || c.repo == nil {
		return "", 0, 0, fmt.Errorf("poly hedge client is nil")
	}
	alignedPx := alignPolyBuyPrice(limitPrice)
	alignedSz := alignPolySize(shares)
	if alignedSz <= 0 {
		return "", 0, 0, fmt.Errorf("poly hedge invalid shares %.6f", shares)
	}
	req := httpentity.PlaceOrderReq{
		TokenID:    strings.TrimSpace(tokenID),
		Side:       cryptoPredictionEnum.OrderSideBuy,
		OrderType:  cryptoPredictionEnum.PolymarketOrderTypeFAK,
		IsMarket:   false,
		NegRisk:    negRisk,
		LimitPrice: strconv.FormatFloat(alignedPx, 'f', 2, 64),
		LimitSize:  strconv.FormatFloat(alignedSz, 'f', 2, 64),
	}
	callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	resp, err := c.repo.PlaceOrder(callCtx, req, acc)
	if err != nil || resp == nil {
		if err == nil {
			err = fmt.Errorf("poly empty order response")
		}
		// FAK 返回 400 时响应体可能仍附带 orderID，尝试回查一次防止漏计真实成交。
		if oid := extractPolyOrderIDFromErr(err.Error()); oid != "" {
			if detail, err2 := c.repo.GetOrderById(callCtx, httpentity.GetOrderReq{OrderID: oid}, acc); err2 == nil && detail != nil {
				if m, perr := strconv.ParseFloat(strings.TrimSpace(detail.Order.SizeMatched), 64); perr == nil && m > 0 {
					avgPx := alignedPx
					if px, perr2 := strconv.ParseFloat(strings.TrimSpace(detail.Order.Price), 64); perr2 == nil && px > 0 && px < 1 {
						avgPx = px
					}
					return oid, m, avgPx, nil
				}
			}
			return oid, 0, alignedPx, err
		}
		return "", 0, 0, err
	}
	oid := strings.TrimSpace(resp.OrderID)
	filled := 0.0
	avgPx := alignedPx
	status := strings.ToLower(strings.TrimSpace(string(resp.Status)))
	// P0-1: 绝不把 matched/filled 直接等同于请求量 alignedSz（FAK 部分成交也会返回 matched），
	// 必须以 GetOrderById 回查确认的 SizeMatched 以及 GetTrades 真实成交均价为准。
	if oid != "" {
		filled, avgPx, status = c.readPolyFill(callCtx, acc, oid, req.TokenID, filled, avgPx, status)
	}
	if filled <= 0 && oid != "" && !polyStatusTerminalZero(status) {
		filled, avgPx, status = c.pollPolyFAKFill(callCtx, acc, oid, req.TokenID, avgPx, status)
	}
	if oid != "" && !polyStatusTerminalZero(status) && status != "filled" && status != "matched" {
		// 滚球 FAK 会先回 delayed，马上查单是空的。这时再下一张全额单，两张都会成交。
		return oid, filled, avgPx, errPolyFAKUnconfirmed
	}
	return oid, filled, avgPx, nil
}

// errPolyFAKUnconfirmed 第一张单还在 delayed，成交未知。调用方不能再发第二张全额单。
var errPolyFAKUnconfirmed = errors.New("poly_fak_delayed_unconfirmed")

const polyFAKConfirmWait = 4 * time.Second

func polyStatusTerminalZero(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "unmatched", "canceled", "cancelled", "expired", "failed":
		return true
	default:
		return false
	}
}

func (c *realPolyHedgeClient) readPolyFill(ctx context.Context, acc httpentity.PolymarketAccount, oid, tokenID string, filled, avgPx float64, status string) (float64, float64, string) {
	detail, err := c.repo.GetOrderById(ctx, httpentity.GetOrderReq{OrderID: oid}, acc)
	if err != nil || detail == nil {
		return filled, avgPx, status
	}
	if m, perr := strconv.ParseFloat(strings.TrimSpace(detail.Order.SizeMatched), 64); perr == nil && m >= 0 {
		filled = m
	}
	if st := strings.ToLower(strings.TrimSpace(string(detail.Order.Status))); st != "" {
		status = st
	}
	// 优先用 GetTrades 计算真实成交 VWAP，避免用订单限价 detail.Order.Price 虚算成本。
	if filled > 0 {
		if vwap := c.queryRealTradeVWAP(ctx, acc, oid, tokenID); vwap > 0 && vwap < 1 {
			avgPx = vwap
			return filled, avgPx, status
		}
	}
	if px, perr := strconv.ParseFloat(strings.TrimSpace(detail.Order.Price), 64); perr == nil && px > 0 && px < 1 {
		avgPx = px
	}
	return filled, avgPx, status
}

func (c *realPolyHedgeClient) queryRealTradeVWAP(ctx context.Context, acc httpentity.PolymarketAccount, oid, tokenID string) float64 {
	if c == nil || c.repo == nil || strings.TrimSpace(oid) == "" {
		return 0
	}
	trResp, err := c.repo.GetTrades(ctx, httpentity.GetTradesReq{TokenID: tokenID, Limit: 100}, acc)
	if err != nil || trResp == nil || len(trResp.Trades) == 0 {
		return 0
	}
	var notional, qty float64
	for _, tr := range trResp.Trades {
		if !strings.EqualFold(strings.TrimSpace(tr.TakerOrderID), strings.TrimSpace(oid)) {
			continue
		}
		sz, err1 := strconv.ParseFloat(strings.TrimSpace(tr.Size), 64)
		px, err2 := strconv.ParseFloat(strings.TrimSpace(tr.Price), 64)
		if err1 == nil && err2 == nil && sz > 0 && px > 0 && px < 1 {
			notional += sz * px
			qty += sz
		}
	}
	if qty <= 0 {
		return 0
	}
	vwap := notional / qty
	if vwap <= 0 || vwap >= 1 || math.IsNaN(vwap) || math.IsInf(vwap, 0) {
		return 0
	}
	return vwap
}

func (c *realPolyHedgeClient) pollPolyFAKFill(ctx context.Context, acc httpentity.PolymarketAccount, oid, tokenID string, avgPx float64, status string) (float64, float64, string) {
	filled := 0.0
	deadline := time.Now().Add(polyFAKConfirmWait)
	if dl, ok := ctx.Deadline(); ok && dl.Add(-200*time.Millisecond).Before(deadline) {
		deadline = dl.Add(-200 * time.Millisecond)
	}
	for time.Now().Before(deadline) {
		timer := time.NewTimer(300 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return filled, avgPx, status
		case <-timer.C:
		}
		filled, avgPx, status = c.readPolyFill(ctx, acc, oid, tokenID, filled, avgPx, status)
		if filled > 0 && (status == "filled" || status == "matched" || polyStatusTerminalZero(status)) {
			return filled, avgPx, status
		}
		if polyStatusTerminalZero(status) {
			return filled, avgPx, status
		}
	}
	return filled, avgPx, status
}

// OrderRecorder 落库 orders 表抽象接口（便于单测校验写入字段）。
type OrderRecorder interface {
	RecordOrders(ctx context.Context, rows []*persistententity.ArbBinaryOrder) error
}

// ProfitRecorder 可选：同一笔套利再写一行利润（含亏损与理论最大）。
type ProfitRecorder interface {
	RecordProfit(ctx context.Context, row *persistententity.MakerArbProfit) error
}

type dbOrderRecorder struct {
	repo persistentrepo.ArbBinaryOrderRepo
}

func NewDBOrderRecorder(repo persistentrepo.ArbBinaryOrderRepo) OrderRecorder {
	if repo == nil {
		return nil
	}
	return &dbOrderRecorder{repo: repo}
}

func (r *dbOrderRecorder) RecordOrders(ctx context.Context, rows []*persistententity.ArbBinaryOrder) error {
	if r == nil || r.repo == nil || len(rows) == 0 {
		return nil
	}
	return r.repo.BatchCreate(ctx, nil, rows)
}

// PolyHedgeShot 记录单枪 Polymarket FAK 对冲的独立订单号与真实成交明细（供多枪及 3 腿落库精确核对）。
type PolyHedgeShot struct {
	OrderID       string
	ConditionID   string // 可选：多腿对冲时该腿对应的 Polymarket condition_id
	TokenID       string // 可选：多腿对冲时该腿对应的 token_id
	Side          string // 可选：多腿对冲时该腿的 YES / NO
	LimitPrice    float64 // 本枪委托限价（即便 NO_FILL 也保留，避免落库 price=0）
	RequestShares float64
	FilledShares  float64
	AvgPrice      float64
	FeeUSDC       float64
	ErrMsg        string
}

// HedgeOutcome 单笔 SX Maker 成交触发 Polymarket 对冲后的完整结果。
type HedgeOutcome struct {
	FillID          string
	MapKey          string
	StrategyType    string // 本笔套利对应的策略常量（如 BINARY_YES_NO / HANDICAP_HALF_YES_NO / ONE_X2_* 等）
	SimOrder        bool
	Duplicate       bool
	FullyHedged     bool
	PartiallyHedged bool
	Failed          bool
	DustPooled      bool            // 分支 2：极小本金碎单暂存受控碎单池（绝不触发全局熔断）
	HaltedDirection bool            // 分支 3：无法凑单且高裸露，须立即停挂该方向并告警
	SXShares        float64
	SXStakeUSDC     float64
	SXAvgPrice      float64
	PolyTokenID     string
	PolyOrderID     string
	PolyOrderIDs    []string        // 每枪独立保留的 Poly 订单号
	PolyShots       []PolyHedgeShot // 每枪/每腿独立成交明细（>1 条时逐行写入 orders 表）
	PolyLegShares   []float64       // 3 腿合成套利时两条 Poly 腿各自成交份额
	PolyShares      float64
	PolyLimitPrice  float64 // 单枪委托限价（回退用，NO_FILL 时仍记录挂单价）
	PolyAvgPrice    float64
	PolyFeeUSDC     float64
	TotalCostUSDC   float64
	LockedPnLUSDC   float64
	ErrMsg          string
}

// Hedger 负责幂等去重、Polymarket FAK 对冲（含一次追价兜底强平）以及落库记账。
type Hedger struct {
	poly         PolyHedgeClient
	recorder     OrderRecorder
	node         string
	seq          atomic.Int64
	simDelayWait func(ctx context.Context, d time.Duration) // 仅模拟盘使用：滚球延迟等待（nil 时走真实 time.NewTimer）

	mu                  sync.Mutex
	processedFill       map[string]time.Time
	hedgedSharesByOrder map[string]float64 // orderID → 已触发对冲的 SX 份额（防止对账补偿与 WS 推送双重对冲）
	onLiveFill          func(ctx context.Context)
	tracker             *dynamicsizing.HedgeTracker
	feeCache            *PolyFeeCache
	emergencyBufFn      func() float64
	consumeEmergencyFn  func(float64) bool
	releaseEmergencyFn  func(float64)
}

// SetFeeCache 注入按 token 缓存的 Polymarket /fee-rate 真实费率表。
func (h *Hedger) SetFeeCache(cache *PolyFeeCache) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.feeCache = cache
	h.mu.Unlock()
}

func (h *Hedger) effectivePolyFeeCoef(tokenID string, fallback float64, now time.Time) float64 {
	if h == nil {
		return fallback
	}
	h.mu.Lock()
	c := h.feeCache
	h.mu.Unlock()
	if c == nil {
		return fallback
	}
	return c.EffectiveCoef(tokenID, fallback, now)
}

// SetDynamicTracker 注入动态份额子模块的强持久化净缺口/碎单追踪器及应急缓冲回调。
func (h *Hedger) SetDynamicTracker(
	tracker *dynamicsizing.HedgeTracker,
	emergencyBufFn func() float64,
	consumeEmergencyFn func(float64) bool,
	releaseEmergencyFn func(float64),
) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.tracker = tracker
	h.emergencyBufFn = emergencyBufFn
	h.consumeEmergencyFn = consumeEmergencyFn
	h.releaseEmergencyFn = releaseEmergencyFn
	h.mu.Unlock()
}

// SetSimDelayWait 仅模拟盘单测使用：注入自定义滚球延迟等待函数（实盘完全不会调用）。
func (h *Hedger) SetSimDelayWait(fn func(ctx context.Context, d time.Duration)) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.simDelayWait = fn
	h.mu.Unlock()
}

func (h *Hedger) waitSimDelay(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	h.mu.Lock()
	fn := h.simDelayWait
	h.mu.Unlock()
	if fn != nil {
		fn(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func NewHedger(poly PolyHedgeClient, recorder OrderRecorder) *Hedger {
	node := strings.TrimSpace(conf.GetRunNode())
	if node == "" {
		node = "ALL"
	}
	return &Hedger{
		poly:                poly,
		recorder:            recorder,
		node:                node,
		processedFill:       make(map[string]time.Time),
		hedgedSharesByOrder: make(map[string]float64),
	}
}

// SetLiveFillHook 在实盘去重通过后、发出 Polymarket 对冲之前调用一次。
// 用来立刻累加 max_order_count，达限就停策略并撤掉其余 SX 挂单，而不是等对冲 HTTP 结束。
func (h *Hedger) SetLiveFillHook(fn func(ctx context.Context)) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.onLiveFill = fn
	h.mu.Unlock()
}

func (h *Hedger) notifyLiveFill(ctx context.Context) {
	h.mu.Lock()
	fn := h.onLiveFill
	h.mu.Unlock()
	if fn != nil {
		fn(ctx)
	}
}

// HedgedSharesForOrder 返回该 SX 订单已触发过对冲的累计净份额（供对账补偿计算未对冲差额）。
func (h *Hedger) HedgedSharesForOrder(orderID string) float64 {
	if h == nil || strings.TrimSpace(orderID) == "" {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hedgedSharesByOrder[strings.TrimSpace(orderID)]
}

// HedgeFill 收到 SX Maker 成交后立刻去 Polymarket 对冲。
// getLatestPolyBook 允许二次强平追单时拿到最新盘口。
func (h *Hedger) HedgeFill(
	ctx context.Context,
	pair QuotePair,
	fill SXFillEvent,
	polyAcc httpentity.PolymarketAccount,
	polyAccOK bool,
	getLatestPolyBook func(tokenID string) (PolyBookSnapshot, bool),
	cfg Config,
	simMode bool,
	now time.Time,
) HedgeOutcome {
	out := HedgeOutcome{
		FillID:      fill.FillID,
		MapKey:      pair.MapKey,
		SimOrder:    simMode,
		SXShares:    fill.NetShares,
		SXStakeUSDC: fill.StakeUSDC,
		SXAvgPrice:  fill.AvgPrice,
	}

	// 1. 按 FillID 幂等去重（防止 MATCHED 与后续 LOCKED 重复触发对冲）
	h.mu.Lock()
	if _, seen := h.processedFill[fill.FillID]; seen {
		h.mu.Unlock()
		out.Duplicate = true
		return out
	}
	if len(h.processedFill) > 50000 {
		cutoff := now.Add(-6 * time.Hour)
		for k, ts := range h.processedFill {
			if ts.Before(cutoff) {
				delete(h.processedFill, k)
			}
		}
	}
	h.processedFill[fill.FillID] = now
	if oid := strings.TrimSpace(fill.OrderID); oid != "" && fill.NetShares > 0 {
		if len(h.hedgedSharesByOrder) > 50000 {
			h.hedgedSharesByOrder = make(map[string]float64)
		}
		h.hedgedSharesByOrder[oid] += fill.NetShares
	}
	h.mu.Unlock()
	if !simMode {
		h.notifyLiveFill(ctx)
	}

	if fill.NetShares <= 0 {
		out.Failed = true
		out.ErrMsg = "invalid_sx_net_shares"
		return out
	}

	route := fill.BoundRoute
	if len(route.Legs) == 0 {
		if routes := pair.RoutesForSide(fill.IsBettingOutcomeOne); len(routes) > 0 {
			route = routes[0]
		}
	}
	if len(route.Legs) == 2 {
		return h.hedgeFillMultiLeg(ctx, pair, fill, out, route, polyAcc, polyAccOK, getLatestPolyBook, cfg, simMode, now)
	}

	hedgeToken, polySide := pair.HedgeTokenForSide(fill.IsBettingOutcomeOne)
	polyCondID := pair.PolyConditionID
	polyNegRisk := pair.PolyNegRisk
	if len(route.Legs) == 1 {
		hedgeToken = route.Legs[0].TokenID
		polySide = route.Legs[0].Side
		if route.Legs[0].ConditionID != "" {
			polyCondID = route.Legs[0].ConditionID
		}
		polyNegRisk = route.Legs[0].NegRisk
		out.StrategyType = persistententity.NormalizeMakerArbStrategyType(route.StrategyType)
	} else {
		out.StrategyType = pair.EffectiveStrategyType()
	}
	pairForExec := pair
	pairForExec.PolyConditionID = polyCondID
	pairForExec.PolyNegRisk = polyNegRisk

	out.PolyTokenID = hedgeToken
	if hedgeToken == "" {
		out.Failed = true
		out.ErrMsg = "missing_poly_hedge_token"
		return out
	}

	snap, hasSnap := PolyBookSnapshot{}, false
	if getLatestPolyBook != nil {
		snap, hasSnap = getLatestPolyBook(hedgeToken)
	}
	baseAsk := snap.BestAsk
	if !hasSnap || !(baseAsk > 0 && baseAsk < 1) {
		// 盘口暂缺时按理论互补价兜底
		baseAsk = math.Max(0.01, math.Min(0.98, 1.0-fill.AvgPrice))
	}

	if cfg.DynamicSizing.Enabled {
		return h.hedgeFillDynamic(ctx, pairForExec, fill, out, hedgeToken, polySide, polyAcc, polyAccOK, getLatestPolyBook, snap, hasSnap, baseAsk, cfg, simMode, now)
	}
	feeCoef := h.effectivePolyFeeCoef(hedgeToken, cfg.PolyTakerFeeCoef, now)

	var polyOrderID string
	var totalPolyFilled float64
	var polyWeightedNotional float64
	var hedgeErr error

	if simMode {
		// 仅模拟盘生效（绝不影响实盘）：
		// 1. 滚球盘按 PolyDelaySec 真实等待后再读最新 Poly 盘口，复现“刚成交瞬间遇盘口剧变/滑点”（场景 5）；
		// 2. 按首次 FAK 限价（baseAsk + HedgeMaxSlippage）与实时卖一深度校验吃单量；
		// 3. 若首次未吃满或跳穿限价，按最新盘口模拟二次追单强平（可能产生真实亏损止损或深度抽干失败）。
		polyOrderID = "sim_poly_" + strconv.FormatInt(now.UnixNano(), 36)
		simDelay := time.Duration(0)
		if pair.IsLive(now) && pair.PolyDelaySec > 0 {
			simDelay = time.Duration(pair.PolyDelaySec) * time.Second
		}
		if simDelay > 0 {
			h.waitSimDelay(ctx, simDelay)
		}

		snap1, ok1 := snap, hasSnap
		if getLatestPolyBook != nil {
			if latest, ok := getLatestPolyBook(hedgeToken); ok {
				snap1, ok1 = latest, true
			}
		}
		limit1 := math.Min(0.99, baseAsk+cfg.HedgeMaxSlippage)
		out.PolyLimitPrice = limit1
		if ok1 && snap1.BestAsk > 0 && snap1.BestAsk < 1 {
			if snap1.BestAsk <= limit1+1e-9 {
				f1 := fill.NetShares
				if snap1.BestAskSz > 0 && snap1.BestAskSz < f1 {
					f1 = snap1.BestAskSz
				}
				if f1 > 0 {
					totalPolyFilled += f1
					polyWeightedNotional += f1 * snap1.BestAsk
				}
			} else {
				hedgeErr = fmt.Errorf("sim_fak1_slipped_ask_%.4f_gt_limit_%.4f", snap1.BestAsk, limit1)
			}
		} else {
			// 无实时盘口快照时（如纯内存离线回放）沿用 baseAsk 兜底
			totalPolyFilled = fill.NetShares
			polyWeightedNotional = fill.NetShares * baseAsk
		}

		// 若首次未吃满（缺口 > 1%），模拟二次追单强平（场景 5）
		remain := fill.NetShares - totalPolyFilled
		if remain > fill.NetShares*0.01 && remain >= 0.5 && getLatestPolyBook != nil {
			if simDelay > 0 {
				chaseDelay := simDelay
				if chaseDelay > time.Second {
					chaseDelay = time.Second
				}
				h.waitSimDelay(ctx, chaseDelay)
			}
			if snap2, ok2 := getLatestPolyBook(hedgeToken); ok2 && snap2.BestAsk > 0 && snap2.BestAsk < 1 {
				// 二次强平按最新卖一 + 1.5 倍滑点上限追单；若卖一深度明确为 0 且此前已吃穿则视为深度枯竭
				avail := remain
				if snap2.BestAskSz > 0 && snap2.BestAskSz < avail {
					avail = snap2.BestAskSz
				}
				if avail > 0 {
					totalPolyFilled += avail
					polyWeightedNotional += avail * snap2.BestAsk
					if totalPolyFilled >= fill.NetShares*0.99 {
						hedgeErr = nil
					}
				}
			} else if hedgeErr == nil {
				hedgeErr = fmt.Errorf("sim_chase_poly_book_empty")
			}
		}
	} else {
		if h.poly == nil || !polyAccOK {
			hedgeErr = fmt.Errorf("poly hedge credentials or client missing")
		} else {
			// 第 1 次尝试：当前卖一 + hedge_max_slippage
			limit1 := math.Min(0.99, baseAsk+cfg.HedgeMaxSlippage)
			out.PolyLimitPrice = limit1
			oid1, f1, px1, err1 := h.poly.PlaceBuyFAK(ctx, polyAcc, hedgeToken, limit1, fill.NetShares, pairForExec.PolyNegRisk)
			polyOrderID = oid1
			if f1 > 0 {
				totalPolyFilled += f1
				polyWeightedNotional += f1 * px1
			}
			hedgeErr = err1

			// delayed 还没确认成交时不能再发一张全额单，否则两张都会吃到。
			remain := fill.NetShares - totalPolyFilled
			if !errors.Is(err1, errPolyFAKUnconfirmed) && remain > fill.NetShares*0.01 && remain >= 0.5 {
				retryAsk := baseAsk
				if getLatestPolyBook != nil {
					if snap2, ok2 := getLatestPolyBook(hedgeToken); ok2 && snap2.BestAsk > 0 && snap2.BestAsk < 1 {
						retryAsk = snap2.BestAsk
					}
				}
				limit2 := math.Min(0.99, retryAsk+cfg.HedgeMaxSlippage*1.5)
				oid2, f2, px2, err2 := h.poly.PlaceBuyFAK(ctx, polyAcc, hedgeToken, limit2, remain, pairForExec.PolyNegRisk)
				if f2 > 0 && f1 <= 0 && oid2 != "" {
					polyOrderID = oid2
				} else if polyOrderID == "" {
					polyOrderID = oid2
				}
				if f2 > 0 {
					totalPolyFilled += f2
					polyWeightedNotional += f2 * px2
				}
				if err2 != nil {
					hedgeErr = err2
				} else if totalPolyFilled >= fill.NetShares*0.99 {
					hedgeErr = nil
				}
			}
		}
	}

	if totalPolyFilled > 0 {
		out.PolyShares = totalPolyFilled
		out.PolyAvgPrice = polyWeightedNotional / totalPolyFilled
		out.PolyFeeUSDC = totalPolyFilled * PolyTakerFeePerShare(out.PolyAvgPrice, feeCoef)
	}
	out.PolyOrderID = polyOrderID

	matchedShares := math.Min(fill.NetShares, totalPolyFilled)
	out.TotalCostUSDC = fill.StakeUSDC + polyWeightedNotional + out.PolyFeeUSDC
	if totalPolyFilled >= fill.NetShares*0.99 {
		out.FullyHedged = true
		out.LockedPnLUSDC = matchedShares - out.TotalCostUSDC
	} else if totalPolyFilled > 0 {
		out.PartiallyHedged = true
		out.LockedPnLUSDC = matchedShares - out.TotalCostUSDC
		if hedgeErr != nil {
			out.ErrMsg = hedgeErr.Error()
		} else {
			out.ErrMsg = fmt.Sprintf("partial_hedge_%.4f_of_%.4f", totalPolyFilled, fill.NetShares)
		}
	} else {
		out.Failed = true
		if hedgeErr != nil {
			out.ErrMsg = hedgeErr.Error()
		} else {
			out.ErrMsg = "poly_hedge_zero_fill"
		}
	}

	bookAsk, bookAskSz := fill.SnapPolyAsk, fill.SnapPolyAskSz
	if hasSnap && snap.BestAsk > 0 {
		bookAsk, bookAskSz = snap.BestAsk, snap.BestAskSz
	}
	// 落库各条腿（strategy_mode='MAKER_ARB'，strategy_type 为具体必然事件策略常量）
	h.persistPairOrders(ctx, pairForExec, fill, out, polySide, simMode, cfg, bookAsk, bookAskSz, now)
	return out
}

func (h *Hedger) persistPairOrders(
	ctx context.Context,
	pair QuotePair,
	fill SXFillEvent,
	out HedgeOutcome,
	polySide string,
	simMode bool,
	cfg Config,
	polyAsk, polyAskSz float64,
	now time.Time,
) {
	if h.recorder == nil {
		return
	}
	isSim := 0
	if simMode {
		isSim = 1
	}
	seq := h.seq.Add(1)
	oppNo := "mk_" + strconv.FormatInt(now.UnixNano(), 36) + "_" + strconv.FormatInt(seq, 36)
	stratType := persistententity.NormalizeMakerArbStrategyType(out.StrategyType)
	if strings.TrimSpace(out.StrategyType) == "" {
		stratType = pair.EffectiveStrategyType()
	}
	sxSide := "NO"
	if fill.IsBettingOutcomeOne {
		sxSide = "YES"
	}
	polyStatus := "FILLED"
	if out.Failed {
		polyStatus = "NO_FILL"
	} else if out.PartiallyHedged {
		polyStatus = "PARTIAL"
	}

	sxRow := &persistententity.ArbBinaryOrder{
		StrategyType:            stratType,
		StrategyMode:            persistententity.StrategyModeMakerArb,
		ArbOppNo:                oppNo,
		MapKey:                  pair.MapKey,
		SideNo:                  1,
		Platform:                appcommon.PlatformSxbet,
		PlatformMarketOutcomeID: pair.SXMarketHash,
		TokenID:                 pair.SXMarketHash,
		ClientOrderID:           fill.ClientOrderID,
		PlatformOrderID:         fill.OrderID,
		Side:                    sxSide,
		Action:                  "BUY",
		Price:                   decimal.NewFromFloat(fill.AvgPrice),
		Qty:                     decimal.NewFromFloat(fill.NetShares),
		TradeQty:                decimal.NewFromFloat(fill.NetShares),
		TradePrice:              decimal.NewFromFloat(fill.AvgPrice),
		TradeAmount:             decimal.NewFromFloat(fill.StakeUSDC),
		Fee:                     decimal.NewFromFloat(fill.CeRefundFeeUSDC),
		Status:                  "FILLED",
		OrderTrigger:            persistententity.OrderTriggerLocal,
		IsSim:                   isSim,
		Node:                    h.node,
		SentAt:                  now,
	}
	rows := make([]*persistententity.ArbBinaryOrder, 0, 1+max(1, len(out.PolyShots)))
	rows = append(rows, sxRow)
	if len(out.PolyShots) > 1 {
		for idx, shot := range out.PolyShots {
			st := "FILLED"
			if shot.FilledShares <= 0 {
				st = "NO_FILL"
			} else if shot.RequestShares > 0 && shot.FilledShares+1e-6 < shot.RequestShares*0.99 {
				st = "PARTIAL"
			}
			condID := pair.PolyConditionID
			if strings.TrimSpace(shot.ConditionID) != "" {
				condID = shot.ConditionID
			}
			tokID := out.PolyTokenID
			if strings.TrimSpace(shot.TokenID) != "" {
				tokID = shot.TokenID
			}
			sideStr := polySide
			if strings.TrimSpace(shot.Side) != "" {
				sideStr = shot.Side
			}
			shotErr := strings.TrimSpace(shot.ErrMsg)
			if shotErr == "" && st != "FILLED" {
				shotErr = out.ErrMsg
			}
			orderPx := shot.LimitPrice
			if orderPx <= 0 {
				orderPx = shot.AvgPrice
			}
			rows = append(rows, &persistententity.ArbBinaryOrder{
				StrategyType:            stratType,
				StrategyMode:            persistententity.StrategyModeMakerArb,
				ArbOppNo:                oppNo,
				MapKey:                  pair.MapKey,
				SideNo:                  uint8(2 + idx),
				Platform:                appcommon.PlatformPolymarket,
				PlatformMarketOutcomeID: condID,
				TokenID:                 tokID,
				ClientOrderID:           fmt.Sprintf("mkh_%s_%s_%d", strconv.FormatInt(now.UnixNano(), 36), strconv.FormatInt(seq, 36), idx+1),
				PlatformOrderID:         shot.OrderID,
				Side:                    sideStr,
				Action:                  "BUY",
				Price:                   decimal.NewFromFloat(orderPx),
				Qty:                     decimal.NewFromFloat(shot.RequestShares),
				TradeQty:                decimal.NewFromFloat(shot.FilledShares),
				TradePrice:              decimal.NewFromFloat(shot.AvgPrice),
				TradeAmount:             decimal.NewFromFloat(shot.FilledShares * shot.AvgPrice),
				Fee:                     decimal.NewFromFloat(shot.FeeUSDC),
				Status:                  st,
				OrderTrigger:            persistententity.OrderTriggerLocal,
				IsSim:                   isSim,
				Node:                    h.node,
				ErrMsg:                  shotErr,
				SentAt:                  now,
			})
		}
	} else {
		orderPx := out.PolyLimitPrice
		shotErr := out.ErrMsg
		reqQty := fill.NetShares
		if len(out.PolyShots) == 1 {
			if out.PolyShots[0].LimitPrice > 0 {
				orderPx = out.PolyShots[0].LimitPrice
			}
			if out.PolyShots[0].RequestShares > 0 {
				reqQty = out.PolyShots[0].RequestShares
			}
			if strings.TrimSpace(out.PolyShots[0].ErrMsg) != "" {
				shotErr = out.PolyShots[0].ErrMsg
			}
		}
		if orderPx <= 0 {
			orderPx = out.PolyAvgPrice
		}
		polyRow := &persistententity.ArbBinaryOrder{
			StrategyType:            stratType,
			StrategyMode:            persistententity.StrategyModeMakerArb,
			ArbOppNo:                oppNo,
			MapKey:                  pair.MapKey,
			SideNo:                  2,
			Platform:                appcommon.PlatformPolymarket,
			PlatformMarketOutcomeID: pair.PolyConditionID,
			TokenID:                 out.PolyTokenID,
			ClientOrderID:           "mkh_" + strconv.FormatInt(now.UnixNano(), 36) + "_" + strconv.FormatInt(seq, 36),
			PlatformOrderID:         out.PolyOrderID,
			Side:                    polySide,
			Action:                  "BUY",
			Price:                   decimal.NewFromFloat(orderPx),
			Qty:                     decimal.NewFromFloat(reqQty),
			TradeQty:                decimal.NewFromFloat(out.PolyShares),
			TradePrice:              decimal.NewFromFloat(out.PolyAvgPrice),
			TradeAmount:             decimal.NewFromFloat(out.PolyShares * out.PolyAvgPrice),
			Fee:                     decimal.NewFromFloat(out.PolyFeeUSDC),
			Status:                  polyStatus,
			OrderTrigger:            persistententity.OrderTriggerLocal,
			IsSim:                   isSim,
			Node:                    h.node,
			ErrMsg:                  shotErr,
			SentAt:                  now,
		}
		rows = append(rows, polyRow)
	}
	_ = h.recorder.RecordOrders(ctx, rows)
	if pr, ok := h.recorder.(ProfitRecorder); ok {
		maxSharesRef := cfg.MaxQuoteShares
		if cfg.DynamicSizing.Enabled {
			maxSharesRef = cfg.EffectiveDynamicSizing().Stage(pair.IsLive(now)).MaxQuoteShares
		}
		_ = pr.RecordProfit(ctx, BuildMakerArbProfit(ProfitInput{
			ArbOppNo:       oppNo,
			StrategyType:   stratType,
			MapKey:         pair.MapKey,
			IsSim:          simMode,
			Node:           h.node,
			SXShares:       fill.NetShares,
			SXPrice:        fill.AvgPrice,
			SXStake:        fill.StakeUSDC,
			SXFee:          fill.CeRefundFeeUSDC,
			PolyShares:     out.PolyShares,
			PolyPrice:      out.PolyAvgPrice,
			PolyFee:        out.PolyFeeUSDC,
			PolyLegShares:  out.PolyLegShares,
			FullyHedged:    out.FullyHedged,
			Partial:        out.PartiallyHedged,
			Failed:         out.Failed,
			ErrMsg:         out.ErrMsg,
			PolyAsk:        polyAsk,
			PolyAskSz:      polyAskSz,
			PolyBid:        fill.SnapPolyBid,
			PolyBidSz:      fill.SnapPolyBidSz,
			SXAsk:          fill.SnapSXAsk,
			SXAskSz:        fill.SnapSXAskSz,
			MinQuoteShares: cfg.MinQuoteShares,
			MaxQuoteShares: maxSharesRef,
			FilledAt:       now,
			SettleAt:       pair.EventEndTime,
		}))
	}
}
