package dynamicsizing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Config 动态份额与多档深度子策略配置（对应 docs/maker_arb/01-动态份额与多档深度算法设计.md v4）。
// 线上统一以单个 config_strategy_marker 行（config_key='dynamic_sizing_config', value_type='JSON'）存储于 config_text。
type Config struct {
	// Enabled 开启后启用动态分桶、多档遍历、四态原子预留与分离迟滞；实盘与模拟盘均生效。
	Enabled bool `json:"enabled"`

	// 模拟盘虚拟双链钱包余额（仅在 SimMode=true 时作为钱包余额来源，便于模拟盘完整验证动态份额与并发预留）。
	SimSXWalletUSDC   float64 `json:"sim_sx_wallet_usdc"`
	SimPolyWalletUSDC float64 `json:"sim_poly_wallet_usdc"`

	// P0-2 / P0-5 第一枪绑定滑点、第二枪止损补腿与 <$1 碎单分流参数。
	PolyFirstHedgeSlippage  float64 `json:"poly_first_hedge_slippage"`
	SecondLegMaxSlippage    float64 `json:"second_leg_max_slippage"`
	SecondLegMaxLossUSDC    float64 `json:"second_leg_max_loss_usdc"`
	DustRoundupMaxExtraUSDC float64 `json:"dust_roundup_max_extra_usdc"`
	DustRoundupMaxLossUSDC  float64 `json:"dust_roundup_max_loss_usdc"`
	DustMaxUnhedgedLossUSDC float64 `json:"dust_max_unhedged_loss_usdc"`

	// 赛前 / 滚球硬风控上限。
	PreMaxQuoteShares    float64 `json:"pre_max_quote_shares"`
	LiveMaxQuoteShares   float64 `json:"live_max_quote_shares"`
	PreMaxSXStakeUSDC    float64 `json:"pre_max_sx_stake_usdc"`
	LiveMaxSXStakeUSDC   float64 `json:"live_max_sx_stake_usdc"`
	PreMaxPolyHedgeUSDC  float64 `json:"pre_max_poly_hedge_usdc"`
	LiveMaxPolyHedgeUSDC float64 `json:"live_max_poly_hedge_usdc"`

	// 现金缓冲与在途杠杆（15% 为禁止普通挂单占用的应急缓冲金；leverage=1.0 为全额原子预留）。
	CashBalanceSafetyRatio float64 `json:"cash_balance_safety_ratio"`
	MinPolyEmergencyUSDC   float64 `json:"min_poly_emergency_usdc"`
	MaxRestingPolyLeverage float64 `json:"max_resting_poly_leverage"`

	// 多档深度遍历与迟滞防抖参数。
	PreDepthSafetyMult    float64   `json:"pre_depth_safety_mult"`
	LiveDepthSafetyMult   float64   `json:"live_depth_safety_mult"`
	UrgentDepthSafetyMult float64   `json:"urgent_depth_safety_mult"`
	HoldDepthUSDCRatio    float64   `json:"hold_depth_usdc_ratio"`
	PolyBookWalkLevels    int       `json:"poly_book_walk_levels"`
	PolyBookMaxWalkPrice  float64   `json:"poly_book_max_walk_price"`
	MaxWalkPriceSacrifice float64   `json:"max_walk_price_sacrifice"`
	QuoteSizeBuckets      []float64 `json:"quote_size_buckets"`
	SizeUpMinRatio        float64   `json:"size_up_min_ratio"`
	SizeUpCooldownMs      int64     `json:"size_up_cooldown_ms"`

	// 继承自 maker_arb 主配置的基础市场与定价参数（无需写入 JSON，运行时由 EffectiveDynamicSizing 注入）。
	MinQuoteShares        float64 `json:"-"`
	MinPolyDepthUSDC      float64 `json:"-"`
	MaxPolySpread         float64 `json:"-"`
	PreTargetMargin       float64 `json:"-"` // 每份目标净利（$/share）
	LiveTargetMargin      float64 `json:"-"` // 每份目标净利（$/share）
	SxOddsStep            float64 `json:"-"`
	SxMakerFeeRate        float64 `json:"-"`
	PolyTakerFeeCoef      float64 `json:"-"`
	SafeRepriceCooldownMs int64   `json:"-"`
	MinRepriceTick        float64 `json:"-"`
}

// DefaultConfig 返回灰度阶段 A 安全默认值（杠杆 1.0、绑定滑点 0.01、单笔小幅放开）。
func DefaultConfig() Config {
	return Config{
		Enabled:                 false,
		SimSXWalletUSDC:         500.0,
		SimPolyWalletUSDC:       500.0,
		PolyFirstHedgeSlippage:  0.01,
		SecondLegMaxSlippage:    0.03,
		SecondLegMaxLossUSDC:    2.0,
		DustRoundupMaxExtraUSDC: 0.50,
		DustRoundupMaxLossUSDC:  0.20,
		DustMaxUnhedgedLossUSDC: 3.0,
		PreMaxQuoteShares:       15.0,
		LiveMaxQuoteShares:      10.0,
		PreMaxSXStakeUSDC:       15.0,
		LiveMaxSXStakeUSDC:      10.0,
		PreMaxPolyHedgeUSDC:     15.0,
		LiveMaxPolyHedgeUSDC:    10.0,
		CashBalanceSafetyRatio:  0.85,
		MinPolyEmergencyUSDC:    10.0,
		MaxRestingPolyLeverage:  1.0,
		PreDepthSafetyMult:      3.0,
		LiveDepthSafetyMult:     4.0,
		UrgentDepthSafetyMult:   2.0,
		HoldDepthUSDCRatio:      0.70,
		PolyBookWalkLevels:      5,
		PolyBookMaxWalkPrice:    0.015,
		MaxWalkPriceSacrifice:   0.01,
		QuoteSizeBuckets:        []float64{6, 10, 15, 25, 40, 60, 100},
		SizeUpMinRatio:          1.5,
		SizeUpCooldownMs:        12000,
		MinQuoteShares:          6.0,
		MinPolyDepthUSDC:        50.0,
		MaxPolySpread:           0.04,
		PreTargetMargin:         0.02,
		LiveTargetMargin:        0.04,
		SxOddsStep:              0.0025,
		SxMakerFeeRate:          0.0,
		PolyTakerFeeCoef:        0.05,
		SafeRepriceCooldownMs:   2500,
		MinRepriceTick:          0.005,
	}
}

// StageLimits 当前阶段（赛前 / 滚球）生效的份额、本金、深度倍数与目标毛利。
type StageLimits struct {
	MaxQuoteShares  float64
	MaxSXStakeUSDC  float64
	MaxPolyHedgeUSD float64
	DepthSafetyMult float64
	TargetMargin    float64
}

func (c Config) Stage(isLive bool) StageLimits {
	if isLive {
		return StageLimits{
			MaxQuoteShares:  positiveOr(c.LiveMaxQuoteShares, 10),
			MaxSXStakeUSDC:  positiveOr(c.LiveMaxSXStakeUSDC, 10),
			MaxPolyHedgeUSD: positiveOr(c.LiveMaxPolyHedgeUSDC, 10),
			DepthSafetyMult: positiveOr(c.LiveDepthSafetyMult, 4.0),
			TargetMargin:    math.Max(0, c.LiveTargetMargin),
		}
	}
	return StageLimits{
		MaxQuoteShares:  positiveOr(c.PreMaxQuoteShares, 15),
		MaxSXStakeUSDC:  positiveOr(c.PreMaxSXStakeUSDC, 15),
		MaxPolyHedgeUSD: positiveOr(c.PreMaxPolyHedgeUSDC, 15),
		DepthSafetyMult: positiveOr(c.PreDepthSafetyMult, 3.0),
		TargetMargin:    math.Max(0, c.PreTargetMargin),
	}
}

func (c Config) SafetyRatio() float64 {
	if c.CashBalanceSafetyRatio <= 0 || c.CashBalanceSafetyRatio > 1 {
		return 0.85
	}
	return c.CashBalanceSafetyRatio
}

func (c Config) RestingLeverage() float64 {
	if c.MaxRestingPolyLeverage < 1.0 {
		return 1.0
	}
	return c.MaxRestingPolyLeverage
}

func (c Config) UrgentDepthMult() float64 {
	if c.UrgentDepthSafetyMult <= 0 {
		return 2.0
	}
	return c.UrgentDepthSafetyMult
}

func (c Config) HoldUSDCRatio() float64 {
	if c.HoldDepthUSDCRatio <= 0 || c.HoldDepthUSDCRatio > 1 {
		return 0.70
	}
	return c.HoldDepthUSDCRatio
}

func (c Config) WalkLevels() int {
	if c.PolyBookWalkLevels <= 0 {
		return 5
	}
	return c.PolyBookWalkLevels
}

func (c Config) SortedBucketsDesc() []float64 {
	src := c.QuoteSizeBuckets
	if len(src) == 0 {
		src = []float64{6, 10, 15, 25, 40, 60, 100}
	}
	seen := make(map[int64]struct{}, len(src))
	out := make([]float64, 0, len(src))
	for _, b := range src {
		if b <= 0 || math.IsNaN(b) || math.IsInf(b, 0) {
			continue
		}
		key := int64(math.Round(b * 100))
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] > out[j] })
	return out
}

func (c Config) SafeRepriceCooldown() time.Duration {
	if c.SafeRepriceCooldownMs <= 0 {
		return 0
	}
	return time.Duration(c.SafeRepriceCooldownMs) * time.Millisecond
}

func (c Config) SizeUpCooldown() time.Duration {
	if c.SizeUpCooldownMs <= 0 {
		return 12 * time.Second
	}
	return time.Duration(c.SizeUpCooldownMs) * time.Millisecond
}

// configPatch 用于局部 JSON 覆盖：未填写的字段自动沿用 DefaultConfig，同时严禁未知键名静默吞掉拼写错误。
type configPatch struct {
	Enabled                 *bool      `json:"enabled"`
	SimSXWalletUSDC         *float64   `json:"sim_sx_wallet_usdc"`
	SimPolyWalletUSDC       *float64   `json:"sim_poly_wallet_usdc"`
	PolyFirstHedgeSlippage  *float64   `json:"poly_first_hedge_slippage"`
	SecondLegMaxSlippage    *float64   `json:"second_leg_max_slippage"`
	SecondLegMaxLossUSDC    *float64   `json:"second_leg_max_loss_usdc"`
	DustRoundupMaxExtraUSDC *float64   `json:"dust_roundup_max_extra_usdc"`
	DustRoundupMaxLossUSDC  *float64   `json:"dust_roundup_max_loss_usdc"`
	DustMaxUnhedgedLossUSDC *float64   `json:"dust_max_unhedged_loss_usdc"`
	PreMaxQuoteShares       *float64   `json:"pre_max_quote_shares"`
	LiveMaxQuoteShares      *float64   `json:"live_max_quote_shares"`
	PreMaxSXStakeUSDC       *float64   `json:"pre_max_sx_stake_usdc"`
	LiveMaxSXStakeUSDC      *float64   `json:"live_max_sx_stake_usdc"`
	PreMaxPolyHedgeUSDC     *float64   `json:"pre_max_poly_hedge_usdc"`
	LiveMaxPolyHedgeUSDC    *float64   `json:"live_max_poly_hedge_usdc"`
	CashBalanceSafetyRatio  *float64   `json:"cash_balance_safety_ratio"`
	MinPolyEmergencyUSDC    *float64   `json:"min_poly_emergency_usdc"`
	MaxRestingPolyLeverage  *float64   `json:"max_resting_poly_leverage"`
	PreDepthSafetyMult      *float64   `json:"pre_depth_safety_mult"`
	LiveDepthSafetyMult     *float64   `json:"live_depth_safety_mult"`
	UrgentDepthSafetyMult   *float64   `json:"urgent_depth_safety_mult"`
	HoldDepthUSDCRatio      *float64   `json:"hold_depth_usdc_ratio"`
	PolyBookWalkLevels      *int       `json:"poly_book_walk_levels"`
	PolyBookMaxWalkPrice    *float64   `json:"poly_book_max_walk_price"`
	MaxWalkPriceSacrifice   *float64   `json:"max_walk_price_sacrifice"`
	QuoteSizeBuckets        *[]float64 `json:"quote_size_buckets"`
	SizeUpMinRatio          *float64   `json:"size_up_min_ratio"`
	SizeUpCooldownMs        *int64     `json:"size_up_cooldown_ms"`
}

// ParseConfigJSON 解析 dynamic_sizing_config 的 JSON 文本并覆盖到 base 上。
// 规则：
//  1. 严格拒绝未知字段（DisallowUnknownFields），避免库里手滑拼错 key 却无声生效默认值；
//  2. 若 JSON 中显式写了 "enabled" 则以其为准，否则沿用 fallbackEnabled（即 config_value >= 0.5）；
//  3. 仅覆盖 JSON 中出现的字段，省略字段保持 base（DefaultConfig）默认值。
func ParseConfigJSON(raw string, base Config, fallbackEnabled bool) (Config, error) {
	cfg := base
	cfg.Enabled = fallbackEnabled
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return cfg, nil
	}
	var p configPatch
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return base, fmt.Errorf("parse dynamic_sizing_config JSON: %w", err)
	}
	if p.Enabled != nil {
		cfg.Enabled = *p.Enabled
	}
	if p.SimSXWalletUSDC != nil {
		if *p.SimSXWalletUSDC <= 0 {
			return base, fmt.Errorf("sim_sx_wallet_usdc must be > 0")
		}
		cfg.SimSXWalletUSDC = *p.SimSXWalletUSDC
	}
	if p.SimPolyWalletUSDC != nil {
		if *p.SimPolyWalletUSDC <= 0 {
			return base, fmt.Errorf("sim_poly_wallet_usdc must be > 0")
		}
		cfg.SimPolyWalletUSDC = *p.SimPolyWalletUSDC
	}
	if p.PolyFirstHedgeSlippage != nil {
		if *p.PolyFirstHedgeSlippage < 0 || *p.PolyFirstHedgeSlippage >= 0.5 {
			return base, fmt.Errorf("poly_first_hedge_slippage out of [0, 0.5)")
		}
		cfg.PolyFirstHedgeSlippage = *p.PolyFirstHedgeSlippage
	}
	if p.SecondLegMaxSlippage != nil {
		if *p.SecondLegMaxSlippage < 0 || *p.SecondLegMaxSlippage >= 0.5 {
			return base, fmt.Errorf("second_leg_max_slippage out of [0, 0.5)")
		}
		cfg.SecondLegMaxSlippage = *p.SecondLegMaxSlippage
	}
	if p.SecondLegMaxLossUSDC != nil {
		if *p.SecondLegMaxLossUSDC < 0 {
			return base, fmt.Errorf("second_leg_max_loss_usdc must be >= 0")
		}
		cfg.SecondLegMaxLossUSDC = *p.SecondLegMaxLossUSDC
	}
	if p.DustRoundupMaxExtraUSDC != nil {
		if *p.DustRoundupMaxExtraUSDC < 0 {
			return base, fmt.Errorf("dust_roundup_max_extra_usdc must be >= 0")
		}
		cfg.DustRoundupMaxExtraUSDC = *p.DustRoundupMaxExtraUSDC
	}
	if p.DustRoundupMaxLossUSDC != nil {
		if *p.DustRoundupMaxLossUSDC < 0 {
			return base, fmt.Errorf("dust_roundup_max_loss_usdc must be >= 0")
		}
		cfg.DustRoundupMaxLossUSDC = *p.DustRoundupMaxLossUSDC
	}
	if p.DustMaxUnhedgedLossUSDC != nil {
		if *p.DustMaxUnhedgedLossUSDC < 0 {
			return base, fmt.Errorf("dust_max_unhedged_loss_usdc must be >= 0")
		}
		cfg.DustMaxUnhedgedLossUSDC = *p.DustMaxUnhedgedLossUSDC
	}
	if p.PreMaxQuoteShares != nil {
		if *p.PreMaxQuoteShares <= 0 {
			return base, fmt.Errorf("pre_max_quote_shares must be > 0")
		}
		cfg.PreMaxQuoteShares = *p.PreMaxQuoteShares
	}
	if p.LiveMaxQuoteShares != nil {
		if *p.LiveMaxQuoteShares <= 0 {
			return base, fmt.Errorf("live_max_quote_shares must be > 0")
		}
		cfg.LiveMaxQuoteShares = *p.LiveMaxQuoteShares
	}
	if p.PreMaxSXStakeUSDC != nil {
		if *p.PreMaxSXStakeUSDC <= 0 {
			return base, fmt.Errorf("pre_max_sx_stake_usdc must be > 0")
		}
		cfg.PreMaxSXStakeUSDC = *p.PreMaxSXStakeUSDC
	}
	if p.LiveMaxSXStakeUSDC != nil {
		if *p.LiveMaxSXStakeUSDC <= 0 {
			return base, fmt.Errorf("live_max_sx_stake_usdc must be > 0")
		}
		cfg.LiveMaxSXStakeUSDC = *p.LiveMaxSXStakeUSDC
	}
	if p.PreMaxPolyHedgeUSDC != nil {
		if *p.PreMaxPolyHedgeUSDC <= 0 {
			return base, fmt.Errorf("pre_max_poly_hedge_usdc must be > 0")
		}
		cfg.PreMaxPolyHedgeUSDC = *p.PreMaxPolyHedgeUSDC
	}
	if p.LiveMaxPolyHedgeUSDC != nil {
		if *p.LiveMaxPolyHedgeUSDC <= 0 {
			return base, fmt.Errorf("live_max_poly_hedge_usdc must be > 0")
		}
		cfg.LiveMaxPolyHedgeUSDC = *p.LiveMaxPolyHedgeUSDC
	}
	if p.CashBalanceSafetyRatio != nil {
		if *p.CashBalanceSafetyRatio <= 0 || *p.CashBalanceSafetyRatio > 1 {
			return base, fmt.Errorf("cash_balance_safety_ratio must be in (0, 1]")
		}
		cfg.CashBalanceSafetyRatio = *p.CashBalanceSafetyRatio
	}
	if p.MinPolyEmergencyUSDC != nil {
		if *p.MinPolyEmergencyUSDC < 0 {
			return base, fmt.Errorf("min_poly_emergency_usdc must be >= 0")
		}
		cfg.MinPolyEmergencyUSDC = *p.MinPolyEmergencyUSDC
	}
	if p.MaxRestingPolyLeverage != nil {
		if *p.MaxRestingPolyLeverage < 1.0 {
			return base, fmt.Errorf("max_resting_poly_leverage must be >= 1.0")
		}
		cfg.MaxRestingPolyLeverage = *p.MaxRestingPolyLeverage
	}
	if p.PreDepthSafetyMult != nil {
		if *p.PreDepthSafetyMult <= 0 {
			return base, fmt.Errorf("pre_depth_safety_mult must be > 0")
		}
		cfg.PreDepthSafetyMult = *p.PreDepthSafetyMult
	}
	if p.LiveDepthSafetyMult != nil {
		if *p.LiveDepthSafetyMult <= 0 {
			return base, fmt.Errorf("live_depth_safety_mult must be > 0")
		}
		cfg.LiveDepthSafetyMult = *p.LiveDepthSafetyMult
	}
	if p.UrgentDepthSafetyMult != nil {
		if *p.UrgentDepthSafetyMult <= 0 {
			return base, fmt.Errorf("urgent_depth_safety_mult must be > 0")
		}
		cfg.UrgentDepthSafetyMult = *p.UrgentDepthSafetyMult
	}
	if p.HoldDepthUSDCRatio != nil {
		if *p.HoldDepthUSDCRatio <= 0 || *p.HoldDepthUSDCRatio > 1 {
			return base, fmt.Errorf("hold_depth_usdc_ratio must be in (0, 1]")
		}
		cfg.HoldDepthUSDCRatio = *p.HoldDepthUSDCRatio
	}
	if p.PolyBookWalkLevels != nil {
		if *p.PolyBookWalkLevels <= 0 {
			return base, fmt.Errorf("poly_book_walk_levels must be > 0")
		}
		cfg.PolyBookWalkLevels = *p.PolyBookWalkLevels
	}
	if p.PolyBookMaxWalkPrice != nil {
		if *p.PolyBookMaxWalkPrice < 0 || *p.PolyBookMaxWalkPrice >= 0.5 {
			return base, fmt.Errorf("poly_book_max_walk_price out of [0, 0.5)")
		}
		cfg.PolyBookMaxWalkPrice = *p.PolyBookMaxWalkPrice
	}
	if p.MaxWalkPriceSacrifice != nil {
		if *p.MaxWalkPriceSacrifice < 0 || *p.MaxWalkPriceSacrifice >= 0.5 {
			return base, fmt.Errorf("max_walk_price_sacrifice out of [0, 0.5)")
		}
		cfg.MaxWalkPriceSacrifice = *p.MaxWalkPriceSacrifice
	}
	if p.QuoteSizeBuckets != nil {
		arr := *p.QuoteSizeBuckets
		if len(arr) == 0 {
			return base, fmt.Errorf("empty quote_size_buckets")
		}
		clean := make([]float64, 0, len(arr))
		for _, v := range arr {
			if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return base, fmt.Errorf("invalid bucket size %.4f", v)
			}
			clean = append(clean, v)
		}
		sort.Float64s(clean)
		cfg.QuoteSizeBuckets = clean
	}
	if p.SizeUpMinRatio != nil {
		if *p.SizeUpMinRatio < 1.0 {
			return base, fmt.Errorf("size_up_min_ratio must be >= 1.0")
		}
		cfg.SizeUpMinRatio = *p.SizeUpMinRatio
	}
	if p.SizeUpCooldownMs != nil {
		if *p.SizeUpCooldownMs < 0 {
			return base, fmt.Errorf("size_up_cooldown_ms must be >= 0")
		}
		cfg.SizeUpCooldownMs = *p.SizeUpCooldownMs
	}
	return cfg, nil
}

// ParseBucketsJSON 解析 quote_size_buckets JSON 数组，如 "[6,10,15,25,40,60,100]"。
func ParseBucketsJSON(raw string) ([]float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var arr []float64
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return nil, fmt.Errorf("parse quote_size_buckets JSON: %w", err)
	}
	out := make([]float64, 0, len(arr))
	for _, v := range arr {
		if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("invalid bucket size %.4f", v)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty quote_size_buckets")
	}
	sort.Float64s(out)
	return out, nil
}

func positiveOr(v, fallback float64) float64 {
	if v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
		return v
	}
	return fallback
}
