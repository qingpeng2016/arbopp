package makerarb

import (
	"fmt"
	"math"
	"time"

	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
)

const (
	minValidQuotePrice = 0.02
	maxValidQuotePrice = 0.98
)

// PolyBookSnapshot Polymarket 单个 token 的盘口快照（兼容单档顶层与多档 Asks）。
type PolyBookSnapshot struct {
	TokenID   string
	BestBid   float64
	BestBidSz float64
	BestAsk   float64
	BestAskSz float64
	Asks      []dynamicsizing.PriceLevel // 可选多档卖盘（价格升序），供 dynamic_sizing 遍历
	UpdatedAt time.Time
}

// ToDynamicBook 转换为 dynamic_sizing 子模块的多档快照视图。
func (s PolyBookSnapshot) ToDynamicBook() dynamicsizing.BookSnapshot {
	return dynamicsizing.BookSnapshot{
		TokenID:   s.TokenID,
		BestBid:   s.BestBid,
		BestBidSz: s.BestBidSz,
		BestAsk:   s.BestAsk,
		BestAskSz: s.BestAskSz,
		Asks:      s.Asks,
		UpdatedAt: s.UpdatedAt,
	}
}

// HealthCheckResult 盘口健康度校验结果。
type HealthCheckResult struct {
	Healthy bool
	Reason  string
}

// DesiredQuote 策略计算出的目标 SX Maker 挂单参数。
type DesiredQuote struct {
	Valid                 bool
	Price                 float64 // SX 挂单价（percentageOdds 0~1）
	Shares                float64 // 目标净兑付份额（与 Poly 对冲份数一致）
	StakeUSDC             float64 // SX 实际下单本金 totalBetSize = Shares * Price
	PolyAsk               float64 // 参考 Poly 对侧卖一价
	PolyEffCost           float64 // Poly 对侧含费+滑点垫单份成本
	ExpectedEdge          float64 // 预计每份净毛利
	Reason                string  // Valid=false 时的原因
	PolyMaxSignPrice      float64 // dynamic_sizing 绑定的第一枪最高签单价
	BoundWalkWorstAsk     float64 // dynamic_sizing 穿透触及最高档价
	BoundWorstMakerAmount float64 // dynamic_sizing 精确签单最大可能支出（makerAmount）
	BucketShares          float64    // dynamic_sizing 落桶份额
	UsedMultiLevel        bool       // 是否穿透到 Ask2+
	PostOnlyClamped       bool       // 是否因安全挂价 >= SXBestAsk 而贴卖一钳位
	PolyMaxSignPrices     []float64  // 多腿对冲时每条 Poly 腿绑定的第一枪最高签单价
	BoundRoute            HedgeRoute // 绑定的必然事件对冲路径（1 腿或 2 腿 Poly）
}

// ActiveQuote 当前在 SX 订单簿上（或模拟簿上）维护的挂单。
type ActiveQuote struct {
	OrderID               string
	ClientOrderID         string
	MarketHash            string
	BuyYes                bool
	Price                 float64
	Shares                float64
	StakeUSDC             float64
	InitialStakeUSDC      float64 // 初始下单本金（用于四项守恒状态机）
	PolyRefAsk            float64
	PolyMaxSignPrice      float64   // 绑定第一枪最高签单价
	PolyMaxSignPrices     []float64 // 多腿对冲时每条 Poly 腿绑定的第一枪最高签单价
	BoundWalkWorstAsk     float64
	BoundWorstMakerAmount float64
	BucketShares          float64    // dynamic_sizing 落桶份额
	UsedMultiLevel        bool       // 是否穿透到 Ask2+
	PostOnlyClamped       bool       // 是否贴卖一钳位
	BoundRoute            HedgeRoute // 绑定的必然事件对冲路径（决定对冲腿与写入 orders.strategy_type）
	PlacedAt              time.Time
	LastRepricedAt        time.Time
	LastSimPartialAt      time.Time // 仅模拟盘使用：部分成交防抖时间，避免同一盘口快照反复切单
	SimOrder              bool
}

// QuoteAction 报价引擎输出的控制动作。
type QuoteAction string

const (
	ActionNoop    QuoteAction = "NOOP"
	ActionPlace   QuoteAction = "PLACE"
	ActionCancel  QuoteAction = "CANCEL"
	ActionReplace QuoteAction = "REPLACE"
)

// QuoteDecision 单次盘口变动后的明确决策。
type QuoteDecision struct {
	Action QuoteAction
	Urgent bool   // true=危险方向或健康度异常，须 0 延迟执行
	Reason string
}

// PolyTakerFeePerShare Polymarket 体育吃单每份费用：coef * p * (1 - p)。
func PolyTakerFeePerShare(price, coef float64) float64 {
	if !(price > 0 && price < 1) || coef <= 0 {
		return 0
	}
	return coef * price * (1 - price)
}

// PolyEffectiveAsk 对冲腿去 Polymarket 吃单的单份保底成本（含 Taker 费与滑点垫）。
func PolyEffectiveAsk(polyAsk, polyFeeCoef, slipBuf float64) float64 {
	return polyAsk + PolyTakerFeePerShare(polyAsk, polyFeeCoef) + math.Max(0, slipBuf)
}

// FloorToOddsStep 将概率价格向下取整到合法 SX ladder 步长（防止四舍五入上溢压缩利润）。
func FloorToOddsStep(price, step float64) float64 {
	if !(price > 0 && price < 1) {
		return 0
	}
	if step <= 0 {
		step = 0.0025
	}
	// 加极小容差避免浮点表示误差（如 0.515/0.0025 = 205.99999999999997）
	n := math.Floor((price + 1e-12) / step)
	return math.Round(n*step*1e8) / 1e8
}

// ComputeSafeMakerBid 依据 Poly 卖一、手续费、目标毛利、滑点垫，反算 SX Bet 最高安全挂单价。
// 若 sxMakerFee > 0（赢家净利费率），净成本口径为 c = p / (1 - f*(1-p)) <= maxNetCost，
// 解得 p <= maxNetCost*(1-f) / (1 - f*maxNetCost)。
func ComputeSafeMakerBid(polyAsk, polyFeeCoef, sxMakerFee, targetMargin, slipBuf, oddsStep float64) (price float64, polyEffCost float64, ok bool) {
	if !(polyAsk > 0 && polyAsk < 1) {
		return 0, 0, false
	}
	polyEffCost = PolyEffectiveAsk(polyAsk, polyFeeCoef, slipBuf)
	maxSxNetCost := 1.0 - polyEffCost - math.Max(0, targetMargin)
	if maxSxNetCost <= minValidQuotePrice {
		return 0, polyEffCost, false
	}

	rawBid := maxSxNetCost
	if sxMakerFee > 0 && sxMakerFee < 0.5 {
		rawBid = (maxSxNetCost * (1.0 - sxMakerFee)) / (1.0 - sxMakerFee*maxSxNetCost)
	}
	if rawBid > maxValidQuotePrice {
		rawBid = maxValidQuotePrice
	}
	floored := FloorToOddsStep(rawBid, oddsStep)
	if floored < minValidQuotePrice || floored > maxValidQuotePrice {
		return 0, polyEffCost, false
	}
	return floored, polyEffCost, true
}

// ComputeDesiredQuote 根据 Poly 对侧盘口与剩余敞口额度计算完整目标挂单。
func ComputeDesiredQuote(snap PolyBookSnapshot, isLive bool, remainingBudgetUSDC float64, cfg Config) DesiredQuote {
	targetMargin := cfg.PreTargetMargin
	if isLive {
		targetMargin = cfg.LiveTargetMargin
	}
	price, polyEff, ok := ComputeSafeMakerBid(
		snap.BestAsk,
		cfg.PolyTakerFeeCoef,
		cfg.SxMakerFeeRate,
		targetMargin,
		cfg.SlippageBuffer,
		cfg.SxOddsStep,
	)
	if !ok {
		return DesiredQuote{Valid: false, PolyAsk: snap.BestAsk, PolyEffCost: polyEff, Reason: "no_positive_margin"}
	}

	// 计算单位净份额对应的双边合计总成本：sxUnitNetCost + polyEff（每份赛后固定兑付 $1.00）
	sxUnitNetCost := price
	if cfg.SxMakerFeeRate > 0 && cfg.SxMakerFeeRate < 0.5 {
		sxUnitNetCost = price / (1.0 - cfg.SxMakerFeeRate*(1.0-price))
	}
	unitCombinedCost := sxUnitNetCost + polyEff
	if !(unitCombinedCost > 0) {
		return DesiredQuote{Valid: false, PolyAsk: snap.BestAsk, PolyEffCost: polyEff, Reason: "invalid_unit_cost"}
	}

	// 模拟盘不限制 min_quote_shares / max_quote_shares / 敞口上限，
	// 仅在实盘模式下严格执行份额上下限、敞口折算与交易所单腿 >= $1 保护。
	var targetShares float64
	if cfg.SimOrdersEnabled {
		targetShares = 10.0
		if cfg.MaxQuoteShares > targetShares {
			targetShares = cfg.MaxQuoteShares
		}
	} else {
		targetShares = cfg.MaxQuoteShares
		if remainingBudgetUSDC < math.MaxFloat64/2 {
			budgetShares := remainingBudgetUSDC / unitCombinedCost
			if budgetShares < targetShares {
				targetShares = budgetShares
			}
		}
		if targetShares < cfg.MinQuoteShares || targetShares <= 0 {
			return DesiredQuote{Valid: false, PolyAsk: snap.BestAsk, PolyEffCost: polyEff, Reason: "below_min_quote_shares"}
		}
	}

	// 由目标份数反算 SX 实际下注本金（保留 2 位小数向下取整，防超出份数与敞口上限）
	targetStake := math.Floor(targetShares*price*100) / 100
	if !cfg.SimOrdersEnabled && targetStake < 1.0 {
		return DesiredQuote{Valid: false, PolyAsk: snap.BestAsk, PolyEffCost: polyEff, Reason: "sx_stake_below_1_usdc"}
	}
	if targetStake <= 0 {
		targetStake = math.Round(targetShares*price*100) / 100
		if targetStake <= 0 {
			return DesiredQuote{Valid: false, PolyAsk: snap.BestAsk, PolyEffCost: polyEff, Reason: "invalid_stake"}
		}
	}
	// 按取整后的 SX 实际下单本金反推精确净份额
	shares := stakeToExpectedNetShares(targetStake, price, cfg.SxMakerFeeRate)
	if shares <= 0 || (!cfg.SimOrdersEnabled && shares*snap.BestAsk < 1.0) {
		return DesiredQuote{Valid: false, PolyAsk: snap.BestAsk, PolyEffCost: polyEff, Reason: "poly_notional_below_1_usdc"}
	}
	if !cfg.SimOrdersEnabled && shares < cfg.MinQuoteShares*0.98 {
		return DesiredQuote{Valid: false, PolyAsk: snap.BestAsk, PolyEffCost: polyEff, Reason: "below_min_quote_shares"}
	}

	sxUnitNetCost = targetStake / shares
	edge := 1.0 - sxUnitNetCost - (snap.BestAsk + PolyTakerFeePerShare(snap.BestAsk, cfg.PolyTakerFeeCoef))
	return DesiredQuote{
		Valid:        true,
		Price:        price,
		Shares:       math.Round(shares*1e6) / 1e6,
		StakeUSDC:    math.Round(targetStake*100) / 100,
		PolyAsk:      snap.BestAsk,
		PolyEffCost:  polyEff,
		ExpectedEdge: edge,
	}
}

func stakeToExpectedNetShares(stake, price, makerFee float64) float64 {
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

// CheckPolyHealth 校验 Polymarket 盘口价格、价差和深度。
// 盘口多久没推送不在这里判断：没变化时对端不发 book，安静不等于断流。
// 连接是否还活着由 Engine 用最近一次消息（含 PONG）单独判断。
func CheckPolyHealth(snap PolyBookSnapshot, quoteShares float64, now time.Time, cfg Config) HealthCheckResult {
	if snap.UpdatedAt.IsZero() {
		return HealthCheckResult{Healthy: false, Reason: "poly_book_not_ready"}
	}
	if !(snap.BestAsk > 0 && snap.BestAsk < 1) || snap.BestAskSz <= 0 {
		return HealthCheckResult{Healthy: false, Reason: "poly_ask_empty"}
	}
	if !(snap.BestBid > 0 && snap.BestBid < 1) || snap.BestBid >= snap.BestAsk {
		return HealthCheckResult{Healthy: false, Reason: "poly_bid_invalid_or_crossed"}
	}
	spread := snap.BestAsk - snap.BestBid
	if cfg.MaxPolySpread > 0 && spread > cfg.MaxPolySpread+1e-9 {
		return HealthCheckResult{
			Healthy: false,
			Reason:  fmt.Sprintf("poly_spread_wide_%.4f", spread),
		}
	}
	if quoteShares > 0 && cfg.MinPolyDepthMult > 0 {
		needShares := quoteShares * cfg.MinPolyDepthMult
		if snap.BestAskSz+1e-9 < needShares {
			return HealthCheckResult{
				Healthy: false,
				Reason:  fmt.Sprintf("poly_depth_shares_low_%.2f<%.2f", snap.BestAskSz, needShares),
			}
		}
	}
	depthUSDC := snap.BestAskSz * snap.BestAsk
	if cfg.MinPolyDepthUSDC > 0 && depthUSDC+1e-9 < cfg.MinPolyDepthUSDC {
		return HealthCheckResult{
			Healthy: false,
			Reason:  fmt.Sprintf("poly_depth_usdc_low_%.2f<%.2f", depthUSDC, cfg.MinPolyDepthUSDC),
		}
	}
	return HealthCheckResult{Healthy: true, Reason: "ok"}
}

// ApplyPostOnlyGuard Maker/PostOnly 交叉保护：买价必须严格低于 SX 对手卖一，
// 否则交易所会拒单（would cross）。无 SX 盘口时先放行，待盘口到达后再拦截。
func ApplyPostOnlyGuard(desired DesiredQuote, sxBestAsk float64) DesiredQuote {
	if !desired.Valid {
		return desired
	}
	if !(sxBestAsk > 0 && sxBestAsk < 1) {
		return desired
	}
	if desired.Price >= sxBestAsk-1e-12 {
		desired.Valid = false
		desired.Reason = "post_only_would_cross"
	}
	return desired
}

// DecideQuoteAction 核心非对称挂/撤/改决策器：
//   - 盘口不健康 / 目标无效：有活跃挂单立刻 URGENT CANCEL；无挂单则 NOOP。
//   - 危险方向（desired.Price < active.Price，说明 Poly 涨价压缩利润）：0 延迟 URGENT REPLACE。
//   - 安全方向（desired.Price > active.Price，说明 Poly 跌价利润更厚）：受 safe_reprice_cooldown_ms + min_reprice_tick 节流。
func DecideQuoteAction(active *ActiveQuote, desired DesiredQuote, health HealthCheckResult, now time.Time, cfg Config) QuoteDecision {
	if !health.Healthy {
		if active != nil {
			return QuoteDecision{Action: ActionCancel, Urgent: true, Reason: health.Reason}
		}
		return QuoteDecision{Action: ActionNoop, Reason: health.Reason}
	}
	if !desired.Valid {
		if active != nil {
			return QuoteDecision{Action: ActionCancel, Urgent: true, Reason: desired.Reason}
		}
		return QuoteDecision{Action: ActionNoop, Reason: desired.Reason}
	}
	if active == nil {
		return QuoteDecision{Action: ActionPlace, Urgent: false, Reason: "new_quote"}
	}

	diff := desired.Price - active.Price
	// 1. 危险方向：新安全价低于当前挂单价（Poly 涨价），任何微幅越界（>= sx_odds_step/2）立刻急改，不等冷却！
	dangerEps := math.Max(1e-6, cfg.SxOddsStep*0.5)
	if diff <= -dangerEps {
		return QuoteDecision{Action: ActionReplace, Urgent: true, Reason: "danger_poly_ask_rose"}
	}

	// 2. 安全方向：新安全价高于当前挂单价（Poly 降价，当前挂单反而更赚），防抖 + 冷却再提价抢排队
	minTick := math.Max(cfg.MinRepriceTick, cfg.SxOddsStep)
	if diff >= minTick-1e-9 {
		lastTouch := active.LastRepricedAt
		if lastTouch.IsZero() {
			lastTouch = active.PlacedAt
		}
		if now.Sub(lastTouch) >= cfg.SafeRepriceCooldown() {
			return QuoteDecision{Action: ActionReplace, Urgent: false, Reason: "safe_reprice_up"}
		}
		return QuoteDecision{Action: ActionNoop, Reason: "safe_reprice_cooldown"}
	}

	return QuoteDecision{Action: ActionNoop, Reason: "within_band"}
}
