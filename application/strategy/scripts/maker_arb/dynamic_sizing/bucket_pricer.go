package dynamicsizing

import (
	"math"
	"sort"
	"time"
)

// PriceLevel 单档盘口价量。
type PriceLevel struct {
	Price float64
	Size  float64
}

// BookSnapshot Polymarket 单个 token 的多档卖盘快照。
type BookSnapshot struct {
	TokenID   string
	BestBid   float64
	BestBidSz float64
	BestAsk   float64
	BestAskSz float64
	Asks      []PriceLevel // 按价格升序排列；为空时自动回退为单档 (BestAsk, BestAskSz)
	UpdatedAt time.Time
}

// EffectiveAsks 返回规范化、升序排列的有效卖盘档位列表（最多 maxLevels 档）。
func (s BookSnapshot) EffectiveAsks(maxLevels int) []PriceLevel {
	if maxLevels <= 0 {
		maxLevels = 5
	}
	var src []PriceLevel
	if len(s.Asks) > 0 {
		src = make([]PriceLevel, 0, len(s.Asks))
		for _, lv := range s.Asks {
			if lv.Price > 0 && lv.Price < 1 && lv.Size > 0 {
				src = append(src, lv)
			}
		}
		sort.Slice(src, func(i, j int) bool { return src[i].Price < src[j].Price })
	} else if s.BestAsk > 0 && s.BestAsk < 1 && s.BestAskSz > 0 {
		src = []PriceLevel{{Price: s.BestAsk, Size: s.BestAskSz}}
	}
	if len(src) > maxLevels {
		src = src[:maxLevels]
	}
	return src
}

// WalkableDepthWithin 统计价格 <= maxPrice（最多 maxLevels 档）内的累计可吃份额、美元深度与触及最高档价。
func WalkableDepthWithin(asks []PriceLevel, maxPrice float64, maxLevels int) (shares, notional, worstAsk float64) {
	if maxLevels <= 0 || maxLevels > len(asks) {
		maxLevels = len(asks)
	}
	for i := 0; i < maxLevels; i++ {
		lv := asks[i]
		if lv.Price <= 0 || lv.Size <= 0 {
			continue
		}
		if lv.Price > maxPrice+1e-9 {
			break
		}
		shares += lv.Size
		notional += lv.Price * lv.Size
		if lv.Price > worstAsk {
			worstAsk = lv.Price
		}
	}
	return shares, notional, worstAsk
}

// WalkAsksForTargetDepth 按价格升序穿透卖盘，直到累计份额 >= needDepth 或超出价格上限 maxPrice。
// 返回是否满足 needDepth、实际覆盖累计份额、覆盖累计美元、以及满足 needDepth 所需触及的最高档价。
func WalkAsksForTargetDepth(asks []PriceLevel, needDepth, maxPrice float64, maxLevels int) (ok bool, coveredShares, coveredNotional, walkWorstAsk float64) {
	if maxLevels <= 0 || maxLevels > len(asks) {
		maxLevels = len(asks)
	}
	if needDepth <= 0 {
		return false, 0, 0, 0
	}
	for i := 0; i < maxLevels; i++ {
		lv := asks[i]
		if lv.Price <= 0 || lv.Size <= 0 {
			continue
		}
		if lv.Price > maxPrice+1e-9 {
			break
		}
		coveredShares += lv.Size
		coveredNotional += lv.Price * lv.Size
		walkWorstAsk = lv.Price
		if coveredShares+1e-9 >= needDepth {
			return true, coveredShares, coveredNotional, walkWorstAsk
		}
	}
	return false, coveredShares, coveredNotional, walkWorstAsk
}

// HardCapInput 硬风控上限计算上下文（由 Engine 从原子预留台账注入）。
type HardCapInput struct {
	IsLive              bool
	RemainingBudgetUSDC float64 // 单场与全局剩余敞口（已扣原子预留）
	SXWalletUSDC        float64 // SX 钱包余额
	SXReservedUSDC      float64 // SX 原子预留总额
	PolyWalletUSDC      float64 // Poly 钱包余额
	PolyReservedUSDC    float64 // Poly 经杠杆折算后的在途预留总额
	SXBestAsk           float64 // SX 对手卖一（PostOnly 校验，0 表示未知）
}

// ComputeFreeCash 按 v4 公式计算普通挂单可支配现金：max(0, wallet * safetyRatio - reserved)。
// 剩余 (1 - safetyRatio) 部分为禁止普通挂单占用的应急缓冲金。
func ComputeFreeCash(walletUSDC, reservedUSDC, safetyRatio float64) float64 {
	if safetyRatio <= 0 || safetyRatio > 1 {
		safetyRatio = 0.85
	}
	free := walletUSDC*safetyRatio - reservedUSDC
	if free < 0 || math.IsNaN(free) {
		return 0
	}
	return free
}

// ComputeHardCapShares 计算六重硬风控上限（不含盘口深度）。
func ComputeHardCapShares(snap BookSnapshot, in HardCapInput, cfg Config) float64 {
	capShares, _ := ComputeHardCapSharesWithReason(snap, in, cfg)
	return capShares
}

// ComputeHardCapSharesWithReason 计算六重硬风控上限，并返回最紧约束原因（供诊断统计与日志定位）。
func ComputeHardCapSharesWithReason(snap BookSnapshot, in HardCapInput, cfg Config) (float64, string) {
	asks := snap.EffectiveAsks(cfg.WalkLevels())
	if len(asks) == 0 {
		return 0, "poly_ask_empty"
	}
	stage := cfg.Stage(in.IsLive)
	refPolyAsk := asks[0].Price
	refPolySign := AlignPolyBuyPrice(refPolyAsk + math.Max(0, cfg.PolyFirstHedgeSlippage))
	sxPrice, polyEff, ok := ComputeSafeMakerBid(
		refPolySign,
		cfg.PolyTakerFeeCoef,
		cfg.SxMakerFeeRate,
		stage.TargetMargin,
		0, // v4 绑定口径：refPolySign 已含 firstLegSlip，slipBuf=0
		cfg.SxOddsStep,
	)
	if !ok || !(sxPrice > 0 && sxPrice < 1) {
		return 0, "no_positive_margin"
	}
	if in.SXBestAsk > 0 && in.SXBestAsk < 1 && sxPrice >= in.SXBestAsk-1e-12 {
		sxPrice = ClampBelowAsk(in.SXBestAsk, cfg.SxOddsStep)
		if sxPrice < minValidSXQuotePrice {
			return 0, "post_only_would_cross"
		}
	}
	sxUnitNet := sxPrice
	if cfg.SxMakerFeeRate > 0 && cfg.SxMakerFeeRate < 0.5 {
		sxUnitNet = sxPrice / (1.0 - cfg.SxMakerFeeRate*(1.0-sxPrice))
	}
	unitCombined := sxUnitNet + polyEff
	if unitCombined <= 0 {
		return 0, "no_positive_margin"
	}

	capShares := stage.MaxQuoteShares
	reason := "stage_cap_low"
	if bySXStake := stage.MaxSXStakeUSDC / sxPrice; bySXStake < capShares {
		capShares = bySXStake
		reason = "stage_sx_stake_cap"
	}
	if byPolyHedge := stage.MaxPolyHedgeUSD / refPolySign; byPolyHedge < capShares {
		capShares = byPolyHedge
		reason = "stage_poly_hedge_cap"
	}
	if in.RemainingBudgetUSDC < math.MaxFloat64/2 {
		if byBudget := math.Max(0, in.RemainingBudgetUSDC) / unitCombined; byBudget < capShares {
			capShares = byBudget
			reason = "budget_low"
		}
	}
	sxFree := ComputeFreeCash(in.SXWalletUSDC, in.SXReservedUSDC, cfg.SafetyRatio())
	if bySXCash := sxFree / sxPrice; bySXCash < capShares {
		capShares = bySXCash
		reason = "sx_cash_low"
	}
	polyFree := ComputeFreeCash(in.PolyWalletUSDC, in.PolyReservedUSDC, cfg.SafetyRatio())
	if byPolyCash := polyFree / refPolySign; byPolyCash < capShares {
		capShares = byPolyCash
		reason = "poly_cash_low"
	}
	if capShares < 0 || math.IsNaN(capShares) {
		return 0, reason
	}
	return capShares, reason
}

// BoundBucketQuote 单个候选桶经过多档遍历、签名截断复算与风控校验后的绑定输出四元组。
type BoundBucketQuote struct {
	Valid              bool
	Reason             string
	BucketShares       float64
	SXPrice            float64
	SXShares           float64
	SXStakeUSDC        float64
	PolyRefAsk         float64
	PolyWalkWorstAsk   float64
	PolyMaxSignPrice   float64
	SignedPoly         SignedPolyBuy
	CoveredDepthShares float64
	CoveredDepthUSDC   float64
	WorstUnitProfit    float64 // 最坏情形每份保底净利（$/share）
	UsedMultiLevel     bool
	PostOnlyClamped    bool // 是否因安全挂价 >= SXBestAsk 而主动贴卖一下移 1 tick 钳位
}

// EvaluateBucketQuote 对单个候选桶执行多档深度穿透 + 签名级最坏费用/利润复算。
func EvaluateBucketQuote(snap BookSnapshot, bucketShares float64, in HardCapInput, cfg Config, topOnly bool) BoundBucketQuote {
	if bucketShares <= 0 {
		return BoundBucketQuote{Reason: "invalid_bucket"}
	}
	asks := snap.EffectiveAsks(cfg.WalkLevels())
	if len(asks) == 0 {
		return BoundBucketQuote{Reason: "poly_ask_empty"}
	}
	stage := cfg.Stage(in.IsLive)
	ask1 := asks[0].Price
	needDepth := bucketShares * stage.DepthSafetyMult

	maxLevels := cfg.WalkLevels()
	maxWalkPrice := ask1 + math.Max(0, cfg.PolyBookMaxWalkPrice)
	if topOnly {
		maxLevels = 1
		maxWalkPrice = ask1
	}

	okDepth, covShares, covNotional, walkWorstAsk := WalkAsksForTargetDepth(asks, needDepth, maxWalkPrice, maxLevels)
	if !okDepth {
		return BoundBucketQuote{
			BucketShares:       bucketShares,
			PolyRefAsk:         ask1,
			CoveredDepthShares: covShares,
			CoveredDepthUSDC:   covNotional,
			Reason:             "poly_depth_shares_low",
		}
	}
	if cfg.MinPolyDepthUSDC > 0 && covNotional+1e-9 < cfg.MinPolyDepthUSDC {
		return BoundBucketQuote{
			BucketShares:       bucketShares,
			PolyRefAsk:         ask1,
			CoveredDepthShares: covShares,
			CoveredDepthUSDC:   covNotional,
			Reason:             "poly_depth_usdc_low",
		}
	}

	usedMultiLevel := walkWorstAsk > ask1+1e-9
	firstSlip := math.Max(0, cfg.PolyFirstHedgeSlippage)
	polyMaxSignPrice := AlignPolyBuyPrice(ask1 + firstSlip)
	if usedMultiLevel {
		polyMaxSignPrice = AlignPolyBuyPrice(math.Max(walkWorstAsk, ask1+firstSlip))
	}

	// 反算满足每份目标净利的 SX 安全挂价（v4: polyMaxSignPrice 已含滑点，slipBuf=0）。
	// 为覆盖固定预算在更低实际成交价（ask1）下产生的略高现金费，做一次迭代下调（最多降 1~2 tick）。
	sxPrice, _, okBid := ComputeSafeMakerBid(
		polyMaxSignPrice,
		cfg.PolyTakerFeeCoef,
		cfg.SxMakerFeeRate,
		stage.TargetMargin,
		0,
		cfg.SxOddsStep,
	)
	if !okBid {
		return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "no_positive_margin"}
	}

	sxFree := ComputeFreeCash(in.SXWalletUSDC, in.SXReservedUSDC, cfg.SafetyRatio())
	polyFree := ComputeFreeCash(in.PolyWalletUSDC, in.PolyReservedUSDC, cfg.SafetyRatio())
	step := cfg.SxOddsStep
	if step <= 0 {
		step = 0.0025
	}

	// PostOnly 贴卖一下移 1 tick 钳位：当安全挂价 >= SX 对手卖一时，主动压到严格低于 SXBestAsk 的最高合法档位。
	// 这样既避免 PostOnly 撞盘拒单，又把挂单贴在买一最前排且锁定比目标更高的利润率。
	clampedPostOnly := false
	if in.SXBestAsk > 0 && in.SXBestAsk < 1 && sxPrice >= in.SXBestAsk-1e-12 {
		sxPrice = ClampBelowAsk(in.SXBestAsk, step)
		clampedPostOnly = true
		if sxPrice < minValidSXQuotePrice {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "post_only_would_cross"}
		}
	}

	for iter := 0; iter < 6; iter++ {
		if sxPrice < minValidSXQuotePrice {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "no_positive_margin"}
		}
		if in.SXBestAsk > 0 && in.SXBestAsk < 1 && sxPrice >= in.SXBestAsk-1e-12 {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "post_only_would_cross"}
		}

		// SX 本金向下保留 2 位小数，反推精确 SX 净份数。
		targetStake := math.Floor(bucketShares*sxPrice*100.0) / 100.0
		if targetStake < 1.0 {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "sx_stake_below_1_usdc"}
		}
		sxShares := StakeToExpectedNetShares(targetStake, sxPrice, cfg.SxMakerFeeRate)
		if sxShares <= 0 || (cfg.MinQuoteShares > 0 && sxShares < cfg.MinQuoteShares*0.98) {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "below_min_quote_shares"}
		}
		if targetStake > stage.MaxSXStakeUSDC+1e-9 || targetStake > sxFree+1e-9 {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "sx_stake_exceeds_cap"}
		}

		// 按精确签单规则计算 Poly 第一枪（向上对齐至无向下截分损失）。
		polyReqShares := AdjustSharesNoTruncation(polyMaxSignPrice, sxShares)
		signed := ComputePolySignedBuy(polyMaxSignPrice, polyReqShares)
		if !signed.Valid || signed.MakerAmountUSDC < polyMinNotionalUSDC-1e-9 {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "poly_notional_below_1_usdc"}
		}
		if signed.ImpliedPrice+1e-12 < walkWorstAsk {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "poly_signed_implied_below_walk_ask"}
		}
		if signed.MakerAmountUSDC > stage.MaxPolyHedgeUSD+1e-9 || signed.MakerAmountUSDC > polyFree+1e-9 {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "poly_hedge_exceeds_cap"}
		}
		if in.RemainingBudgetUSDC < math.MaxFloat64/2 && targetStake+signed.MakerAmountUSDC > in.RemainingBudgetUSDC+1e-9 {
			return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "exceeds_remaining_budget"}
		}

		// 最坏情形毛利复算：
		// 情景 1：Poly 恰好按 polyMaxSignPrice 成交（买到 RequestShares，花完 MakerAmountUSDC）
		// 情景 2：Poly 按更低价 ask1 成交并花完固定预算 MakerAmountUSDC（总费用更高，买到更多 Poly 份，热门队赢时受最坏费用约束）
		feeAtSign := PolyWorstFixedBudgetFee(signed.MakerAmountUSDC, polyMaxSignPrice, cfg.PolyTakerFeeCoef)
		feeAtAsk1 := PolyWorstFixedBudgetFee(signed.MakerAmountUSDC, ask1, cfg.PolyTakerFeeCoef)
		worstFee := math.Max(feeAtSign, feeAtAsk1)
		totalWorstCost := targetStake + signed.MakerAmountUSDC + worstFee
		matchedPayout := math.Min(sxShares, signed.RequestShares)
		worstMinPnL := matchedPayout - totalWorstCost
		worstUnitProfit := worstMinPnL / sxShares

		if worstUnitProfit+1e-9 >= stage.TargetMargin {
			return BoundBucketQuote{
				Valid:              true,
				Reason:             "ok",
				BucketShares:       bucketShares,
				SXPrice:            sxPrice,
				SXShares:           math.Round(sxShares*1e6) / 1e6,
				SXStakeUSDC:        math.Round(targetStake*100.0) / 100.0,
				PolyRefAsk:         ask1,
				PolyWalkWorstAsk:   walkWorstAsk,
				PolyMaxSignPrice:   polyMaxSignPrice,
				SignedPoly:         signed,
				CoveredDepthShares: covShares,
				CoveredDepthUSDC:   covNotional,
				WorstUnitProfit:    worstUnitProfit,
				UsedMultiLevel:     usedMultiLevel,
				PostOnlyClamped:    clampedPostOnly,
			}
		}
		// 若因固定预算在低价成交费用略增或整数份微超买导致未达 targetMargin，下调 1 tick 重试。
		sxPrice = FloorToOddsStep(sxPrice-step, step)
	}

	return BoundBucketQuote{BucketShares: bucketShares, PolyRefAsk: ask1, PolyMaxSignPrice: polyMaxSignPrice, Reason: "worst_case_margin_unmet"}
}

// SelectDesiredQuote 自顶向下逐桶试算，选出满足全部约束的最优绑定挂单四元组。
// 返回最终选中的挂单和硬风控份额上限 hardCapShares。
func SelectDesiredQuote(snap BookSnapshot, in HardCapInput, cfg Config) (BoundBucketQuote, float64) {
	if snap.UpdatedAt.IsZero() {
		return BoundBucketQuote{Reason: "poly_book_not_ready"}, 0
	}
	asks := snap.EffectiveAsks(cfg.WalkLevels())
	if len(asks) == 0 {
		return BoundBucketQuote{Reason: "poly_ask_empty"}, 0
	}
	if !(snap.BestBid > 0 && snap.BestBid < 1) || snap.BestBid >= asks[0].Price {
		return BoundBucketQuote{Reason: "poly_bid_invalid_or_crossed"}, 0
	}
	if cfg.MaxPolySpread > 0 && (asks[0].Price-snap.BestBid) > cfg.MaxPolySpread+1e-9 {
		return BoundBucketQuote{Reason: "poly_spread_wide"}, 0
	}

	hardCap, capReason := ComputeHardCapSharesWithReason(snap, in, cfg)
	if hardCap < cfg.MinQuoteShares-1e-9 || hardCap <= 0 {
		if capReason == "" {
			capReason = "below_min_quote_shares"
		}
		return BoundBucketQuote{Reason: capReason}, hardCap
	}

	bucketsDesc := cfg.SortedBucketsDesc()
	var bestLarge BoundBucketQuote
	var bestTop1 BoundBucketQuote
	lastReason := "no_feasible_bucket"

	for _, q := range bucketsDesc {
		if q > hardCap+1e-9 || q < cfg.MinQuoteShares-1e-9 {
			continue
		}
		if !bestLarge.Valid {
			cand := EvaluateBucketQuote(snap, q, in, cfg, false)
			if cand.Valid {
				bestLarge = cand
			} else if cand.Reason != "" {
				lastReason = cand.Reason
			}
		}
		if !bestTop1.Valid {
			topCand := EvaluateBucketQuote(snap, q, in, cfg, true)
			if topCand.Valid {
				bestTop1 = topCand
			}
		}
		if bestLarge.Valid && bestTop1.Valid {
			break
		}
	}

	if !bestLarge.Valid && !bestTop1.Valid {
		return BoundBucketQuote{Reason: lastReason}, hardCap
	}
	if !bestLarge.Valid {
		return bestTop1, hardCap
	}
	// 防止为了跨档扩桶而过度压低 SX 挂价失去排队竞争力。
	if bestLarge.UsedMultiLevel && bestTop1.Valid && cfg.MaxWalkPriceSacrifice > 0 {
		if bestTop1.SXPrice-bestLarge.SXPrice > cfg.MaxWalkPriceSacrifice+1e-9 {
			return bestTop1, hardCap
		}
	}
	return bestLarge, hardCap
}

// SelectFirstShotPolySign 成交后生成第一枪 Poly FAK 签名参数（P0-2 核心约束）：
//   - 默认使用挂单绑定的 boundMaxSignPrice；
//   - 仅当按 liveAsk + firstLegSlip 压低后的候选价内真实深度仍足以覆盖 needShares、
//     且签名隐含价覆盖所需档位时，才允许主动压低第一枪限价；
//   - 始终通过 AdjustSharesNoTruncation 消除向下截分导致隐含限价跌破目标档的问题。
func SelectFirstShotPolySign(
	asks []PriceLevel,
	boundMaxSignPrice float64,
	needShares float64,
	firstLegSlip float64,
	maxLevels int,
) (limitPrice float64, signed SignedPolyBuy) {
	if !(needShares > 0) {
		return 0, SignedPolyBuy{}
	}
	if !(boundMaxSignPrice > 0 && boundMaxSignPrice < 1) {
		if len(asks) > 0 && asks[0].Price > 0 && asks[0].Price < 1 {
			boundMaxSignPrice = AlignPolyBuyPrice(asks[0].Price + math.Max(0, firstLegSlip))
		} else {
			return 0, SignedPolyBuy{}
		}
	}
	limitPrice = AlignPolyBuyPrice(boundMaxSignPrice)
	if len(asks) > 0 && asks[0].Price > 0 && asks[0].Price < 1 {
		cand := AlignPolyBuyPrice(asks[0].Price + math.Max(0, firstLegSlip))
		if cand < limitPrice-1e-9 {
			// 压低限价前必须先确认 cand 价位内可吃深度足以覆盖本次待补份额。
			covShares, _, worstAsk := WalkableDepthWithin(asks, cand, maxLevels)
			reqShares := AdjustSharesNoTruncation(cand, needShares)
			testSigned := ComputePolySignedBuy(cand, reqShares)
			if covShares+1e-9 >= reqShares && testSigned.Valid && testSigned.ImpliedPrice+1e-12 >= worstAsk {
				return cand, testSigned
			}
		}
	}
	reqShares := AdjustSharesNoTruncation(limitPrice, needShares)
	return limitPrice, ComputePolySignedBuy(limitPrice, reqShares)
}
