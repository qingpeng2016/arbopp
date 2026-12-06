package makerarb

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

const (
	defaultRuntimeSnapshotPath     = "maker_arb_runtime_snapshot.json"
	defaultRuntimeSnapshotInterval = 10 * time.Second
	minRuntimeSnapshotInterval     = 2 * time.Second
)

// WSStreamSnapshot 单路 WS 内存健康快照（纯原子读取，零锁零日志）。
type WSStreamSnapshot struct {
	Healthy     bool  `json:"healthy"`
	Connected   bool  `json:"connected"`
	RxCount     int64 `json:"rx_count"`
	LastRxAgeMs int64 `json:"last_rx_age_ms"`
}

// RuntimeWSSnapshot 三路 WS 与订阅状态。
type RuntimeWSSnapshot struct {
	PolyTokensSubscribed int              `json:"poly_tokens_subscribed"`
	SXMarketsSubscribed  int              `json:"sx_markets_subscribed"`
	PolyWS               WSStreamSnapshot `json:"poly_ws"`
	SXPublicWS           WSStreamSnapshot `json:"sx_public_ws"`
	SXPrivateWant        bool             `json:"sx_private_want"`
	SXPrivateWS          WSStreamSnapshot `json:"sx_private_ws"`
}

// RuntimeHealthCheck 单项自动一致性体检结果。
type RuntimeHealthCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // PASS / WARN / FAIL
	Detail string `json:"detail"`
}

// RuntimeKeyConfig 非敏感核心风控/策略阈值快照（绝不含任何密钥/地址/DSN）。
type RuntimeKeyConfig struct {
	Enabled             bool    `json:"enabled"`
	SimOrdersEnabled    bool    `json:"sim_orders_enabled"`
	DynamicSizing       bool    `json:"dynamic_sizing"`
	EnableHalfHandicap  bool    `json:"enable_half_handicap"`
	EnableHalfTotal     bool    `json:"enable_half_total"`
	EnableCrossMarket   bool    `json:"enable_cross_market"`
	PreTargetMargin     float64 `json:"pre_target_margin"`
	LiveTargetMargin    float64 `json:"live_target_margin"`
	MaxGroups           int     `json:"max_groups"`
	MaxPolyDelaySec     int     `json:"max_poly_delay_sec"`
	PolyTakerFeeCoef    float64 `json:"poly_taker_fee_coef"`
	SxMakerFeeRate      float64 `json:"sx_maker_fee_rate"`
	LiveMaxPolyDelaySec int     `json:"live_max_poly_delay_sec"`
	LiveMinPolyPrice    float64 `json:"live_min_poly_price"`
	LiveMaxPolyPrice    float64 `json:"live_max_poly_price"`
	LiveJumpWindowSec   int     `json:"live_jump_window_sec"`
	LiveJumpThreshold   float64 `json:"live_jump_threshold"`
	LiveJumpCooldownSec int     `json:"live_jump_cooldown_sec"`
	LiveEndGuardMinutes int     `json:"live_end_guard_minutes"`
}

// RuntimeSummary 进程级全览摘要。
type RuntimeSummary struct {
	Mode                 string           `json:"mode"`
	PairsCount           int              `json:"pairs_count"`
	MapKeysCount         int              `json:"map_keys_count"`
	LivePairsCount       int              `json:"live_pairs_count"`
	TotalSlots           int              `json:"total_slots"`
	ActiveQuotes         int              `json:"active_quotes"`
	ActivePre            int              `json:"active_pre"`
	ActiveLive           int              `json:"active_live"`
	ClampedQuotes        int              `json:"clamped_quotes"`
	MultiLevelQuotes     int              `json:"multi_level_quotes"`
	RealOrderCount       int64            `json:"real_order_count"`
	SimOrderCount        int64            `json:"sim_order_count"`
	TotalExposureUSDC    float64          `json:"total_exposure_usdc"`
	ConsecutiveHedgeFail int              `json:"consecutive_hedge_fail"`
	GlobalTripped        bool             `json:"global_tripped"`
	GlobalTripReason     string           `json:"global_trip_reason,omitempty"`
	HaltedTokensCount    int              `json:"halted_tokens_count"`
	CooldownMarketsCount int              `json:"cooldown_markets_count"`
	OrdersWritten        int64            `json:"orders_written"`
	OrdersDropped        int64            `json:"orders_dropped"`
	Config               RuntimeKeyConfig `json:"config"`
}

// StrategyMatrixRow 单个套利策略类型的监控/路由/挂单全景行。
type StrategyMatrixRow struct {
	StrategyType        string `json:"strategy_type"`
	MonitoredPairs      int    `json:"monitored_pairs"`
	RouteSlotsAvailable int    `json:"route_slots_available"`
	ActiveQuotes        int    `json:"active_quotes"`
	ActivePre           int    `json:"active_pre"`
	ActiveLive          int    `json:"active_live"`
}

// FeeCacheAuditSnapshot Polymarket /fee-rate 真实费率缓存覆盖率。
type FeeCacheAuditSnapshot struct {
	MonitoredTokens int `json:"monitored_tokens"`
	CachedTokens    int `json:"cached_tokens"`
	ZeroFeeTokens   int `json:"zero_fee_tokens"`
	PaidFeeTokens   int `json:"paid_fee_tokens"`
	FallbackTokens  int `json:"fallback_tokens"`
}

// LedgerAuditSnapshot 动态资金台账守恒审计快照。
type LedgerAuditSnapshot struct {
	Enabled              bool    `json:"enabled"`
	SXWalletUSDC         float64 `json:"sx_wallet_usdc"`
	PolyWalletUSDC       float64 `json:"poly_wallet_usdc"`
	PendingPlaceSX       float64 `json:"pending_place_sx"`
	PendingPlacePoly     float64 `json:"pending_place_poly"`
	RestingSX            float64 `json:"resting_sx"`
	RestingPoly          float64 `json:"resting_poly"`
	PendingHedgeSX       float64 `json:"pending_hedge_sx"`
	PendingHedgePoly     float64 `json:"pending_hedge_poly"`
	NormalFreeSXUSDC     float64 `json:"normal_free_sx_usdc"`
	NormalFreePolyUSDC   float64 `json:"normal_free_poly_usdc"`
	EmergencyBufferPoly  float64 `json:"emergency_buffer_poly"`
	ActiveQuoteStakeSum  float64 `json:"active_quote_stake_sum"`
	RestingVsActiveDiff  float64 `json:"resting_vs_active_diff"`
}

// SXBookView 内存中 SX 盘口顶层视图。
type SXBookView struct {
	YesAsk    float64 `json:"yes_ask"`
	YesAskSz  float64 `json:"yes_ask_sz"`
	NoAsk     float64 `json:"no_ask"`
	NoAskSz   float64 `json:"no_ask_sz"`
	AgeMs     int64   `json:"age_ms"`
}

// PolyTokenBookView 内存中 Poly token 盘口与真实费率视图。
type PolyTokenBookView struct {
	TokenID    string  `json:"token_id"`
	BestBid    float64 `json:"best_bid"`
	BestAsk    float64 `json:"best_ask"`
	AskSz      float64 `json:"ask_sz"`
	AskLevels  int     `json:"ask_levels"`
	FeeCoef    float64 `json:"fee_coef"`
	FeeBps     int     `json:"fee_bps"`
	FeeCached  bool    `json:"fee_cached"`
	AgeMs      int64   `json:"age_ms"`
}

// SlotRuntimeView 单个挂单槽位（YES 或 NO）实时状态。
type SlotRuntimeView struct {
	Active                 bool    `json:"active"`
	OrderID                string  `json:"order_id,omitempty"`
	Price                  float64 `json:"price,omitempty"`
	Shares                 float64 `json:"shares,omitempty"`
	StakeUSDC              float64 `json:"stake_usdc,omitempty"`
	BoundStrategy          string  `json:"bound_strategy,omitempty"`
	BoundPolyMaxSign       float64 `json:"bound_poly_max_sign,omitempty"`
	PolyHedgeAskSum        float64 `json:"poly_hedge_ask_sum,omitempty"`
	ImpliedCostPerShare    float64 `json:"implied_cost_per_share,omitempty"`
	PayoutPerShare         float64 `json:"payout_per_share,omitempty"`
	ExpectedROI            float64 `json:"expected_roi,omitempty"`
	SXAskGap               float64 `json:"sx_ask_gap,omitempty"`
	PostOnlyOK             bool    `json:"post_only_ok,omitempty"`
	ArbMathOK              bool    `json:"arb_math_ok,omitempty"`
	PostOnlyClamped        bool    `json:"post_only_clamped,omitempty"`
	UsedMultiLevel         bool    `json:"used_multi_level,omitempty"`
	PlacedAgeSec           float64 `json:"placed_age_sec,omitempty"`
	UnquotedReason         string  `json:"unquoted_reason,omitempty"`
}

// MarketRuntimeView 单个监控盘口（QuotePair）的全量内存状态视图。
type MarketRuntimeView struct {
	MapKey            string              `json:"map_key"`
	Category          string              `json:"category"`
	SubCategory       string              `json:"sub_category,omitempty"`
	MarketName        string              `json:"market_name"`
	OutcomeName       string              `json:"outcome_name"`
	IsLive            bool                `json:"is_live"`
	EventStartTime    string              `json:"event_start_time,omitempty"`
	EventEndTime      string              `json:"event_end_time,omitempty"`
	PolyDelaySec      int                 `json:"poly_delay_sec"`
	SXMarketHash      string              `json:"sx_market_hash"`
	PolyConditionID   string              `json:"poly_condition_id"`
	PolyYesTokenID    string              `json:"poly_yes_token_id"`
	PolyNoTokenID     string              `json:"poly_no_token_id"`
	PolyFlipped       bool                `json:"poly_flipped"`
	StrategyType      string              `json:"strategy_type"`
	YesRoutes         []string            `json:"yes_routes,omitempty"`
	NoRoutes          []string            `json:"no_routes,omitempty"`
	InCooldown        bool                `json:"in_cooldown,omitempty"`
	CooldownRemainSec float64             `json:"cooldown_remain_sec,omitempty"`
	SXBook            SXBookView          `json:"sx_book"`
	PolyBooks         []PolyTokenBookView `json:"poly_books"`
	YesSlot           SlotRuntimeView     `json:"yes_slot"`
	NoSlot            SlotRuntimeView     `json:"no_slot"`
}

// RuntimeSnapshot 定时原子落盘的全内存运行态快照（零热路径耗时）。
type RuntimeSnapshot struct {
	GeneratedAt     string                `json:"generated_at"`
	HealthChecks    []RuntimeHealthCheck  `json:"health_checks"`
	Summary         RuntimeSummary        `json:"summary"`
	WS              RuntimeWSSnapshot     `json:"ws"`
	Metrics         MetricsSnapshot       `json:"metrics"`
	FeeCache        FeeCacheAuditSnapshot `json:"fee_cache"`
	Ledger          LedgerAuditSnapshot   `json:"ledger"`
	StrategyMatrix  []StrategyMatrixRow   `json:"strategy_matrix"`
	UnquotedReasons map[string]int        `json:"unquoted_reasons"`
	Markets         []MarketRuntimeView   `json:"markets"`
}

func resolveRuntimeSnapshotPath() string {
	v := strings.TrimSpace(os.Getenv("MAKER_ARB_SNAPSHOT_FILE"))
	if strings.EqualFold(v, "off") || strings.EqualFold(v, "none") || strings.EqualFold(v, "false") {
		return ""
	}
	if v != "" {
		return v
	}
	return defaultRuntimeSnapshotPath
}

func resolveRuntimeSnapshotInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("MAKER_ARB_SNAPSHOT_INTERVAL_SEC"))
	if raw == "" {
		return defaultRuntimeSnapshotInterval
	}
	sec, err := strconv.Atoi(raw)
	if err != nil || sec <= 0 {
		return defaultRuntimeSnapshotInterval
	}
	d := time.Duration(sec) * time.Second
	if d < minRuntimeSnapshotInterval {
		return minRuntimeSnapshotInterval
	}
	return d
}

// CaptureRuntimeSnapshot 短持锁复制 Engine 内存态，释放锁后完成全部排序与 8 项一致性自检（零热路径阻塞）。
func (e *Engine) CaptureRuntimeSnapshot(now time.Time) RuntimeSnapshot {
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// ---- 阶段 1：短持锁浅拷贝纯内存状态 ----
	e.mu.Lock()
	cfg := e.cfg
	pairs := make([]QuotePair, 0, len(e.pairsByHash))
	for _, p := range e.pairsByHash {
		pairs = append(pairs, p)
	}
	sxBooks := make(map[string]sxTopBook, len(e.sxBooks))
	for h, b := range e.sxBooks {
		sxBooks[h] = b
	}
	polyBooks := make(map[string]PolyBookSnapshot, len(e.polyBooks))
	for tok, b := range e.polyBooks {
		polyBooks[tok] = b
	}
	activeQuotes := make(map[quoteSlotKey]ActiveQuote, len(e.activeQuotes))
	for k, q := range e.activeQuotes {
		if q != nil {
			activeQuotes[k] = *q
		}
	}
	lastReasons := make(map[quoteSlotKey]string, len(e.lastSlotReason))
	for k, v := range e.lastSlotReason {
		lastReasons[k] = v
	}
	cooldowns := make(map[string]time.Time, len(e.marketCooldownUntil))
	for k, t := range e.marketCooldownUntil {
		if t.After(now) {
			cooldowns[k] = t
		}
	}
	haltedCount := 0
	for _, v := range e.haltedTokens {
		if v {
			haltedCount++
		}
	}
	totalExposure := e.totalExposureUSDC
	consecFail := e.consecutiveHedgeFail
	tripped := e.globalTripped
	tripReason := e.globalTripReason
	feeCache := e.feeCache
	dynLedger := e.dynLedger
	e.mu.Unlock()

	realCnt := e.realOrderCount.Load()
	simCnt := e.simOrderCount.Load()

	// ---- 阶段 2：完全无锁组装视图与 8 项一致性审计 ----
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].MapKey != pairs[j].MapKey {
			return pairs[i].MapKey < pairs[j].MapKey
		}
		if pairs[i].EffectiveStrategyType() != pairs[j].EffectiveStrategyType() {
			return pairs[i].EffectiveStrategyType() < pairs[j].EffectiveStrategyType()
		}
		return pairs[i].SXMarketHash < pairs[j].SXMarketHash
	})

	mode := "实盘"
	if cfg.SimOrdersEnabled {
		mode = "模拟盘"
	}

	mapKeys := make(map[string]struct{}, len(pairs))
	monitoredTokens := make(map[string]struct{}, len(pairs)*2)

	// 初始化 8 大标准策略矩阵
	canonicalStrategies := []string{
		persistententity.StrategyTypeBinaryYesNo,
		persistententity.StrategyTypeHandicapHalfYesNo,
		persistententity.StrategyTypeTotalHalfYesNo,
		persistententity.StrategyTypeOneX2YesTriple,
		persistententity.StrategyTypeOneX2NoTriple,
		persistententity.StrategyTypeOneX2VsHalfSpread2Leg,
		persistententity.StrategyTypeOneX2VsHalfSpread3Leg,
		persistententity.StrategyTypeOneX2NoVsHalfSpread3Leg,
	}
	stratRows := make(map[string]*StrategyMatrixRow, len(canonicalStrategies))
	for _, st := range canonicalStrategies {
		stratRows[st] = &StrategyMatrixRow{StrategyType: st}
	}
	getStratRow := func(st string) *StrategyMatrixRow {
		if r, ok := stratRows[st]; ok {
			return r
		}
		r := &StrategyMatrixRow{StrategyType: st}
		stratRows[st] = r
		return r
	}

	unquotedReasons := make(map[string]int)
	markets := make([]MarketRuntimeView, 0, len(pairs))

	var livePairs, activePre, activeLive, clampedQuotes, multiLevelQuotes int
	var activeStakeSum float64
	var postOnlyViolations, arbMathViolations int
	var pairsWithFreshPoly, pairsWithFreshSX int
	staleThresholdMs := int64(cfg.PolyStaleDuration().Milliseconds())
	if staleThresholdMs <= 0 {
		staleThresholdMs = 30_000
	}

	for _, pair := range pairs {
		if mk := strings.TrimSpace(pair.MapKey); mk != "" {
			mapKeys[mk] = struct{}{}
		}
		isLive := pair.IsLive(now)
		if isLive {
			livePairs++
		}
		baseStrat := pair.EffectiveStrategyType()
		getStratRow(baseStrat).MonitoredPairs++

		// 统计每个槽位挂载了哪些策略路由
		yesRoutes := pair.RoutesForSide(true)
		noRoutes := pair.RoutesForSide(false)
		countRouteAvailability := func(routes []HedgeRoute) []string {
			seen := make(map[string]struct{}, len(routes))
			descs := make([]string, 0, len(routes))
			for _, r := range routes {
				st := r.StrategyType
				if st == "" {
					st = baseStrat
				}
				if _, ok := seen[st]; !ok {
					seen[st] = struct{}{}
					getStratRow(st).RouteSlotsAvailable++
				}
				descs = append(descs, formatRouteCompact(r))
			}
			return descs
		}
		yesRouteDescs := countRouteAvailability(yesRoutes)
		noRouteDescs := countRouteAvailability(noRoutes)

		// SX 盘口视图
		sxView := SXBookView{AgeMs: -1}
		if sb, ok := sxBooks[pair.SXMarketHash]; ok {
			sxView.YesAsk = round4(sb.BestYesAsk)
			sxView.YesAskSz = round4(sb.BestYesAskSz)
			sxView.NoAsk = round4(sb.BestNoAsk)
			sxView.NoAskSz = round4(sb.BestNoAskSz)
			if !sb.UpdatedAt.IsZero() {
				sxView.AgeMs = maxInt64(0, now.Sub(sb.UpdatedAt).Milliseconds())
				if sxView.AgeMs <= staleThresholdMs*4 {
					pairsWithFreshSX++
				}
			}
		}

		// Poly 盘口与费率视图
		allToks := pair.AllPolyTokens()
		polyViews := make([]PolyTokenBookView, 0, len(allToks))
		hasFreshPolyForPair := false
		for _, tok := range allToks {
			monitoredTokens[tok] = struct{}{}
			pv := PolyTokenBookView{
				TokenID: tok,
				AgeMs:   -1,
				FeeCoef: cfg.PolyTakerFeeCoef,
			}
			if feeCache != nil {
				if bps, ok := feeCache.Lookup(tok, now); ok {
					pv.FeeCached = true
					pv.FeeBps = bps
				}
				pv.FeeCoef = feeCache.EffectiveCoef(tok, cfg.PolyTakerFeeCoef, now)
			}
			if pb, ok := polyBooks[tok]; ok {
				pv.BestBid = round4(pb.BestBid)
				pv.BestAsk = round4(pb.BestAsk)
				pv.AskSz = round4(pb.BestAskSz)
				pv.AskLevels = len(pb.Asks)
				if !pb.UpdatedAt.IsZero() {
					pv.AgeMs = maxInt64(0, now.Sub(pb.UpdatedAt).Milliseconds())
					if pv.AgeMs <= staleThresholdMs {
						hasFreshPolyForPair = true
					}
				}
			}
			polyViews = append(polyViews, pv)
		}
		if hasFreshPolyForPair {
			pairsWithFreshPoly++
		}

		buildSlot := func(buyYes bool) SlotRuntimeView {
			slot := quoteSlotKey{MarketHash: pair.SXMarketHash, BuyYes: buyYes}
			q, ok := activeQuotes[slot]
			if !ok {
				reason := strings.TrimSpace(lastReasons[slot])
				if reason == "" {
					reason = "no_poly_tick"
				}
				unquotedReasons[reason]++
				return SlotRuntimeView{Active: false, UnquotedReason: reason}
			}

			if isLive {
				activeLive++
			} else {
				activePre++
			}
			if q.PostOnlyClamped {
				clampedQuotes++
			}
			if q.UsedMultiLevel {
				multiLevelQuotes++
			}
			activeStakeSum += q.StakeUSDC

			stName := q.BoundRoute.StrategyType
			if stName == "" {
				stName = baseStrat
			}
			sr := getStratRow(stName)
			sr.ActiveQuotes++
			if isLive {
				sr.ActiveLive++
			} else {
				sr.ActivePre++
			}

			// 实时复算 PostOnly 与套利数学不等式
			sxAsk := sxView.NoAsk
			if buyYes {
				sxAsk = sxView.YesAsk
			}
			sxGap := 0.0
			postOnlyOK := true
			if sxAsk > 0 && sxAsk < 1 {
				sxGap = round4(sxAsk - q.Price)
				if q.Price >= sxAsk-1e-9 {
					postOnlyOK = false
					postOnlyViolations++
				}
			}

			// 计算实时对冲 Poly 腿卖一与手续费
			payout := q.BoundRoute.EffectivePayout()
			if payout <= 0 {
				payout = 1.0
			}
			polyAskSum := 0.0
			polyFeePerShare := 0.0
			allLegsPriced := true
			legs := q.BoundRoute.Legs
			if len(legs) == 0 {
				tok, side := pair.HedgeTokenForSide(buyYes)
				if tok != "" {
					legs = []PolyHedgeLeg{{TokenID: tok, Side: side}}
				}
			}
			for _, leg := range legs {
				pb, hasPB := polyBooks[leg.TokenID]
				ask := pb.BestAsk
				if !hasPB || !(ask > 0 && ask < 1) {
					if len(legs) == 1 && q.PolyRefAsk > 0 && q.PolyRefAsk < 1 {
						ask = q.PolyRefAsk
					} else {
						allLegsPriced = false
						break
					}
				}
				coef := cfg.PolyTakerFeeCoef
				if feeCache != nil {
					coef = feeCache.EffectiveCoef(leg.TokenID, cfg.PolyTakerFeeCoef, now)
				}
				polyAskSum += ask
				polyFeePerShare += PolyTakerFeePerShare(ask, coef)
			}

			impliedCost := 0.0
			expectedROI := 0.0
			arbMathOK := true
			if allLegsPriced && len(legs) > 0 {
				sxCost := q.Price * (1.0 + cfg.SxMakerFeeRate)
				impliedCost = round4(sxCost + polyAskSum + polyFeePerShare)
				if impliedCost > 0 {
					expectedROI = round4((payout - impliedCost) / impliedCost)
				}
				if impliedCost >= payout-1e-9 {
					arbMathOK = false
					arbMathViolations++
				}
			}

			placedAgeSec := 0.0
			if !q.PlacedAt.IsZero() {
				placedAgeSec = math.Round(now.Sub(q.PlacedAt).Seconds()*10) / 10
			}

			return SlotRuntimeView{
				Active:              true,
				OrderID:             q.OrderID,
				Price:               round4(q.Price),
				Shares:              round4(q.Shares),
				StakeUSDC:           round4(q.StakeUSDC),
				BoundStrategy:       stName,
				BoundPolyMaxSign:    round4(q.PolyMaxSignPrice),
				PolyHedgeAskSum:     round4(polyAskSum),
				ImpliedCostPerShare: impliedCost,
				PayoutPerShare:      payout,
				ExpectedROI:         expectedROI,
				SXAskGap:            sxGap,
				PostOnlyOK:          postOnlyOK,
				ArbMathOK:           arbMathOK,
				PostOnlyClamped:     q.PostOnlyClamped,
				UsedMultiLevel:      q.UsedMultiLevel,
				PlacedAgeSec:        placedAgeSec,
			}
		}

		inCD := false
		cdRem := 0.0
		if until, ok := cooldowns[pair.MapKey]; ok && until.After(now) {
			inCD = true
			cdRem = math.Round(until.Sub(now).Seconds()*10) / 10
		}

		mv := MarketRuntimeView{
			MapKey:            pair.MapKey,
			Category:          pair.Category,
			SubCategory:       pair.SubCategory,
			MarketName:        pair.MarketName,
			OutcomeName:       pair.OutcomeName,
			IsLive:            isLive,
			PolyDelaySec:      pair.PolyDelaySec,
			SXMarketHash:      pair.SXMarketHash,
			PolyConditionID:   pair.PolyConditionID,
			PolyYesTokenID:    pair.PolyYesTokenID,
			PolyNoTokenID:     pair.PolyNoTokenID,
			PolyFlipped:       pair.PolyFlipped,
			StrategyType:      baseStrat,
			YesRoutes:         yesRouteDescs,
			NoRoutes:          noRouteDescs,
			InCooldown:        inCD,
			CooldownRemainSec: cdRem,
			SXBook:            sxView,
			PolyBooks:         polyViews,
			YesSlot:           buildSlot(true),
			NoSlot:            buildSlot(false),
		}
		if pair.HasEventStart {
			mv.EventStartTime = pair.EventStartTime.UTC().Format(time.RFC3339)
		}
		if pair.HasEventEnd {
			mv.EventEndTime = pair.EventEndTime.UTC().Format(time.RFC3339)
		}
		markets = append(markets, mv)
	}

	// 费率缓存覆盖率审计
	feeAudit := FeeCacheAuditSnapshot{MonitoredTokens: len(monitoredTokens)}
	for tok := range monitoredTokens {
		if feeCache != nil {
			if bps, ok := feeCache.Lookup(tok, now); ok {
				feeAudit.CachedTokens++
				if bps == 0 {
					feeAudit.ZeroFeeTokens++
				} else {
					feeAudit.PaidFeeTokens++
				}
				continue
			}
		}
		feeAudit.FallbackTokens++
	}

	// 动态台账守恒审计
	ledgerAudit := LedgerAuditSnapshot{
		Enabled:             cfg.DynamicSizing.Enabled && dynLedger != nil,
		ActiveQuoteStakeSum: round4(activeStakeSum),
	}
	if dynLedger != nil {
		ls := dynLedger.Snapshot()
		ledgerAudit.SXWalletUSDC = round4(ls.SXWalletUSDC)
		ledgerAudit.PolyWalletUSDC = round4(ls.PolyWalletUSDC)
		ledgerAudit.PendingPlaceSX = round4(ls.PendingPlaceSX)
		ledgerAudit.PendingPlacePoly = round4(ls.PendingPlacePoly)
		ledgerAudit.RestingSX = round4(ls.RestingSX)
		ledgerAudit.RestingPoly = round4(ls.RestingPoly)
		ledgerAudit.PendingHedgeSX = round4(ls.PendingHedgeSX)
		ledgerAudit.PendingHedgePoly = round4(ls.PendingHedgePoly)
		ledgerAudit.NormalFreeSXUSDC = round4(ls.NormalFreeSXUSDC)
		ledgerAudit.NormalFreePolyUSDC = round4(ls.NormalFreePolyUSDC)
		ledgerAudit.EmergencyBufferPoly = round4(ls.EmergencyBufferPoly)
		ledgerAudit.RestingVsActiveDiff = round4(ls.RestingSX - activeStakeSum)
	}

	// 策略矩阵排序输出
	matrix := make([]StrategyMatrixRow, 0, len(stratRows))
	for _, st := range canonicalStrategies {
		matrix = append(matrix, *stratRows[st])
	}
	for st, row := range stratRows {
		found := false
		for _, c := range canonicalStrategies {
			if c == st {
				found = true
				break
			}
		}
		if !found {
			matrix = append(matrix, *row)
		}
	}

	summary := RuntimeSummary{
		Mode:                 mode,
		PairsCount:           len(pairs),
		MapKeysCount:         len(mapKeys),
		LivePairsCount:       livePairs,
		TotalSlots:           len(pairs) * 2,
		ActiveQuotes:         activePre + activeLive,
		ActivePre:            activePre,
		ActiveLive:           activeLive,
		ClampedQuotes:        clampedQuotes,
		MultiLevelQuotes:     multiLevelQuotes,
		RealOrderCount:       realCnt,
		SimOrderCount:        simCnt,
		TotalExposureUSDC:    round4(totalExposure),
		ConsecutiveHedgeFail: consecFail,
		GlobalTripped:        tripped,
		GlobalTripReason:     tripReason,
		HaltedTokensCount:    haltedCount,
		CooldownMarketsCount: len(cooldowns),
		Config: RuntimeKeyConfig{
			Enabled:             cfg.Enabled,
			SimOrdersEnabled:    cfg.SimOrdersEnabled,
			DynamicSizing:       cfg.DynamicSizing.Enabled,
			EnableHalfHandicap:  cfg.EnableHalfHandicap,
			EnableHalfTotal:     cfg.EnableHalfTotal,
			EnableCrossMarket:   cfg.EnableCrossMarket,
			PreTargetMargin:     cfg.PreTargetMargin,
			LiveTargetMargin:    cfg.LiveTargetMargin,
			MaxGroups:           cfg.MaxGroups,
			MaxPolyDelaySec:     cfg.MaxPolyDelaySec,
			PolyTakerFeeCoef:    cfg.PolyTakerFeeCoef,
			SxMakerFeeRate:      cfg.SxMakerFeeRate,
			LiveMaxPolyDelaySec: cfg.LiveMaxPolyDelaySec,
			LiveMinPolyPrice:    cfg.LiveMinPolyPrice,
			LiveMaxPolyPrice:    cfg.LiveMaxPolyPrice,
			LiveJumpWindowSec:   cfg.LiveJumpWindowSec,
			LiveJumpThreshold:   cfg.LiveJumpThreshold,
			LiveJumpCooldownSec: cfg.LiveJumpCooldownSec,
			LiveEndGuardMinutes: cfg.LiveEndGuardMinutes,
		},
	}

	checks := buildEngineHealthChecks(
		summary, feeAudit, ledgerAudit, matrix,
		pairsWithFreshPoly, pairsWithFreshSX, postOnlyViolations, arbMathViolations,
	)

	return RuntimeSnapshot{
		GeneratedAt:     now.UTC().Format(time.RFC3339),
		HealthChecks:    checks,
		Summary:         summary,
		FeeCache:        feeAudit,
		Ledger:          ledgerAudit,
		StrategyMatrix:  matrix,
		UnquotedReasons: unquotedReasons,
		Markets:         markets,
	}
}

func buildEngineHealthChecks(
	sum RuntimeSummary,
	fee FeeCacheAuditSnapshot,
	ledger LedgerAuditSnapshot,
	matrix []StrategyMatrixRow,
	freshPolyPairs, freshSXPairs, postOnlyViolations, arbMathViolations int,
) []RuntimeHealthCheck {
	checks := make([]RuntimeHealthCheck, 0, 8)

	// 1. 费率缓存覆盖率
	feeStatus := "PASS"
	if fee.MonitoredTokens > 0 && fee.CachedTokens == 0 {
		feeStatus = "WARN"
	} else if fee.FallbackTokens > 0 {
		feeStatus = "WARN"
	}
	checks = append(checks, RuntimeHealthCheck{
		Name:   "poly_fee_cache",
		Status: feeStatus,
		Detail: fmt.Sprintf("cached=%d/%d (zero_fee=%d, paid=%d, fallback=%d)",
			fee.CachedTokens, fee.MonitoredTokens, fee.ZeroFeeTokens, fee.PaidFeeTokens, fee.FallbackTokens),
	})

	// 2. 盘口行情新鲜度
	bookStatus := "PASS"
	if sum.PairsCount == 0 {
		bookStatus = "WARN"
	} else if freshPolyPairs == 0 {
		bookStatus = "FAIL"
	} else if freshPolyPairs < sum.PairsCount/2 {
		bookStatus = "WARN"
	}
	checks = append(checks, RuntimeHealthCheck{
		Name:   "book_freshness",
		Status: bookStatus,
		Detail: fmt.Sprintf("fresh_poly_pairs=%d/%d, fresh_sx_pairs=%d/%d",
			freshPolyPairs, sum.PairsCount, freshSXPairs, sum.PairsCount),
	})

	// 3. PostOnly 防吃单校验
	poStatus := "PASS"
	if postOnlyViolations > 0 {
		poStatus = "FAIL"
	}
	checks = append(checks, RuntimeHealthCheck{
		Name:   "postonly_safety",
		Status: poStatus,
		Detail: fmt.Sprintf("active_quotes=%d, clamped=%d, violations=%d",
			sum.ActiveQuotes, sum.ClampedQuotes, postOnlyViolations),
	})

	// 4. 套利数学不等式校验
	mathStatus := "PASS"
	if arbMathViolations > 0 {
		mathStatus = "WARN"
	}
	checks = append(checks, RuntimeHealthCheck{
		Name:   "arb_math_safety",
		Status: mathStatus,
		Detail: fmt.Sprintf("active_quotes=%d, inverted_quotes=%d", sum.ActiveQuotes, arbMathViolations),
	})

	// 5. 动态账本守恒校验
	ledgerStatus := "PASS"
	if ledger.Enabled {
		if math.Abs(ledger.RestingVsActiveDiff) > 0.05 || ledger.PendingHedgeSX > 0.05 {
			ledgerStatus = "WARN"
		}
		if ledger.NormalFreeSXUSDC < -0.05 || ledger.NormalFreePolyUSDC < -0.05 {
			ledgerStatus = "FAIL"
		}
	}
	checks = append(checks, RuntimeHealthCheck{
		Name:   "ledger_conservation",
		Status: ledgerStatus,
		Detail: fmt.Sprintf("enabled=%v, resting_sx=%.2f vs active_sum=%.2f (diff=%.2f), pending_hedge_sx=%.2f, free_sx=%.2f, free_poly=%.2f",
			ledger.Enabled, ledger.RestingSX, ledger.ActiveQuoteStakeSum, ledger.RestingVsActiveDiff,
			ledger.PendingHedgeSX, ledger.NormalFreeSXUSDC, ledger.NormalFreePolyUSDC),
	})

	// 6. 多策略覆盖情况
	stratsWithRoutes, stratsQuoting := 0, 0
	for _, r := range matrix {
		if r.MonitoredPairs > 0 || r.RouteSlotsAvailable > 0 {
			stratsWithRoutes++
		}
		if r.ActiveQuotes > 0 {
			stratsQuoting++
		}
	}
	stratStatus := "PASS"
	if sum.PairsCount > 0 && sum.ActiveQuotes == 0 {
		stratStatus = "WARN"
	}
	checks = append(checks, RuntimeHealthCheck{
		Name:   "strategy_coverage",
		Status: stratStatus,
		Detail: fmt.Sprintf("strategies_with_routes=%d/8, strategies_quoting=%d/8, active_slots=%d/%d (pre=%d, live=%d)",
			stratsWithRoutes, stratsQuoting, sum.ActiveQuotes, sum.TotalSlots, sum.ActivePre, sum.ActiveLive),
	})

	// 7. 风控与防毒流状态
	riskStatus := "PASS"
	if sum.GlobalTripped {
		riskStatus = "FAIL"
	} else if sum.HaltedTokensCount > 0 || sum.ConsecutiveHedgeFail > 0 {
		riskStatus = "WARN"
	}
	checks = append(checks, RuntimeHealthCheck{
		Name:   "risk_and_toxic_guard",
		Status: riskStatus,
		Detail: fmt.Sprintf("global_tripped=%v(%s), consec_fail=%d, halted_tokens=%d, cooldown_markets=%d",
			sum.GlobalTripped, sum.GlobalTripReason, sum.ConsecutiveHedgeFail, sum.HaltedTokensCount, sum.CooldownMarketsCount),
	})

	return checks
}

// CaptureFullSnapshot 由 Runner 组合 Engine 内存快照 + WS 原子健康 + 异步落库与耗时指标。
func (r *Runner) CaptureFullSnapshot(now time.Time) RuntimeSnapshot {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	snap := r.engine.CaptureRuntimeSnapshot(now)

	r.mu.Lock()
	polyTokensN := countCSVItems(r.polySubSig)
	sxMarketsN := countCSVItems(r.simSXSubSig)
	privWant := r.privSubEOA != ""
	r.mu.Unlock()

	snap.WS = RuntimeWSSnapshot{
		PolyTokensSubscribed: polyTokensN,
		SXMarketsSubscribed:  sxMarketsN,
		PolyWS:               r.polyWSHealth.snapshot(now),
		SXPublicWS:           r.sxPublicWSHealth.snapshot(now),
		SXPrivateWant:        privWant,
		SXPrivateWS:          r.sxPrivateWSHealth.snapshot(now),
	}
	if r.metrics != nil {
		snap.Metrics = r.metrics.Snapshot()
	}
	if r.asyncRecorder != nil {
		snap.Summary.OrdersWritten = r.asyncRecorder.Written()
		snap.Summary.OrdersDropped = r.asyncRecorder.Dropped()
	}

	// 追加第 8 项：WS 流健康自检（放到最前面方便一眼定位）
	wsStatus := "PASS"
	if snap.Summary.PairsCount > 0 {
		if !snap.WS.PolyWS.Healthy || !snap.WS.SXPublicWS.Healthy {
			wsStatus = "FAIL"
		} else if snap.WS.SXPrivateWant && !snap.WS.SXPrivateWS.Healthy {
			wsStatus = "FAIL"
		}
	} else {
		wsStatus = "WARN"
	}
	wsCheck := RuntimeHealthCheck{
		Name:   "ws_streams",
		Status: wsStatus,
		Detail: fmt.Sprintf("poly(ok=%v,rx=%d,age=%dms), sx_pub(ok=%v,rx=%d,age=%dms), sx_priv(want=%v,ok=%v,rx=%d,age=%dms), orders_dropped=%d",
			snap.WS.PolyWS.Healthy, snap.WS.PolyWS.RxCount, snap.WS.PolyWS.LastRxAgeMs,
			snap.WS.SXPublicWS.Healthy, snap.WS.SXPublicWS.RxCount, snap.WS.SXPublicWS.LastRxAgeMs,
			snap.WS.SXPrivateWant, snap.WS.SXPrivateWS.Healthy, snap.WS.SXPrivateWS.RxCount, snap.WS.SXPrivateWS.LastRxAgeMs,
			snap.Summary.OrdersDropped),
	}
	snap.HealthChecks = append([]RuntimeHealthCheck{wsCheck}, snap.HealthChecks...)
	return snap
}

// runtimeSnapshotLoop 独立旁路 select/case 定时将全内存快照原子落盘（绝不阻塞行情/下单热路径，不刷日志）。
func (r *Runner) runtimeSnapshotLoop(ctx context.Context) {
	path := resolveRuntimeSnapshotPath()
	if path == "" {
		return
	}
	iv := resolveRuntimeSnapshotInterval()
	// 启动后 3 秒先落第一份快照，随后按周期稳定覆盖
	initTimer := time.NewTimer(3 * time.Second)
	tk := time.NewTicker(iv)
	defer initTimer.Stop()
	defer tk.Stop()

	flush := func() {
		snap := r.CaptureFullSnapshot(time.Now().UTC())
		_ = writeRuntimeSnapshotAtomic(path, snap)
	}

	for {
		select {
		case <-ctx.Done():
			flush()
			return
		case <-initTimer.C:
			flush()
		case <-tk.C:
			flush()
		}
	}
}

func writeRuntimeSnapshotAtomic(path string, snap RuntimeSnapshot) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func formatRouteCompact(r HedgeRoute) string {
	parts := make([]string, 0, len(r.Legs))
	for _, leg := range r.Legs {
		tok := leg.TokenID
		if len(tok) > 8 {
			tok = tok[:4] + ".." + tok[len(tok)-4:]
		}
		parts = append(parts, fmt.Sprintf("%s(%s)", leg.Side, tok))
	}
	return fmt.Sprintf("%s[%s]", r.StrategyType, strings.Join(parts, "+"))
}

func round4(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*1e4) / 1e4
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
