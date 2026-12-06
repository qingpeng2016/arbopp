package dynamicsizing

import (
	"math"
)

const (
	minValidSXQuotePrice = 0.02
	maxValidSXQuotePrice = 0.98
	polyMinNotionalUSDC  = 1.0
	polyRoundupTargetUSD = 1.01
)

// SignedPolyBuy 精确复刻 Polymarket CLOB 限价买单签名金额（polymarket.go:1636-1668 / polymarket_sign_v2.go:356-388）。
// 关键事实：限价买单的 USDC makerAmount 会向下截断到 $0.01，导致真实隐含限价 makerAmount/takerAmount 可能低于请求 limitPrice。
type SignedPolyBuy struct {
	Valid           bool
	LimitPrice      float64 // 0.01 对齐后的请求限价
	RequestShares   float64 // 0.01 截断后的请求份数（takerAmount）
	MakerAmountUSDC float64 // $0.01 向下截断后的最大可能支出（makerAmount）
	ImpliedPrice    float64 // 签名隐含限价 = MakerAmountUSDC / RequestShares
}

// AlignPolyBuyPrice Polymarket 标准 0.01 tick 买价向上对齐。
func AlignPolyBuyPrice(p float64) float64 {
	if math.IsNaN(p) || math.IsInf(p, 0) {
		return 0.01
	}
	aligned := math.Ceil((p-1e-12)*100.0) / 100.0
	if aligned > 0.99 {
		aligned = 0.99
	}
	if aligned < 0.01 {
		aligned = 0.01
	}
	return math.Round(aligned*100.0) / 100.0
}

// AlignPolySize Polymarket 限价单 size 保留 2 位小数。
func AlignPolySize(shares float64) float64 {
	if shares <= 0 || math.IsNaN(shares) || math.IsInf(shares, 0) {
		return 0
	}
	return math.Round(shares*100.0) / 100.0
}

// ComputePolySignedBuy 使用整数微单位（1e6）精确计算 Polymarket 限价买单签名结果。
func ComputePolySignedBuy(limitPrice, shares float64) SignedPolyBuy {
	if !(limitPrice > 0 && limitPrice < 1) || !(shares > 0) || math.IsNaN(limitPrice) || math.IsNaN(shares) {
		return SignedPolyBuy{}
	}
	alignedPx := AlignPolyBuyPrice(limitPrice)
	priceCents := int64(math.Round(alignedPx * 100.0)) // 1..99
	if priceCents <= 0 || priceCents >= 100 {
		return SignedPolyBuy{}
	}
	// 复刻 signOrder：parseDecimalToBigInt(size, 6) 后按 10000 向下截断到 0.01 份。
	sizeMicro := int64(math.Round(AlignPolySize(shares) * 1e6))
	sizeCents := sizeMicro / 10000 // 0.01 份的个数
	if sizeCents <= 0 {
		return SignedPolyBuy{}
	}
	// priceDecimal = priceCents * 10000, size = sizeCents * 10000
	// usdcMicro = (priceDecimal * size) / 1e6 = priceCents * sizeCents * 100
	// 向下截断到 10000 微美元（$0.01）：usdcCents = (priceCents * sizeCents) / 100
	usdcCents := (priceCents * sizeCents) / 100
	if usdcCents <= 0 {
		return SignedPolyBuy{}
	}
	makerUSDC := float64(usdcCents) / 100.0
	takerShares := float64(sizeCents) / 100.0
	return SignedPolyBuy{
		Valid:           true,
		LimitPrice:      float64(priceCents) / 100.0,
		RequestShares:   takerShares,
		MakerAmountUSDC: makerUSDC,
		ImpliedPrice:    makerUSDC / takerShares,
	}
}

// AdjustSharesNoTruncation 在给定 0.01 步长限价下，寻找 >= minShares 的最小 0.01 步长份数，
// 使 priceCents * sizeCents 为 100 的整数倍，从而消除向下截分损失（ImpliedPrice == LimitPrice）。
// 若 minShares 已经精确无截断则保持原值；最坏向上增幅不超过 1 份（整数份天然满足）。
func AdjustSharesNoTruncation(limitPrice, minShares float64) float64 {
	if !(limitPrice > 0 && limitPrice < 1) || !(minShares > 0) {
		return 0
	}
	alignedPx := AlignPolyBuyPrice(limitPrice)
	priceCents := int64(math.Round(alignedPx * 100.0))
	if priceCents <= 0 || priceCents >= 100 {
		return 0
	}
	// 找最小步长 stepCents 使 (priceCents * stepCents) % 100 == 0
	g := gcd64(priceCents, 100)
	stepCents := 100 / g // 例如 0.19 -> step=100(1.00份), 0.20 -> step=5(0.05份), 0.25 -> step=4(0.04份), 0.50 -> step=2(0.02份)
	minCents := int64(math.Ceil((minShares - 1e-12) * 100.0))
	if minCents <= 0 {
		minCents = stepCents
	}
	rem := minCents % stepCents
	if rem != 0 {
		minCents += stepCents - rem
	}
	return float64(minCents) / 100.0
}

// AdjustSharesForMinNotional 向上调整份数同时满足：① 无向下截分损失；② 签名 makerAmount >= minNotionalUSDC。
func AdjustSharesForMinNotional(limitPrice, minShares, minNotionalUSDC float64) float64 {
	if !(limitPrice > 0 && limitPrice < 1) {
		return 0
	}
	alignedPx := AlignPolyBuyPrice(limitPrice)
	need := minShares
	if minNotionalUSDC > 0 {
		byNotional := minNotionalUSDC / alignedPx
		if byNotional > need {
			need = byNotional
		}
	}
	return AdjustSharesNoTruncation(alignedPx, need)
}

func gcd64(a, b int64) int64 {
	if a < 0 {
		a = -a
	}
	if b < 0 {
		b = -b
	}
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// PolyTakerFeePerShare Polymarket 体育吃单每份费用：coef * p * (1 - p)。
func PolyTakerFeePerShare(price, coef float64) float64 {
	if !(price > 0 && price < 1) || coef <= 0 {
		return 0
	}
	return coef * price * (1.0 - price)
}

// PolyWorstFixedBudgetFee 现金计费模型下，花完固定预算 B、在价格不低于 minFillPrice 时成交的总费用上界：
// (B / p) * coef * p * (1 - p) = coef * B * (1 - p)。价格越低总费用略增，故取 minFillPrice 给出上界。
func PolyWorstFixedBudgetFee(makerAmountUSDC, minFillPrice, coef float64) float64 {
	if makerAmountUSDC <= 0 || coef <= 0 {
		return 0
	}
	p := minFillPrice
	if p < 0.01 {
		p = 0.01
	}
	if p > 0.99 {
		p = 0.99
	}
	return coef * makerAmountUSDC * (1.0 - p)
}

// FloorToOddsStep 将概率价格向下取整到合法 SX ladder 步长。
func FloorToOddsStep(price, step float64) float64 {
	if !(price > 0 && price < 1) {
		return 0
	}
	if step <= 0 {
		step = 0.0025
	}
	n := math.Floor((price + 1e-12) / step)
	return math.Round(n*step*1e8) / 1e8
}

// ClampBelowAsk 计算严格低于 SX 对手卖一价（ask）的最高合法 SX ladder 买价（PostOnly 贴卖一下移 1 tick 钳位）。
// 若 ask 恰好落在步长网格上，则返回 ask - step；否则向下落到最近合法步长，保证返回值严格 < ask。
func ClampBelowAsk(ask, step float64) float64 {
	if !(ask > 0 && ask < 1) {
		return 0
	}
	if step <= 0 {
		step = 0.0025
	}
	c := FloorToOddsStep(ask, step)
	if c >= ask-1e-9 {
		c = FloorToOddsStep(ask-step, step)
	}
	if c >= ask-1e-9 {
		c = math.Round((c-step)*1e8) / 1e8
	}
	if c < 0 {
		return 0
	}
	return c
}

// ComputeSafeMakerBid 按给定 Poly 成本锚点、手续费、每份目标净利($/share) 与滑点垫，反算 SX 最高安全挂价。
// v4 绑定口径下，当 polySignPrice 已包含 firstLegSlip 时，slipBuf 显式传 0。
func ComputeSafeMakerBid(polySignPrice, polyFeeCoef, sxMakerFee, targetMargin, slipBuf, oddsStep float64) (price float64, polyEffCost float64, ok bool) {
	if !(polySignPrice > 0 && polySignPrice < 1) {
		return 0, 0, false
	}
	polyEffCost = polySignPrice + PolyTakerFeePerShare(polySignPrice, polyFeeCoef) + math.Max(0, slipBuf)
	maxSxNetCost := 1.0 - polyEffCost - math.Max(0, targetMargin)
	if maxSxNetCost <= minValidSXQuotePrice {
		return 0, polyEffCost, false
	}
	rawBid := maxSxNetCost
	if sxMakerFee > 0 && sxMakerFee < 0.5 {
		rawBid = (maxSxNetCost * (1.0 - sxMakerFee)) / (1.0 - sxMakerFee*maxSxNetCost)
	}
	if rawBid > maxValidSXQuotePrice {
		rawBid = maxValidSXQuotePrice
	}
	floored := FloorToOddsStep(rawBid, oddsStep)
	if floored < minValidSXQuotePrice || floored > maxValidSXQuotePrice {
		return 0, polyEffCost, false
	}
	return floored, polyEffCost, true
}

// StakeToExpectedNetShares 由 SX 下注本金反推赛后净兑付份额。
func StakeToExpectedNetShares(stake, price, makerFee float64) float64 {
	if stake <= 0 || !(price > 0 && price < 1) {
		return 0
	}
	grossShares := stake / price
	if makerFee <= 0 {
		return grossShares
	}
	profit := grossShares - stake
	return grossShares - profit*makerFee
}
