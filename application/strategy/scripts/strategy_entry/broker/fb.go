package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// FBOutcomeConfig is the market_outcome.config JSON for FB legs.
type FBOutcomeConfig struct {
	MatchID     int64       `json:"match_id"`
	LeagueID    int64       `json:"league_id"`
	MarketID    int64       `json:"market_id"`
	MarketType  int         `json:"market_type"`
	Period      int         `json:"period"`
	Selection   int         `json:"selection_type"`
	Line        string      `json:"line"`
	DecimalOdds json.Number `json:"decimal_odds"`
}

// FBSendOpts tunes a single fb_browser_executor place-bet call.
type FBSendOpts struct {
	ArbOppNo   string
	MapKey     string
	DryRun     bool
	DeadlineMS int64
	MinOdds    float64
}

// ParseFBOutcomeConfig reads FB routing fields from market_outcome.config.
func ParseFBOutcomeConfig(oc *persistententity.MarketOutcome) (FBOutcomeConfig, error) {
	if oc == nil || oc.Config == nil || strings.TrimSpace(*oc.Config) == "" {
		return FBOutcomeConfig{}, errors.New("fb outcome config is empty")
	}
	var cfg FBOutcomeConfig
	if err := json.Unmarshal([]byte(*oc.Config), &cfg); err != nil {
		return FBOutcomeConfig{}, err
	}
	if cfg.MatchID <= 0 || cfg.MarketID <= 0 || cfg.Selection <= 0 {
		return FBOutcomeConfig{}, fmt.Errorf("fb config missing match_id/market_id/selection_type")
	}
	if cfg.MarketType <= 0 {
		cfg.MarketType = 1005
	}
	if cfg.Period <= 0 {
		cfg.Period = 1001
	}
	return cfg, nil
}

// SendFB places an FB bet via the persistent browser executor (sim uses dry_run=true).
func SendFB(ctx context.Context, exec httprepo.FBExecutorRepo, oc *persistententity.MarketOutcome, buyYes bool, netQty, impliedProbPx float64, opts FBSendOpts) (watchgroup.SendResult, error) {
	out := watchgroup.SendResult{ClientOrderID: newClientOrderID()}
	if exec == nil {
		return out, errors.New("fb browser executor is not configured")
	}
	if !buyYes {
		return out, errors.New("fb legs only support buyYes")
	}
	if netQty <= 0 {
		return out, errors.New("fb net qty must be positive")
	}
	fbCfg, err := ParseFBOutcomeConfig(oc)
	if err != nil {
		return out, err
	}
	// 最低赔率和本金跟这次要买的价格走。config 里的 decimal_odds 是开跑时的快照，
	// 盘口掉下去之后仍拿它做 98% 底线，注单点开就拒，金额永远填不进去。
	expectedOdds := 0.0
	if impliedProbPx > 0 && impliedProbPx < 1 {
		expectedOdds = 1 / impliedProbPx
	}
	if !(expectedOdds > 1) {
		expectedOdds, _ = fbCfg.DecimalOdds.Float64()
	}
	if !(expectedOdds > 1) {
		return out, errors.New("fb expected decimal odds unknown")
	}
	stake := FBStakeForShares(netQty, expectedOdds)
	if stake <= 0 {
		return out, fmt.Errorf("fb stake from netQty=%.4f / odds=%.4f is zero", netQty, expectedOdds)
	}
	minOdds := opts.MinOdds
	if minOdds <= 0 {
		minOdds = math.Floor(expectedOdds*0.98*100) / 100
	}
	deadline := opts.DeadlineMS
	if deadline <= 0 {
		// 触发后只走已预热注单的亚秒提交；未预热应立刻 SLIP_NOT_READY。
		deadline = 5_000
	}
	req := httpentity.FBPlaceBetReq{
		ClientOrderID:    out.ClientOrderID,
		ArbOppNo:         strings.TrimSpace(opts.ArbOppNo),
		MapKey:           strings.TrimSpace(opts.MapKey),
		LeagueID:         fbCfg.LeagueID,
		MatchID:          fbCfg.MatchID,
		MarketID:         fbCfg.MarketID,
		MarketType:       fbCfg.MarketType,
		Period:           fbCfg.Period,
		SelectionType:    fbCfg.Selection,
		Stake:            stake,
		ExpectedOdds:     expectedOdds,
		MinOdds:          minOdds,
		OddsAcceptPolicy: "HIGHER_ONLY",
		DeadlineMS:       deadline,
		DryRun:           opts.DryRun,
		MatchName:        derefStr(oc.MarketName),
		OutcomeName:      derefStr(oc.OutcomeName),
		LeagueName:       derefStr(oc.Competition),
	}
	resp, err := exec.PlaceBet(ctx, req)
	if cid := strings.TrimSpace(resp.ClientOrderID); cid != "" {
		out.ClientOrderID = cid
	} else if cid := strings.TrimSpace(req.ClientOrderID); cid != "" {
		out.ClientOrderID = cid
	}
	out.PlatformOrderID = strings.TrimSpace(resp.PlatformOrderID)
	out.Timing = watchgroup.LegTiming{
		PreAPIMS:   resp.Timing.RecvMS,
		ExchangeMS: resp.Timing.ExchangeMS,
		KnownMS:    resp.Timing.KnownMS,
	}
	if err != nil {
		return out, err
	}
	switch strings.ToUpper(strings.TrimSpace(resp.Status)) {
	case "CONFIRMED", "DRY_RUN_READY":
		odds := resp.AcceptedOdds
		if !(odds > 1) {
			odds = expectedOdds
		}
		out.TradePrice = 1 / odds
		stakeFill := resp.AcceptedStake
		if stakeFill <= 0 {
			stakeFill = stake
		}
		fill := FBUSDSharesFromCNYPayout(stakeFill * odds)
		if resp.PotentialPayout > 0 {
			fill = FBUSDSharesFromCNYPayout(resp.PotentialPayout)
		}
		if fill > netQty {
			fill = netQty
		}
		out.Fill = fill
		return out, nil
	case "PENDING_CONFIRM":
		return out, fmt.Errorf("fb order pending confirm: %s", fbReasonWithBoard(resp.RejectReason, fbCfg, oc, resp.AcceptedOdds))
	default:
		reason := strings.TrimSpace(resp.RejectReason)
		if reason == "" {
			reason = strings.TrimSpace(resp.RejectCode)
		}
		if reason == "" {
			reason = resp.Status
		}
		return out, fmt.Errorf("fb bet rejected: %s", fbReasonWithBoard(reason, fbCfg, oc, resp.AcceptedOdds))
	}
}

func fbReasonWithBoard(reason string, cfg FBOutcomeConfig, oc *persistententity.MarketOutcome, odds float64) string {
	reason = strings.TrimSpace(reason)
	if strings.Contains(reason, "盘口 ") {
		return reason
	}
	board := FBBoardLabel(cfg, derefStr(oc.MarketName), derefStr(oc.OutcomeName), odds)
	if reason == "" {
		return board
	}
	return reason + " | " + board
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

// FBBoardLabel 是这场下到哪个盘口，写进拒单原因和通知。
func FBBoardLabel(cfg FBOutcomeConfig, matchName, outcomeName string, odds float64) string {
	if strings.TrimSpace(matchName) == "" {
		matchName = fmt.Sprintf("match=%d", cfg.MatchID)
	}
	sel := "未知"
	switch cfg.Selection {
	case 1:
		sel = "主"
	case 2:
		sel = "客"
	case 3:
		sel = "和"
	}
	if name := strings.TrimSpace(outcomeName); name != "" && name != sel {
		sel = sel + " " + name
	}
	market := "盘口"
	if cfg.MarketType == 1005 {
		market = "胜平负"
	} else if cfg.MarketType > 0 {
		market = fmt.Sprintf("mty=%d", cfg.MarketType)
	}
	line := fmt.Sprintf("比赛 %s 盘口 %s %s market=%d", matchName, market, sel, cfg.MarketID)
	if odds > 1 {
		line += fmt.Sprintf(" @ %.2f", odds)
	}
	return line
}

// FBCNYPerUSD 配置里的 fb_min_stake、max_order_amount 按美元。FB 下单本金是人民币。
// 策略份数和 Poly 同一口径：每份赢了拿 1 美元。FB 人民币兑付 = 份数 × 6.6，本金 = 兑付 / 赔率。
const FBCNYPerUSD = 6.6

// FBStakeCNY 把美元配置换成 FB 下单用的人民币本金。
func FBStakeCNY(usd float64) float64 {
	if !(usd > 0) {
		return 0
	}
	return usd * FBCNYPerUSD
}

// FBStakeForShares 用两位小数人民币本金买够美元兑付份数。赔率 2、6 份时本金是 19.8 元。
func FBStakeForShares(usdShares, odds float64) float64 {
	if !(usdShares > 0) || !(odds > 1) {
		return 0
	}
	cents := math.Ceil(usdShares*FBCNYPerUSD/odds*100 - 1e-9)
	if cents <= 0 {
		return 0
	}
	return cents / 100
}

// FBUSDSharesFromCNYPayout 把 FB 人民币兑付折回和 Poly 相同的份数。
func FBUSDSharesFromCNYPayout(cnyPayout float64) float64 {
	if !(cnyPayout > 0) || math.IsNaN(cnyPayout) || math.IsInf(cnyPayout, 0) {
		return 0
	}
	return cnyPayout / FBCNYPerUSD
}
