package makerarb

import (
	"fmt"
	"math"
	"strings"
	"time"

	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// PolyHedgeLeg 单条 Polymarket 对冲腿元数据（2 腿套利有 1 条，3 腿合成套利有 2 条）。
type PolyHedgeLeg struct {
	ConditionID string
	TokenID     string
	Side        string // "YES" 或 "NO"
	NegRisk     bool
	DelaySec    int
}

// HedgeRoute 一条完整的必然事件对冲路径（绑定到 SX 某一侧挂单）。
//   - 2 腿套利：len(Legs)==1，PayoutMultiplier==1.0（BINARY_YES_NO / HANDICAP_HALF_YES_NO / TOTAL_HALF_YES_NO / ONE_X2_VS_HALF_SPREAD_2LEG）
//   - 3 腿 YES 合成：len(Legs)==2，PayoutMultiplier==1.0（ONE_X2_YES_TRIPLE / ONE_X2_VS_HALF_SPREAD_3LEG）
//   - 3 腿 NO 合成：len(Legs)==2，PayoutMultiplier==2.0（ONE_X2_NO_TRIPLE / ONE_X2_NO_VS_HALF_SPREAD_3LEG）
type HedgeRoute struct {
	StrategyType     string
	PayoutMultiplier float64
	Legs             []PolyHedgeLeg
}

// EffectivePayout 返回该路径每份必然兑付额（1.0 或 2.0）。
func (r HedgeRoute) EffectivePayout() float64 {
	if r.PayoutMultiplier >= 1.5 {
		return 2.0
	}
	return persistententity.StrategyPayoutMultiplier(r.StrategyType)
}

// MaxDelaySec 返回路径上所有 Poly 腿中的最大下单延迟秒数。
func (r HedgeRoute) MaxDelaySec() int {
	m := 0
	for _, l := range r.Legs {
		if l.DelaySec > m {
			m = l.DelaySec
		}
	}
	return m
}

// PrimaryTokenID 返回第一条 Poly 腿的 token_id。
func (r HedgeRoute) PrimaryTokenID() string {
	if len(r.Legs) == 0 {
		return ""
	}
	return r.Legs[0].TokenID
}

// EffectiveStrategyType 返回 QuotePair 的规范策略常量。
func (p QuotePair) EffectiveStrategyType() string {
	return persistententity.NormalizeMakerArbStrategyType(p.StrategyType)
}

// RoutesForSide 返回 SX 某方向（BuyYes / BuyNo）可用的全部必然事件对冲路径。
// 若未显式填充扩展多路径，则自动退化为传统 1 腿对称路径（100% 兼容已有单测）。
func (p QuotePair) RoutesForSide(sxBuyYes bool) []HedgeRoute {
	if sxBuyYes && len(p.YesHedgeRoutes) > 0 {
		return p.YesHedgeRoutes
	}
	if !sxBuyYes && len(p.NoHedgeRoutes) > 0 {
		return p.NoHedgeRoutes
	}
	tok, side := p.HedgeTokenForSide(sxBuyYes)
	if strings.TrimSpace(tok) == "" {
		return nil
	}
	strat := p.EffectiveStrategyType()
	return []HedgeRoute{
		{
			StrategyType:     strat,
			PayoutMultiplier: persistententity.StrategyPayoutMultiplier(strat),
			Legs: []PolyHedgeLeg{
				{
					ConditionID: p.PolyConditionID,
					TokenID:     tok,
					Side:        side,
					NegRisk:     p.PolyNegRisk,
					DelaySec:    p.PolyDelaySec,
				},
			},
		},
	}
}

// AllPolyTokens 收集该配对及其全部扩展路径涉及的所有去重 Poly token_id。
func (p QuotePair) AllPolyTokens() []string {
	seen := make(map[string]struct{}, 6)
	out := make([]string, 0, 6)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	add(p.PolyYesTokenID)
	add(p.PolyNoTokenID)
	for _, r := range p.YesHedgeRoutes {
		for _, l := range r.Legs {
			add(l.TokenID)
		}
	}
	for _, r := range p.NoHedgeRoutes {
		for _, l := range r.Legs {
			add(l.TokenID)
		}
	}
	return out
}

// EvaluateTwoLegPolyRoute 评估 3 腿合成套利路径（SX 1 腿 + Poly 2 腿，赔付 1.0 或 2.0）。
// 数学恒等式：
//   - 3 腿 YES（payout=1.0）：SX_price + PolyA_eff + PolyB_eff + targetMargin <= 1.0
//   - 3 腿 NO（payout=2.0）：SX_price + PolyA_eff + PolyB_eff + targetMargin <= 2.0
// 两条 Poly 腿都必须同时通过健康度校验、多档深度与钱包/敞口硬约束，确保对冲资金充足！
func EvaluateTwoLegPolyRoute(
	route HedgeRoute,
	snaps [2]PolyBookSnapshot,
	feeCoefs [2]float64,
	isLive bool,
	sxBestAsk float64,
	sxAvailableUSDC float64,
	polyAvailableUSDC float64,
	remainingMarketBudgetUSDC float64,
	remainingTotalBudgetUSDC float64,
	now time.Time,
	cfg Config,
	dsCfg dynamicsizing.Config,
) (DesiredQuote, HealthCheckResult) {
	if len(route.Legs) != 2 {
		return DesiredQuote{Valid: false, Reason: "invalid_route_legs"}, HealthCheckResult{Healthy: false, Reason: "invalid_route_legs"}
	}
	payout := route.EffectivePayout()
	targetMargin := cfg.PreTargetMargin
	if isLive {
		targetMargin = cfg.LiveTargetMargin
	}
	// 3 腿多一次 Poly 吃单执行风险，额外加一档滑点缓冲保护（最低 +0.005）
	legSlipBuf := math.Max(cfg.SlippageBuffer, 0.005)
	for i := 0; i < 2; i++ {
		h := CheckPolyHealth(snaps[i], 0, now, cfg)
		if !h.Healthy {
			return DesiredQuote{Valid: false, Reason: fmt.Sprintf("leg%d_%s", i+1, h.Reason)}, h
		}
		if reason := CheckLiveExtremePrice(isLive, snaps[i].BestAsk, 0, cfg); reason != "" {
			return DesiredQuote{Valid: false, Reason: reason}, HealthCheckResult{Healthy: false, Reason: reason}
		}
	}

	// 计算多档可走深度与每腿最坏成本：先按可用预算与两腿 Ask1 粗算基础份数，再落桶精确穿透
	askSum := snaps[0].BestAsk + snaps[1].BestAsk
	feeSum := PolyTakerFeePerShare(snaps[0].BestAsk, feeCoefs[0]) + PolyTakerFeePerShare(snaps[1].BestAsk, feeCoefs[1])
	effSumTop := askSum + feeSum + 2*legSlipBuf
	maxSxNetTop := payout - effSumTop - math.Max(0, targetMargin)
	if maxSxNetTop <= minValidQuotePrice {
		return DesiredQuote{Valid: false, PolyAsk: askSum, PolyEffCost: effSumTop, Reason: "no_positive_margin"}, HealthCheckResult{Healthy: true, Reason: "ok"}
	}

	// 按 dynamic_sizing 桶表自大到小（或非动态模式用单桶）选取能同时穿透两条 Poly 腿的最优份数
	buckets := dsCfg.SortedBucketsDesc()
	if !dsCfg.Enabled || len(buckets) == 0 {
		baseShares := cfg.MaxQuoteShares
		if cfg.SimOrdersEnabled && baseShares < 10 {
			baseShares = 10
		}
		buckets = []float64{baseShares}
	}

	minShares := cfg.MinQuoteShares
	if cfg.SimOrdersEnabled {
		minShares = math.Min(minShares, 5.0)
	}
	if minShares <= 0 {
		minShares = 5.0
	}

	// 汇总两腿总可用预算上限
	remBudget := math.Min(remainingMarketBudgetUSDC, remainingTotalBudgetUSDC)

	best := DesiredQuote{Valid: false, PolyAsk: askSum, PolyEffCost: effSumTop, Reason: "no_feasible_3leg_bucket"}
	maxDepth := dsCfg.WalkLevels()
	for _, q := range buckets {
		if q < minShares-1e-9 {
			continue
		}
		if !cfg.SimOrdersEnabled && cfg.MaxQuoteShares > 0 && q > cfg.MaxQuoteShares+1e-9 {
			continue
		}
		// 两条 Poly 腿分别模拟多档穿透（要求至少覆盖 1.5x 目标份数）
		var walkWorst [2]float64
		var usedMultiLeg [2]bool
		var maxSigns [2]float64
		var worstMakers [2]float64
		walkOK := true
		for leg := 0; leg < 2; leg++ {
			asks := snaps[leg].ToDynamicBook().EffectiveAsks(maxDepth)
			okWalk, _, _, wAsk := dynamicsizing.WalkAsksForTargetDepth(asks, q*1.5, 0.99, maxDepth)
			if !okWalk || !(wAsk > 0 && wAsk < 1) {
				walkOK = false
				break
			}
			// 滚球单腿穿透也需防极端价
			if reason := CheckLiveExtremePrice(isLive, wAsk, 0, cfg); reason != "" {
				walkOK = false
				break
			}
			maxSign := dynamicsizing.AlignPolyBuyPrice(wAsk + legSlipBuf)
			if maxSign >= 0.99 {
				maxSign = 0.99
			}
			sig := dynamicsizing.ComputePolySignedBuy(maxSign, q)
			if !sig.Valid {
				walkOK = false
				break
			}
			walkWorst[leg] = wAsk
			usedMultiLeg[leg] = len(asks) > 1 && wAsk > asks[0].Price+1e-9
			maxSigns[leg] = maxSign
			worstMakers[leg] = sig.MakerAmountUSDC
		}
		if !walkOK {
			continue
		}

		// 以精确两腿最坏签单价 + 真实费率计算 SX 安全挂价
		effLeg0 := maxSigns[0] + PolyTakerFeePerShare(maxSigns[0], feeCoefs[0])
		effLeg1 := maxSigns[1] + PolyTakerFeePerShare(maxSigns[1], feeCoefs[1])
		totalPolyEff := effLeg0 + effLeg1
		maxSxNet := payout - totalPolyEff - math.Max(0, targetMargin)
		if maxSxNet <= minValidQuotePrice {
			continue
		}
		rawBid := maxSxNet
		if cfg.SxMakerFeeRate > 0 && cfg.SxMakerFeeRate < 0.5 {
			rawBid = (maxSxNet * (1.0 - cfg.SxMakerFeeRate)) / (1.0 - cfg.SxMakerFeeRate*maxSxNet)
		}
		if rawBid > maxValidQuotePrice {
			rawBid = maxValidQuotePrice
		}
		sxPrice := FloorToOddsStep(rawBid, cfg.SxOddsStep)
		if sxPrice < minValidQuotePrice || sxPrice > maxValidQuotePrice {
			continue
		}
		clamped := false
		if sxBestAsk > 0 && sxBestAsk < 1 && sxPrice >= sxBestAsk-1e-12 {
			cPrice := dynamicsizing.ClampBelowAsk(sxBestAsk, cfg.SxOddsStep)
			if cPrice < minValidQuotePrice {
				continue
			}
			sxPrice = cPrice
			clamped = true
		}
		if reason := CheckLiveExtremePrice(isLive, 0, sxPrice, cfg); reason != "" {
			continue
		}

		sxStake := math.Floor(q*sxPrice*100) / 100
		if sxStake < 1.0 && !cfg.SimOrdersEnabled {
			continue
		}
		if sxStake <= 0 {
			continue
		}
		shares := stakeToExpectedNetShares(sxStake, sxPrice, cfg.SxMakerFeeRate)
		if shares <= 0 {
			continue
		}
		totalPolyWorstUSDC := worstMakers[0] + worstMakers[1]
		// 钱包与敞口硬约束
		if sxAvailableUSDC >= 0 && sxAvailableUSDC < math.MaxFloat64/2 && sxStake > sxAvailableUSDC+1e-9 {
			continue
		}
		if polyAvailableUSDC >= 0 && polyAvailableUSDC < math.MaxFloat64/2 && totalPolyWorstUSDC > polyAvailableUSDC+1e-9 {
			continue
		}
		if remBudget < math.MaxFloat64/2 && (sxStake+totalPolyWorstUSDC) > remBudget+1e-9 {
			continue
		}

		edge := payout - (sxStake / shares) - totalPolyEff
		if edge <= 0 {
			continue
		}
		usedMulti := usedMultiLeg[0] || usedMultiLeg[1]
		best = DesiredQuote{
			Valid:                 true,
			Price:                 sxPrice,
			Shares:                math.Round(shares*1e6) / 1e6,
			StakeUSDC:             math.Round(sxStake*100) / 100,
			PolyAsk:               math.Round((snaps[0].BestAsk+snaps[1].BestAsk)*1e6) / 1e6,
			PolyEffCost:           math.Round(totalPolyEff*1e6) / 1e6,
			ExpectedEdge:          edge,
			PolyMaxSignPrice:      maxSigns[0],
			PolyMaxSignPrices:     []float64{maxSigns[0], maxSigns[1]},
			BoundWalkWorstAsk:     math.Round((walkWorst[0]+walkWorst[1])*1e6) / 1e6,
			BoundWorstMakerAmount: math.Round(totalPolyWorstUSDC*100) / 100,
			BucketShares:          q,
			UsedMultiLevel:        usedMulti,
			PostOnlyClamped:       clamped,
			BoundRoute:            route,
		}
		break
	}
	return best, HealthCheckResult{Healthy: true, Reason: "ok"}
}
