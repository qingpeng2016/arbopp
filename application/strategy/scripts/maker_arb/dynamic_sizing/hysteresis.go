package dynamicsizing

import (
	"fmt"
	"math"
	"time"
)

// ActionType 报价控制动作类型（与 maker_arb.QuoteAction 语义一致）。
type ActionType string

const (
	ActionNoop    ActionType = "NOOP"
	ActionPlace   ActionType = "PLACE"
	ActionCancel  ActionType = "CANCEL"
	ActionReplace ActionType = "REPLACE"
)

// Decision 报价状态机输出动作。
type Decision struct {
	Action ActionType
	Urgent bool
	Reason string
}

// ActiveQuoteView 当前摊位已有挂单的关键状态视图。
type ActiveQuoteView struct {
	Price            float64
	Shares           float64
	StakeUSDC        float64
	PolyMaxSignPrice float64
	PlacedAt         time.Time
	LastRepricedAt   time.Time
}

// CheckBasicBookHealth 仅校验盘口基础有效性（不混入新桶深度门槛，确保迟滞决策不被抢先撤单）。
func CheckBasicBookHealth(snap BookSnapshot, feedHealthy bool, feedReason string, cfg Config) (bool, string) {
	if !feedHealthy {
		if feedReason == "" {
			feedReason = "poly_feed_unhealthy"
		}
		return false, feedReason
	}
	if snap.UpdatedAt.IsZero() {
		return false, "poly_book_not_ready"
	}
	asks := snap.EffectiveAsks(cfg.WalkLevels())
	if len(asks) == 0 {
		return false, "poly_ask_empty"
	}
	ask1 := asks[0].Price
	if !(snap.BestBid > 0 && snap.BestBid < 1) || snap.BestBid >= ask1 {
		return false, "poly_bid_invalid_or_crossed"
	}
	if cfg.MaxPolySpread > 0 && (ask1-snap.BestBid) > cfg.MaxPolySpread+1e-9 {
		return false, fmt.Sprintf("poly_spread_wide_%.4f", ask1-snap.BestBid)
	}
	return true, "ok"
}

// DecideQuoteAction 旧单持有校验与新单入场/扩桶分离的 8 级迟滞决策器（v4 第 3.4 节）。
// 注意：调用方应为 holdHardCapInput 排除当前旧单自身的挂单占用，避免旧单自己挤掉自己。
func DecideQuoteAction(
	active *ActiveQuoteView,
	desired BoundBucketQuote,
	snap BookSnapshot,
	holdHardCapInput HardCapInput,
	feedHealthy bool,
	feedReason string,
	now time.Time,
	cfg Config,
) Decision {
	basicOK, basicReason := CheckBasicBookHealth(snap, feedHealthy, feedReason, cfg)

	// 分支 A：无活跃挂单
	if active == nil {
		if !basicOK {
			return Decision{Action: ActionNoop, Reason: basicReason}
		}
		if !desired.Valid {
			return Decision{Action: ActionNoop, Reason: desired.Reason}
		}
		return Decision{Action: ActionPlace, Urgent: false, Reason: "new_quote"}
	}

	// 分支 B：已有活跃挂单 —— 先独立判定“旧单还能不能留”
	// 优先级 1：基础盘口异常或 PostOnly 交叉
	if !basicOK {
		return Decision{Action: ActionCancel, Urgent: true, Reason: basicReason}
	}
	if holdHardCapInput.SXBestAsk > 0 && holdHardCapInput.SXBestAsk < 1 && active.Price >= holdHardCapInput.SXBestAsk-1e-12 {
		if desired.Valid {
			return Decision{Action: ActionReplace, Urgent: true, Reason: "active_post_only_reprice"}
		}
		return Decision{Action: ActionCancel, Urgent: true, Reason: "active_post_only_would_cross"}
	}

	asks := snap.EffectiveAsks(cfg.WalkLevels())
	ask1 := asks[0].Price
	stage := cfg.Stage(holdHardCapInput.IsLive)
	holdMaxSign := active.PolyMaxSignPrice
	if !(holdMaxSign > 0 && holdMaxSign < 1) {
		holdMaxSign = AlignPolyBuyPrice(ask1 + math.Max(0, cfg.PolyFirstHedgeSlippage))
	}

	// 优先级 2：旧单价格危险（按当前实时盘口在绑定限价下重算安全价，若 <= active.Price - step/2 立即急改或急撤）
	// 同时如果当前实时卖一已经高于旧单允许的最高签单价（或导致按实时卖一+滑点反算的价格低于旧单价），也触发急改/急撤。
	curSignRef := AlignPolyBuyPrice(ask1 + math.Max(0, cfg.PolyFirstHedgeSlippage))
	if curSignRef < holdMaxSign {
		// 卖一走低，按当前绑定限价评估不危险；卖一走高则用更高的 curSignRef 触发保护
	}
	evalSignForDanger := math.Max(holdMaxSign, curSignRef)
	if ask1 > holdMaxSign+1e-9 {
		evalSignForDanger = AlignPolyBuyPrice(ask1 + math.Max(0, cfg.PolyFirstHedgeSlippage))
	}
	safeHoldPrice, _, okSafe := ComputeSafeMakerBid(
		evalSignForDanger,
		cfg.PolyTakerFeeCoef,
		cfg.SxMakerFeeRate,
		stage.TargetMargin,
		0,
		cfg.SxOddsStep,
	)
	dangerEps := math.Max(1e-6, cfg.SxOddsStep*0.5)
	if !okSafe || safeHoldPrice <= active.Price-dangerEps {
		if desired.Valid {
			return Decision{Action: ActionReplace, Urgent: true, Reason: "danger_poly_ask_rose"}
		}
		return Decision{Action: ActionCancel, Urgent: true, Reason: "danger_poly_ask_rose_no_desired"}
	}

	// 优先级 3：硬风控越界（如赛前切滚球、剩余敞口缩减、钱包余额不足）
	holdHardCap := ComputeHardCapShares(snap, holdHardCapInput, cfg)
	if active.Shares > holdHardCap+1e-6 {
		if desired.Valid {
			return Decision{Action: ActionReplace, Urgent: true, Reason: "urgent_hard_cap_exceeded"}
		}
		return Decision{Action: ActionCancel, Urgent: true, Reason: "urgent_hard_cap_exceeded_cancel"}
	}

	// 优先级 4：旧单深度跌破急缩线（份额 < 2.0x 或 美元厚度 < min_poly_depth_usdc * 0.7）
	holdDepthShares, holdDepthUSDC, _ := WalkableDepthWithin(asks, holdMaxSign, cfg.WalkLevels())
	needUrgentShares := active.Shares * cfg.UrgentDepthMult()
	minHoldUSDC := cfg.MinPolyDepthUSDC * cfg.HoldUSDCRatio()
	if holdDepthShares+1e-9 < needUrgentShares {
		if desired.Valid {
			return Decision{Action: ActionReplace, Urgent: true, Reason: "urgent_depth_shares_low"}
		}
		return Decision{Action: ActionCancel, Urgent: true, Reason: "urgent_depth_shares_low_cancel"}
	}
	if cfg.MinPolyDepthUSDC > 0 && holdDepthUSDC+1e-9 < minHoldUSDC {
		if desired.Valid {
			return Decision{Action: ActionReplace, Urgent: true, Reason: "urgent_depth_usdc_low"}
		}
		return Decision{Action: ActionCancel, Urgent: true, Reason: "urgent_depth_usdc_low_cancel"}
	}

	// 优先级 5：旧单持有健康且落在迟滞缓冲区 —— 即使新单 desired 无效或落在更小桶，也强制 Noop 不撤不改！
	if !desired.Valid || desired.SXShares < active.Shares-1e-6 {
		return Decision{Action: ActionNoop, Urgent: false, Reason: "hysteresis_hold_zone"}
	}

	lastTouch := active.LastRepricedAt
	if lastTouch.IsZero() {
		lastTouch = active.PlacedAt
	}

	// 优先级 6：安全提价抢排队
	minTick := math.Max(cfg.MinRepriceTick, cfg.SxOddsStep)
	if desired.SXPrice-active.Price >= minTick-1e-9 {
		if now.Sub(lastTouch) >= cfg.SafeRepriceCooldown() {
			return Decision{Action: ActionReplace, Urgent: false, Reason: "safe_reprice_up"}
		}
		return Decision{Action: ActionNoop, Urgent: false, Reason: "safe_reprice_cooldown"}
	}

	// 优先级 7：安全扩桶加量
	sizeUpRatio := cfg.SizeUpMinRatio
	if sizeUpRatio <= 1.0 {
		sizeUpRatio = 1.5
	}
	if desired.SXShares >= active.Shares*sizeUpRatio-1e-9 {
		if now.Sub(lastTouch) >= cfg.SizeUpCooldown() {
			return Decision{Action: ActionReplace, Urgent: false, Reason: "safe_size_up"}
		}
		return Decision{Action: ActionNoop, Urgent: false, Reason: "safe_size_up_cooldown"}
	}

	// 优先级 8：其余情况保持原单排队优先级
	return Decision{Action: ActionNoop, Urgent: false, Reason: "within_band"}
}
