package makerarb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// TaskName 全新独立 Maker 套利脚本名称。
const TaskName = "maker_arb"

// config_strategy_marker 键名常量。
// 其中 max_order_count / strategy_sim_orders_enabled / strategy_watch_categories
// 与 strategy_entry 保持完全一致的语义与解析规则。
const (
	KeyEnabled                 = "enabled"
	KeyMaxOrderCount           = "max_order_count"
	KeySimOrdersEnabled        = "strategy_sim_orders_enabled"
	KeyWatchCategories         = "strategy_watch_categories"
	KeyMaxGroups               = "max_groups"
	KeyPreEventScanMinutes     = "pre_event_scan_minutes"
	KeyEndEventScanMinutes     = "end_event_scan_minutes"
	KeyAllowPreEvent           = "allow_pre_event"
	KeyAllowLiveEvent          = "allow_live_event"
	KeyMaxPolyDelaySec         = "max_poly_delay_sec"
	KeyMaxQuoteShares          = "max_quote_shares"
	KeyMinQuoteShares          = "min_quote_shares"
	KeyMaxQuoteSizeUSDC        = "max_quote_size_usdc" // 兼容旧键名
	KeyQuoteSizeUSDC           = "quote_size_usdc"     // 兼容旧键名
	KeyMinQuoteSizeUSDC        = "min_quote_size_usdc" // 兼容旧键名
	KeyMaxMarketExposureUSDC   = "max_market_exposure_usdc"
	KeyMaxTotalExposureUSDC    = "max_total_exposure_usdc"
	KeyPreTargetMargin         = "pre_target_margin"
	KeyLiveTargetMargin        = "live_target_margin"
	KeySlippageBuffer          = "slippage_buffer"
	KeyHedgeMaxSlippage        = "hedge_max_slippage"
	KeyMinPolyDepthMult        = "min_poly_depth_mult"
	KeyMinPolyDepthUSDC        = "min_poly_depth_usdc"
	KeyMaxPolySpread           = "max_poly_spread"
	KeyPolyStaleMs             = "poly_stale_ms"
	KeySafeRepriceCooldownMs   = "safe_reprice_cooldown_ms"
	KeyMinRepriceTick          = "min_reprice_tick"
	KeySxOddsStep              = "sx_odds_step"
	KeySxMakerFeeRate          = "sx_maker_fee_rate"
	KeyPolyTakerFeeCoef        = "poly_taker_fee_coef"
	KeyHeartbeatTimeoutSec     = "heartbeat_timeout_sec"
	KeyMaxConsecutiveHedgeFail = "max_consecutive_hedge_fail"
	KeyHedgeFailCooldownSec    = "hedge_fail_cooldown_sec"
	KeyReconcileIntervalSec    = "reconcile_interval_sec"

	// 01-动态份额与多档深度子策略（dynamic_sizing）统一 JSON 配置键：
	// value_type='JSON'，config_text 存放完整或局部 JSON（省略字段沿用 DefaultConfig）
	KeyDynamicSizingConfig = "dynamic_sizing_config"
)

// WatchCategoryFilter 类目过滤规则，与 strategy_entry.watchCategoryFilter 语义完全一致。
type WatchCategoryFilter struct {
	ByCategory map[string][]string
}

// Allows 检查市场是否命中监控类目；过滤表为空时放行所有。
func (f WatchCategoryFilter) Allows(category, subCategory string) bool {
	if len(f.ByCategory) == 0 {
		return true
	}
	cat := strings.ToLower(strings.TrimSpace(category))
	sub := strings.ToLower(strings.TrimSpace(subCategory))
	subs, ok := f.ByCategory[cat]
	return ok && (len(subs) == 0 || slices.Contains(subs, sub))
}

// ParseWatchCategoryJSON 解析 strategy_watch_categories 的 JSON 文本（与 strategy_entry 同口径）。
func ParseWatchCategoryJSON(raw string) (WatchCategoryFilter, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return WatchCategoryFilter{}, nil
	}
	var rules map[string][]string
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return WatchCategoryFilter{}, fmt.Errorf("read %s JSON: %w", KeyWatchCategories, err)
	}
	filter := WatchCategoryFilter{ByCategory: make(map[string][]string, len(rules))}
	for category, subs := range rules {
		category = strings.ToLower(strings.TrimSpace(category))
		if _, exists := filter.ByCategory[category]; category == "" || exists {
			return WatchCategoryFilter{}, fmt.Errorf("read %s JSON: empty or repeated category %q", KeyWatchCategories, category)
		}
		cleanSubs := make([]string, len(subs))
		for i, sub := range subs {
			cleanSubs[i] = strings.ToLower(strings.TrimSpace(sub))
			if cleanSubs[i] == "" {
				return WatchCategoryFilter{}, fmt.Errorf("read %s JSON: empty subcategory for %q", KeyWatchCategories, category)
			}
		}
		filter.ByCategory[category] = cleanSubs
	}
	return filter, nil
}

// Config Maker 挂单套利策略全量运行配置（由 config_strategy_marker 热刷新）。
type Config struct {
	Enabled                 bool
	MaxOrderCount           int64 // 进程实盘成交对冲次数上限；<=0 不限制（与 strategy_entry 一致）
	SimOrdersEnabled        bool  // true=模拟盘（与 strategy_entry 一致）
	WatchCategories         WatchCategoryFilter
	MaxGroups               int
	PreEventScanMinutes     int
	EndEventScanMinutes     int
	AllowPreEvent           bool
	AllowLiveEvent          bool
	MaxPolyDelaySec         int // <0 不限制；0=仅0秒盘；1=允许<=1秒盘
	MaxQuoteShares          float64 // 单笔允许最大下单份额（份，仅实盘生效，赛后每份兑付$1）
	MinQuoteShares          float64 // 单笔允许最小下单份额（份，仅实盘生效，低于不挂单）
	MaxMarketExposureUSDC   float64
	MaxTotalExposureUSDC    float64
	PreTargetMargin         float64
	LiveTargetMargin        float64
	SlippageBuffer          float64
	HedgeMaxSlippage        float64
	MinPolyDepthMult        float64
	MinPolyDepthUSDC        float64
	MaxPolySpread           float64
	PolyStaleMs             int64 // 连接静默毫秒数（含 PONG）才撤单；短于 30000 仍按 30000，盘口没变化不撤
	SafeRepriceCooldownMs   int64
	MinRepriceTick          float64
	SxOddsStep              float64
	SxMakerFeeRate          float64
	PolyTakerFeeCoef        float64
	HeartbeatTimeoutSec     int
	MaxConsecutiveHedgeFail int
	HedgeFailCooldownSec    int
	ReconcileIntervalSec    int

	// DynamicSizing 动态份额与多档深度子策略配置（支持模拟盘与实盘）。
	DynamicSizing dynamicsizing.Config
}

// DefaultConfig 默认兜底配置（偏向安全与小资金测试）。
func DefaultConfig() Config {
	return Config{
		Enabled:                 true,
		MaxOrderCount:           20,
		SimOrdersEnabled:        true,
		MaxGroups:               20,
		PreEventScanMinutes:     180,
		EndEventScanMinutes:     180,
		AllowPreEvent:           true,
		AllowLiveEvent:          true,
		MaxPolyDelaySec:         1,
		MaxQuoteShares:          10.0,
		MinQuoteShares:          5.0,
		MaxMarketExposureUSDC:   50.0,
		MaxTotalExposureUSDC:    200.0,
		PreTargetMargin:         0.025,
		LiveTargetMargin:        0.035,
		SlippageBuffer:          0.005,
		HedgeMaxSlippage:        0.03,
		MinPolyDepthMult:        3.0,
		MinPolyDepthUSDC:        50.0,
		MaxPolySpread:           0.04,
		PolyStaleMs:             30000,
		SafeRepriceCooldownMs:   2500,
		MinRepriceTick:          0.005,
		SxOddsStep:              0.0025,
		SxMakerFeeRate:          0.0,
		PolyTakerFeeCoef:        0.05,
		HeartbeatTimeoutSec:     30,
		MaxConsecutiveHedgeFail: 2,
		HedgeFailCooldownSec:    120,
		ReconcileIntervalSec:    20,
		DynamicSizing:           dynamicsizing.DefaultConfig(),
	}
}

// EffectiveDynamicSizing 返回融合主配置基础参数后的动态份额子策略生效配置。
func (c Config) EffectiveDynamicSizing() dynamicsizing.Config {
	ds := c.DynamicSizing
	ds.MinQuoteShares = c.MinQuoteShares
	ds.MinPolyDepthUSDC = c.MinPolyDepthUSDC
	ds.MaxPolySpread = c.MaxPolySpread
	ds.PreTargetMargin = c.PreTargetMargin
	ds.LiveTargetMargin = c.LiveTargetMargin
	ds.SxOddsStep = c.SxOddsStep
	ds.SxMakerFeeRate = c.SxMakerFeeRate
	ds.PolyTakerFeeCoef = c.PolyTakerFeeCoef
	ds.SafeRepriceCooldownMs = c.SafeRepriceCooldownMs
	ds.MinRepriceTick = c.MinRepriceTick
	return ds
}

// polyFeedDownMin 是撤单用的连接静默下限。
// Polymarket 盘口不变时不推 book，只对每 10 秒的 PING 回 PONG。
// 低于两次心跳的阈值会把没变价的挂单反复撤掉再挂上。
const polyFeedDownMin = 30 * time.Second

func (c Config) PolyStaleDuration() time.Duration {
	if c.PolyStaleMs <= 0 {
		return 2 * time.Second
	}
	return time.Duration(c.PolyStaleMs) * time.Millisecond
}

// PolyFeedDownAfter 这条 Poly 连接多久没有任何消息（含 PONG）才撤单。
// 配置短于 polyFeedDownMin 时抬到下限：安静盘口继续挂着。
func (c Config) PolyFeedDownAfter() time.Duration {
	d := c.PolyStaleDuration()
	if d < polyFeedDownMin {
		return polyFeedDownMin
	}
	return d
}

func (c Config) SafeRepriceCooldown() time.Duration {
	if c.SafeRepriceCooldownMs <= 0 {
		return 0
	}
	return time.Duration(c.SafeRepriceCooldownMs) * time.Millisecond
}

func (c Config) ReconcileInterval() time.Duration {
	if c.ReconcileIntervalSec <= 0 {
		return 20 * time.Second
	}
	return time.Duration(c.ReconcileIntervalSec) * time.Second
}

func (c Config) HedgeFailCooldown() time.Duration {
	if c.HedgeFailCooldownSec <= 0 {
		return 120 * time.Second
	}
	return time.Duration(c.HedgeFailCooldownSec) * time.Second
}

// LoadConfig 从 config_strategy_marker 加载所有 status=1 配置并覆盖到默认配置上。
func LoadConfig(ctx context.Context, repo persistentrepo.ConfigStrategyMarkerRepo) (Config, error) {
	cfg := DefaultConfig()
	if repo == nil {
		return cfg, nil
	}
	_, rows, err := repo.List(ctx, nil, map[string]interface{}{"status = ?": 1}, "id asc", "")
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("load config_strategy_marker: %w", err)
	}
	return ApplyConfigRows(cfg, rows)
}

// ApplyConfigRows 把数据库行合并到 Config（便于单测直接构造行测试）。
func ApplyConfigRows(base Config, rows []persistententity.ConfigStrategyMarker) (Config, error) {
	cfg := base
	half := decimal.NewFromFloat(0.5)

	hasMaxSharesKey, hasMinSharesKey, hasMaxQuoteKey := false, false, false
	for _, row := range rows {
		if row.Status != 1 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(row.ConfigKey))
		if k == KeyMaxQuoteShares && row.ConfigValue.InexactFloat64() > 0 {
			hasMaxSharesKey = true
		}
		if k == KeyMinQuoteShares && row.ConfigValue.InexactFloat64() >= 0 {
			hasMinSharesKey = true
		}
		if k == KeyMaxQuoteSizeUSDC && row.ConfigValue.InexactFloat64() > 0 {
			hasMaxQuoteKey = true
		}
	}
	for _, row := range rows {
		if row.Status != 1 {
			continue
		}
		key := strings.TrimSpace(row.ConfigKey)
		val := row.ConfigValue.InexactFloat64()
		switch key {
		case KeyEnabled:
			cfg.Enabled = row.ConfigValue.GreaterThanOrEqual(half)
		case KeyMaxOrderCount:
			v := row.ConfigValue.IntPart()
			if v < 0 {
				v = 0
			}
			cfg.MaxOrderCount = v
		case KeySimOrdersEnabled:
			cfg.SimOrdersEnabled = row.ConfigValue.GreaterThanOrEqual(half)
		case KeyWatchCategories:
			if strings.EqualFold(strings.TrimSpace(row.ValueType), "JSON") {
				txt := derefStr(row.ConfigText)
				if txt == "" {
					cfg.WatchCategories = WatchCategoryFilter{}
				} else {
					f, err := ParseWatchCategoryJSON(txt)
					if err != nil {
						return cfg, err
					}
					cfg.WatchCategories = f
				}
			}
		case KeyMaxGroups:
			if v := int(row.ConfigValue.IntPart()); v > 0 {
				cfg.MaxGroups = v
			}
		case KeyPreEventScanMinutes:
			if v := int(row.ConfigValue.IntPart()); v >= 0 {
				cfg.PreEventScanMinutes = v
			}
		case KeyEndEventScanMinutes:
			if v := int(row.ConfigValue.IntPart()); v >= 0 {
				cfg.EndEventScanMinutes = v
			}
		case KeyAllowPreEvent:
			cfg.AllowPreEvent = row.ConfigValue.GreaterThanOrEqual(half)
		case KeyAllowLiveEvent:
			cfg.AllowLiveEvent = row.ConfigValue.GreaterThanOrEqual(half)
		case KeyMaxPolyDelaySec:
			cfg.MaxPolyDelaySec = int(row.ConfigValue.IntPart())
		case KeyMaxQuoteShares:
			if val > 0 {
				cfg.MaxQuoteShares = val
			}
		case KeyMinQuoteShares:
			if val >= 0 {
				cfg.MinQuoteShares = val
			}
		case KeyMaxQuoteSizeUSDC:
			if !hasMaxSharesKey && val > 0 {
				cfg.MaxQuoteShares = val
			}
		case KeyQuoteSizeUSDC:
			if !hasMaxSharesKey && !hasMaxQuoteKey && val > 0 {
				cfg.MaxQuoteShares = val
			}
		case KeyMinQuoteSizeUSDC:
			if !hasMinSharesKey && val >= 0 {
				cfg.MinQuoteShares = val
			}
		case KeyMaxMarketExposureUSDC:
			if val >= 0 {
				cfg.MaxMarketExposureUSDC = val
			}
		case KeyMaxTotalExposureUSDC:
			if val >= 0 {
				cfg.MaxTotalExposureUSDC = val
			}
		case KeyPreTargetMargin:
			if val >= 0 {
				cfg.PreTargetMargin = val
			}
		case KeyLiveTargetMargin:
			if val >= 0 {
				cfg.LiveTargetMargin = val
			}
		case KeySlippageBuffer:
			if val >= 0 {
				cfg.SlippageBuffer = val
			}
		case KeyHedgeMaxSlippage:
			if val >= 0 && val < 1 {
				cfg.HedgeMaxSlippage = val
			}
		case KeyMinPolyDepthMult:
			if val >= 0 {
				cfg.MinPolyDepthMult = val
			}
		case KeyMinPolyDepthUSDC:
			if val >= 0 {
				cfg.MinPolyDepthUSDC = val
			}
		case KeyMaxPolySpread:
			if val > 0 {
				cfg.MaxPolySpread = val
			}
		case KeyPolyStaleMs:
			if v := row.ConfigValue.IntPart(); v > 0 {
				cfg.PolyStaleMs = v
			}
		case KeySafeRepriceCooldownMs:
			if v := row.ConfigValue.IntPart(); v >= 0 {
				cfg.SafeRepriceCooldownMs = v
			}
		case KeyMinRepriceTick:
			if val >= 0 {
				cfg.MinRepriceTick = val
			}
		case KeySxOddsStep:
			if val > 0 && val < 0.5 {
				cfg.SxOddsStep = val
			}
		case KeySxMakerFeeRate:
			if val >= 0 && val < 0.5 {
				cfg.SxMakerFeeRate = val
			}
		case KeyPolyTakerFeeCoef:
			if val >= 0 && val < 1 {
				cfg.PolyTakerFeeCoef = val
			}
		case KeyHeartbeatTimeoutSec:
			if v := int(row.ConfigValue.IntPart()); v >= 0 && v <= 3600 {
				cfg.HeartbeatTimeoutSec = v
			}
		case KeyMaxConsecutiveHedgeFail:
			if v := int(row.ConfigValue.IntPart()); v >= 0 {
				cfg.MaxConsecutiveHedgeFail = v
			}
		case KeyHedgeFailCooldownSec:
			if v := int(row.ConfigValue.IntPart()); v >= 0 {
				cfg.HedgeFailCooldownSec = v
			}
		case KeyReconcileIntervalSec:
			if v := int(row.ConfigValue.IntPart()); v > 0 {
				cfg.ReconcileIntervalSec = v
			}
		case KeyDynamicSizingConfig:
			if strings.EqualFold(strings.TrimSpace(row.ValueType), "JSON") {
				ds, err := dynamicsizing.ParseConfigJSON(
					derefStr(row.ConfigText),
					dynamicsizing.DefaultConfig(),
					row.ConfigValue.GreaterThanOrEqual(half),
				)
				if err != nil {
					return cfg, err
				}
				cfg.DynamicSizing = ds
			}
		}
	}
	return cfg, nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}
