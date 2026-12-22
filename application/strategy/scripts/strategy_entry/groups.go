package strategyentry

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketmap"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// creds 下单身份。在对账协程里刷新，回调里只读。
type creds struct {
	poly          httpentity.PolymarketAccount
	polyOK        bool
	kalshi        httpentity.KalshiAccount
	kalshiOK      bool
	predict       httpentity.PredictAccount
	predictOK     bool
	predictAPIKey string
	predictKeyOK  bool
	sxbet         httpentity.SxbetAccount
	sxbetOK       bool
}

const (
	TaskName                                = "strategy_entry"
	defaultMaxGroups                        = 50
	thresholdMaxCost                        = "binary_yes_no_max_cost"
	thresholdMaxOrderQty                    = "max_order_qty"
	thresholdFBMinStake                     = "fb_min_stake"
	thresholdFBPolySerialMaxCost            = "fb_poly_serial_max_cost"
	thresholdFBPolyEntryMaxShareMismatchPct = "fb_poly_entry_max_share_mismatch_pct"
	thresholdMaxOrderAmount                 = "max_order_amount"
	threshold1X2YesMax                      = "1x2_yes_triple_max_cost"
	threshold1X2NoMax                       = "1x2_no_triple_max_cost"
	// 键名带 _bps 后缀，语义是绝对价格上浮（0.03：0.50→0.53），不是百分比。
	thresholdPredictSlippage      = "predict_polymarket_sxbet_slippage_bps"
	thresholdFillShareMismatchPct = "fill_share_mismatch_pct"
	// 进程内实盘下单次数上限；≤0 表示不限制。仅内存计数，20s reconcile 重读上限。
	thresholdMaxOrderCount       = "max_order_count"
	thresholdStrategySimOrders   = "strategy_sim_orders_enabled"
	thresholdStrategySimMatches  = "strategy_simulation_matches"
	thresholdEnableBinary        = "strategy.enable_binary_yes_no"
	thresholdEnableOneX2Yes      = "strategy.enable_one_x2_yes_triple"
	thresholdEnableOneX2No       = "strategy.enable_one_x2_no_triple"
	thresholdEnableHalf2Leg      = "strategy.enable_one_x2_vs_half_spread_2leg"
	thresholdEnableHalf3Leg      = "strategy.enable_one_x2_vs_half_spread_3leg"
	thresholdEnableNoHalf3Leg    = "strategy.enable_one_x2_no_vs_half_spread_3leg"
	defaultMaxCost               = 0.95
	defaultFBPolySerialMaxCost   = 1.01
	default1X2YesMax             = 0.95
	default1X2NoMax              = 1.90
	defaultMaxOrderQty           = 200.0
	defaultPredictSlippage       = 0.03 // 绝对价格上浮（0.50→0.53）
	defaultFillShareMismatchPct  = 0.01
	defaultMaxOrderCount         = 0 // 0=不限制
	defaultPolySports            = 0.05
	defaultKalshiSports          = 0.07
	defaultPredictSports         = 0.02
	defaultSxbetSports           = 0.01
	configKeyPreEventScanMinutes = "pre_event_scan_minutes"
	defaultPreEventScanMinutes   = 30
	configKeyEndEventScanMinutes = "end_event_scan_minutes"
	defaultEndEventScanMinutes   = 180
)

// Params 5.2 的可配置门槛。手续费按平台和运动放在 fees 里，比较时只读。
type Params struct {
	MaxCost                        float64
	MaxOrderQty                    float64 // 净兑付份额上限。0=不限制，按金额和盘口深度
	OneX2YesMax                    float64
	OneX2NoMax                     float64
	PredictSlippage                float64 // 绝对价格滑点（config …_slippage_bps）：Poly/SX 限价+abs；Predict 反算 API bps
	FillShareMismatchPct           float64 // 下单结果：各平台成交 (max-min)/max 上限（0.01=1%）
	MaxOrderCount                  int64   // 进程实盘下单次数上限；≤0 不限制
	FBMinStake                     float64
	FBPolySerialMaxCost            float64  // FB 成交价与 POLY 最新 ask 的串行总价上限
	FBPolyEntryMaxShareMismatchPct float64  // 活跃配置缺失或为 0 时要求入场份额相同
	MaxOrderAmount                 float64  // 单笔最大投入，美元。0=不限制。Poly 直接比；FB 本金先 ×6.6
	SimOrdersEnabled               bool     // 模拟下单：不调用交易所，落库 FILLED；HEDGE 仍走内网
	SimulationMatches              []string // 比赛级模拟盘匹配词，支持名称、map_key、运动分类
	EnableBinaryYesNo              bool
	EnableOneX2YesTriple           bool
	EnableOneX2NoTriple            bool
	EnableOneX2Half2Leg            bool
	EnableOneX2Half3Leg            bool
	EnableOneX2NoHalf3Leg          bool
	fees                           map[string]float64
}

// defaultParams 库里没有门槛时用的默认值。体育吃单系数按两家现行价目。
func defaultParams() Params {
	return Params{
		MaxCost:              defaultMaxCost,
		FBPolySerialMaxCost:  defaultFBPolySerialMaxCost,
		MaxOrderQty:          defaultMaxOrderQty,
		OneX2YesMax:          default1X2YesMax,
		OneX2NoMax:           default1X2NoMax,
		PredictSlippage:      defaultPredictSlippage,
		FillShareMismatchPct: defaultFillShareMismatchPct,
		MaxOrderCount:        defaultMaxOrderCount,
		EnableBinaryYesNo:    true, EnableOneX2YesTriple: true, EnableOneX2NoTriple: true,
		EnableOneX2Half2Leg: true, EnableOneX2Half3Leg: true, EnableOneX2NoHalf3Leg: true,
		fees: map[string]float64{
			feeKey(appcommon.PlatformPolymarket, "Sports", ""): defaultPolySports,
			feeKey(appcommon.PlatformKalshi, "Sports", ""):     defaultKalshiSports,
			feeKey(appcommon.PlatformPredict, "Sports", ""):    defaultPredictSports,
			feeKey(appcommon.PlatformSxbet, "Sports", ""):      defaultSxbetSports,
		},
	}
}

// Fee 取这场的吃单系数。先运动，再该平台体育默认，最后按平台兜底。
func (p Params) Fee(platform, category, sub string) float64 {
	if p.fees != nil {
		if v, ok := p.fees[feeKey(platform, category, sub)]; ok {
			return v
		}
		if v, ok := p.fees[feeKey(platform, category, "")]; ok {
			return v
		}
		if v, ok := p.fees[feeKey(platform, "", "")]; ok {
			return v
		}
	}
	if strings.EqualFold(platform, appcommon.PlatformKalshi) {
		return defaultKalshiSports
	}
	if strings.EqualFold(platform, appcommon.PlatformSxbet) {
		return defaultSxbetSports
	}
	if strings.EqualFold(category, "Sports") || strings.TrimSpace(category) == "" {
		return defaultPolySports
	}
	return 0
}

func feeKey(platform, category, sub string) string {
	return strings.ToUpper(strings.TrimSpace(platform)) + "|" + strings.TrimSpace(category) + "|" + strings.TrimSpace(sub)
}

// LoadParams 读策略阈值与手续费（回测等非 WS 路径）。
func LoadParams(ctx context.Context, thresholdRepo persistentrepo.ConfigStrategyThresholdRepo, feeRepo persistentrepo.ConfigStrategyFeeRepo) Params {
	e := &Entry{thresholdRepo: thresholdRepo, feeRepo: feeRepo}
	return e.loadParams(ctx)
}

// loadParams 从阈值表读成本上限和数量，从手续费表读各运动系数。
func (e *Entry) loadParams(ctx context.Context) Params {
	p := defaultParams()
	// 门槛仅 config_strategy_threshold；读不到保持 0，不回填代码默认
	p.MaxCost = e.threshold(ctx, thresholdMaxCost)
	p.MaxOrderQty = e.threshold(ctx, thresholdMaxOrderQty)
	p.FBMinStake = e.threshold(ctx, thresholdFBMinStake)
	if v := e.threshold(ctx, thresholdFBPolySerialMaxCost); v > 0 {
		p.FBPolySerialMaxCost = v
	}
	if v := e.threshold(ctx, thresholdFBPolyEntryMaxShareMismatchPct); v > 0 && v < 1 {
		p.FBPolyEntryMaxShareMismatchPct = v
	}
	p.MaxOrderAmount = e.threshold(ctx, thresholdMaxOrderAmount)

	p.OneX2YesMax = e.threshold(ctx, threshold1X2YesMax)
	p.OneX2NoMax = e.threshold(ctx, threshold1X2NoMax)
	if v := e.threshold(ctx, thresholdPredictSlippage); v > 0 {
		if v >= 1 {
			v = 0.99
		}
		p.PredictSlippage = v
	}
	if row, ok := e.thresholdRow(ctx, thresholdFillShareMismatchPct); ok {
		p.FillShareMismatchPct = thresholdNonNegative(row.ConfigValue)
	}
	if row, ok := e.thresholdRow(ctx, thresholdMaxOrderCount); ok {
		v := row.ConfigValue.IntPart()
		if v < 0 {
			v = 0
		}
		p.MaxOrderCount = v
	}
	if row, ok := e.thresholdRow(ctx, thresholdStrategySimOrders); ok {
		p.SimOrdersEnabled = row.ConfigValue.GreaterThanOrEqual(decimal.NewFromFloat(0.5))
	}
	if row, ok := e.thresholdRow(ctx, thresholdStrategySimMatches); ok && row.ConfigText != nil {
		p.SimulationMatches = parseSimulationMatches(*row.ConfigText)
	}
	p.EnableBinaryYesNo = e.strategyEnabled(ctx, thresholdEnableBinary, true)
	p.EnableOneX2YesTriple = e.strategyEnabled(ctx, thresholdEnableOneX2Yes, true)
	p.EnableOneX2NoTriple = e.strategyEnabled(ctx, thresholdEnableOneX2No, true)
	p.EnableOneX2Half2Leg = e.strategyEnabled(ctx, thresholdEnableHalf2Leg, true)
	p.EnableOneX2Half3Leg = e.strategyEnabled(ctx, thresholdEnableHalf3Leg, true)
	p.EnableOneX2NoHalf3Leg = e.strategyEnabled(ctx, thresholdEnableNoHalf3Leg, true)
	p.fees = e.loadFees(ctx, p.fees)
	return p
}

func parseSimulationMatches(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var values []string
	if strings.HasPrefix(raw, "[") {
		_ = json.Unmarshal([]byte(raw), &values)
	} else {
		values = strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '，' })
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.ToLower(strings.TrimSpace(value)); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func simulationMatch(m persistententity.Market, matches []string) bool {
	if len(matches) == 0 {
		return false
	}
	values := []string{m.PlatformMarketID, stringValue(m.Name), stringValue(m.MapKey), stringValue(m.Category), stringValue(m.SubCategory), stringValue(m.SportCN), stringValue(m.Competition), stringValue(m.CompetitionEn)}
	for _, raw := range values {
		value := strings.ToLower(strings.TrimSpace(raw))
		if value == "" {
			continue
		}
		for _, match := range matches {
			if value == match || strings.Contains(value, match) {
				return true
			}
		}
	}
	return false
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (e *Entry) simulationForGroup(g group) bool {
	if e == nil {
		return false
	}
	p := e.Params()
	if p.SimOrdersEnabled {
		return true
	}
	for _, market := range g.MarketsByRowID {
		if simulationMatch(market, p.SimulationMatches) {
			return true
		}
	}
	return false
}

func (e *Entry) simulationForMapKey(mapKey string) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	r := e.watches[strings.TrimSpace(mapKey)]
	e.mu.Unlock()
	if r != nil {
		return e.simulationForGroup(r.group)
	}
	return e.Params().SimOrdersEnabled
}

func (e *Entry) strategyEnabled(ctx context.Context, key string, fallback bool) bool {
	row, ok := e.thresholdRow(ctx, key)
	if !ok {
		return fallback
	}
	return row.ConfigValue.GreaterThanOrEqual(decimal.NewFromFloat(0.5)) && row.Status == 1
}

// loadFees 把启用中的手续费行盖到默认系数上。比较路径只读这份 map。
func (e *Entry) loadFees(ctx context.Context, base map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(base)+8)
	for k, v := range base {
		out[k] = v
	}
	if e.feeRepo == nil {
		return out
	}
	rows, err := e.feeRepo.List(ctx, nil, map[string]interface{}{"status = ?": 1}, "")
	if err != nil {
		return out
	}
	for _, row := range rows {
		coef := row.TakerFeeCoef.InexactFloat64()
		if coef < 0 {
			continue
		}
		out[feeKey(row.Platform, row.Category, row.SubCategory)] = coef
	}
	return out
}

// threshold 读 config_strategy_threshold；无行/禁用/负值 → 0（TEST，不用代码默认）。
func (e *Entry) threshold(ctx context.Context, key string) float64 {
	row, ok := e.thresholdRow(ctx, key)
	if !ok {
		return 0
	}
	return thresholdNonNegative(row.ConfigValue)
}

func (e *Entry) thresholdRow(ctx context.Context, key string) (persistententity.ConfigStrategyThreshold, bool) {
	if e.thresholdRepo == nil {
		return persistententity.ConfigStrategyThreshold{}, false
	}
	row, err := e.thresholdRepo.FindOne(ctx, nil, map[string]interface{}{
		"config_key = ?": key,
		"status = ?":     1,
	}, "")
	if err != nil {
		return persistententity.ConfigStrategyThreshold{}, false
	}
	return row, true
}

func thresholdNonNegative(v decimal.Decimal) float64 {
	f := v.InexactFloat64()
	if f < 0 {
		return 0
	}
	return f
}

type group struct {
	MapKey         string
	Volume         float64
	Outcomes       []persistententity.MarketOutcome
	MarketsByRowID map[uint]persistententity.Market
	FBOutcomeKeys  map[uint]string
}

// LoadMaxGroups 读 config_strategy.strategy_entry.max_groups（与实盘一致）。
func LoadMaxGroups(ctx context.Context, configStrategyRepo persistentrepo.ConfigStrategyRepo) int {
	if configStrategyRepo == nil {
		return defaultMaxGroups
	}
	cfg, err := configStrategyRepo.FindOne(ctx, nil, map[string]interface{}{
		"group_name = ?": marketmap.ConfigGroupStrategyEntry,
		"item_key = ?":   marketmap.ConfigKeyMaxGroups,
		"is_enabled = ?": 1,
	}, "")
	if err != nil {
		if err != gorm.ErrRecordNotFound {
			notification.SendErrorLog(ctx, "strategy_entry-max-groups-read-failed", zap.Error(err))
		}
		return defaultMaxGroups
	}
	return marketmap.ParseMaxGroups(cfg.ItemValue, defaultMaxGroups)
}

// loadMaxGroups 读 config_strategy.strategy_entry.max_groups。
func (e *Entry) loadMaxGroups(ctx context.Context) int {
	return LoadMaxGroups(ctx, e.configStrategyRepo)
}

// LoadPreEventScanMinutes 读 config_strategy.strategy_entry.pre_event_scan_minutes。
func LoadPreEventScanMinutes(ctx context.Context, configStrategyRepo persistentrepo.ConfigStrategyRepo) int {
	preEventScanMinutes := defaultPreEventScanMinutes
	if configStrategyRepo == nil {
		return preEventScanMinutes
	}
	cfg, err := configStrategyRepo.FindOne(ctx, nil, map[string]interface{}{
		"group_name = ?": marketmap.ConfigGroupStrategyEntry,
		"item_key = ?":   configKeyPreEventScanMinutes,
		"is_enabled = ?": 1,
	}, "")
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			notification.SendErrorLog(ctx, "strategy_entry-pre-event-scan-minutes-read-failed", zap.Error(err))
		}
		return preEventScanMinutes
	}
	n, err := strconv.Atoi(strings.TrimSpace(cfg.ItemValue))
	if err != nil {
		return preEventScanMinutes
	}
	return n
}

// LoadEndEventScanMinutes 读 config_strategy.strategy_entry.end_event_scan_minutes。
func LoadEndEventScanMinutes(ctx context.Context, configStrategyRepo persistentrepo.ConfigStrategyRepo) int {
	endEventScanMinutes := defaultEndEventScanMinutes
	if configStrategyRepo == nil {
		return endEventScanMinutes
	}
	cfg, err := configStrategyRepo.FindOne(ctx, nil, map[string]interface{}{
		"group_name = ?": marketmap.ConfigGroupStrategyEntry,
		"item_key = ?":   configKeyEndEventScanMinutes,
		"is_enabled = ?": 1,
	}, "")
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			notification.SendErrorLog(ctx, "strategy_entry-end-event-scan-minutes-read-failed", zap.Error(err))
		}
		return endEventScanMinutes
	}
	n, err := strconv.Atoi(strings.TrimSpace(cfg.ItemValue))
	if err != nil {
		return endEventScanMinutes
	}
	return n
}

// WatchGroupCounts 与 strategy_entry.loadGroups 同源的场次计数（stat_collect / 心跳应对场次）。
type WatchGroupCounts struct {
	Matched   int // 合规且有 outcome、在开赛扫描窗内，未截 max_groups
	Watchable int // 按成交额取前 max_groups，应对监控组数
	MaxGroups int // 当前 max_groups 配置
}

// CountWatchGroups 与 loadGroups 同口径计数（不加载完整 outcomes 连接，仅统计）。
func CountWatchGroups(ctx context.Context, d WatchGroupDeps) (WatchGroupCounts, error) {
	list, matched, err := loadWatchGroups(ctx, d, false)
	if err != nil {
		return WatchGroupCounts{}, err
	}
	return WatchGroupCounts{
		Matched:   matched,
		Watchable: len(list),
		MaxGroups: LoadMaxGroups(ctx, d.ConfigStrategyRepo),
	}, nil
}

// WatchGroupDeps loadGroups 所需仓储。
type WatchGroupDeps struct {
	MarketRepo         persistentrepo.MarketRepo
	OutcomeRepo        persistentrepo.MarketOutcomeRepo
	ConfigStrategyRepo persistentrepo.ConfigStrategyRepo
	PlatformRepo       persistentrepo.PlatformRepo
	ThresholdRepo      persistentrepo.ConfigStrategyThresholdRepo
	IncludeFB          bool
}

var marketEventTimeLayouts = []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05Z"}

func parseMarketEventTimeUTC(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range marketEventTimeLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// MapKeyWithinPreEventScan 同 map_key 下是否纳入扫描（strategy_entry / stat_collect 同源）。
// preEventScanMinutes>0：最早 event_start_time <= now+N（UTC）；0 不按开赛滤。
// endEventScanMinutes>0：event_end_time 有值则须 end+N>now（UTC）；空则不滤；0 不按结束滤。
func MapKeyWithinPreEventScan(rows []persistententity.Market, now time.Time, preEventScanMinutes, endEventScanMinutes int) bool {
	nowU := now.UTC()
	if preEventScanMinutes > 0 {
		var start time.Time
		hasStart := false
		for i := range rows {
			if rows[i].EventStartTime == nil {
				continue
			}
			t, ok := parseMarketEventTimeUTC(*rows[i].EventStartTime)
			if !ok {
				continue
			}
			if !hasStart || t.Before(start) {
				start, hasStart = t, true
			}
		}
		if !hasStart {
			return false
		}
		if start.After(nowU.Add(time.Duration(preEventScanMinutes) * time.Minute)) {
			return false
		}
	}
	if endEventScanMinutes > 0 {
		grace := time.Duration(endEventScanMinutes) * time.Minute
		for i := range rows {
			if rows[i].EventEndTime == nil {
				continue
			}
			end, ok := parseMarketEventTimeUTC(*rows[i].EventEndTime)
			if !ok {
				continue
			}
			if !end.Add(grace).After(nowU) {
				return false
			}
		}
	}
	return true
}

func mapKeyWithinPreEventScan(rows []persistententity.Market, now time.Time, preEventScanMinutes, endEventScanMinutes int) bool {
	return MapKeyWithinPreEventScan(rows, now, preEventScanMinutes, endEventScanMinutes)
}

func runnableKeysFromFixtures(ctx context.Context, fixtures map[uint]persistententity.Market, alertBadKeys bool, now time.Time, preEventScanMinutes, endEventScanMinutes int) map[string]struct{} {
	rowsByKey := map[string][]persistententity.Market{}
	for _, fx := range fixtures {
		if fx.MapKey == nil || fx.MapVerified != 1 {
			continue
		}
		k := strings.TrimSpace(*fx.MapKey)
		if k == "" {
			continue
		}
		rowsByKey[k] = append(rowsByKey[k], fx)
	}
	runnableKeys := map[string]struct{}{}
	for k, rows := range rowsByKey {
		if dup, plat, ids := marketmap.MapKeyDuplicatePlatform(rows); dup {
			if alertBadKeys {
				alertMapKeyBad(ctx, "dup", k, plat, ids)
			}
			continue
		}
		if !marketmap.MapKeyHasTwoPlatforms(rows) {
			continue
		}
		if !mapKeyWithinPreEventScan(rows, now, preEventScanMinutes, endEventScanMinutes) {
			continue
		}
		runnableKeys[k] = struct{}{}
	}
	return runnableKeys
}

// loadWsStagger 读 config_strategy.strategy_entry.ws_connect_stagger_ms（毫秒）。
func (e *Entry) loadWsStagger(ctx context.Context) marketmap.WsStaggerMs {
	def := marketmap.WsStaggerMs{MinMs: marketmap.DefaultWsStaggerMinMs, MaxMs: marketmap.DefaultWsStaggerMaxMs}
	if e.configStrategyRepo == nil {
		return def
	}
	cfg, err := e.configStrategyRepo.FindOne(ctx, nil, map[string]interface{}{
		"group_name = ?": marketmap.ConfigGroupStrategyEntry,
		"item_key = ?":   marketmap.ConfigKeyWsConnectStaggerMs,
		"is_enabled = ?": 1,
	}, "")
	if err != nil {
		if err != gorm.ErrRecordNotFound {
			notification.SendErrorLog(ctx, "strategy_entry-ws-stagger-read-failed", zap.Error(err))
		}
		return def
	}
	return marketmap.ParseWsStaggerMs(cfg.ItemValue)
}

// loadGroups 取出已核对场次，按成交额留下最多 max_groups 组（config_strategy）。
func (e *Entry) loadGroups(ctx context.Context) ([]group, int, error) {
	d := WatchGroupDeps{
		MarketRepo:         e.marketRepo,
		OutcomeRepo:        e.outcomeRepo,
		ConfigStrategyRepo: e.configStrategyRepo,
		PlatformRepo:       e.platformRepo,
		ThresholdRepo:      e.thresholdRepo,
		IncludeFB:          e.fb != nil,
	}
	return loadWatchGroups(ctx, d, true)
}

func loadWatchGroups(ctx context.Context, d WatchGroupDeps, alertBadKeys bool) ([]group, int, error) {
	filter, err := loadWatchCategoryFilter(ctx, d.ThresholdRepo)
	if err != nil {
		return nil, 0, err
	}
	names, err := loadWatchCategoryNames(ctx, d.ConfigStrategyRepo)
	if err != nil {
		return nil, 0, err
	}
	fixtures, err := marketmap.LoadVerifiedFixturesForStrategy(ctx, d.MarketRepo, d.PlatformRepo, d.IncludeFB)
	if err != nil {
		return nil, 0, err
	}
	for id, fixture := range fixtures {
		if !filter.allows(fixture) || !watchCategoryNamesAllow(names, fixture) {
			delete(fixtures, id)
		}
	}
	if d.OutcomeRepo == nil || len(fixtures) == 0 {
		return nil, 0, nil
	}
	preEventScanMinutes := LoadPreEventScanMinutes(ctx, d.ConfigStrategyRepo)
	endEventScanMinutes := LoadEndEventScanMinutes(ctx, d.ConfigStrategyRepo)
	runnableKeys := runnableKeysFromFixtures(ctx, fixtures, alertBadKeys, time.Now().UTC(), preEventScanMinutes, endEventScanMinutes)
	raw, err := loadGroupOutcomes(ctx, d.OutcomeRepo, fixtures, runnableKeys)
	if err != nil {
		return nil, 0, err
	}

	// 获取所有市场的outcomes盘口信息（多平台的）
	outcomes := marketmap.FilterOutcomesUnderVerifiedFixtures(raw, fixtures)
	byKey := map[string]*group{}

	for _, fx := range fixtures {
		if fx.MapKey == nil {
			continue
		}
		k := strings.TrimSpace(*fx.MapKey)
		if k == "" || fx.MapVerified != 1 {
			continue
		}
		if _, ok := runnableKeys[k]; !ok {
			continue
		}
		g := byKey[k]
		if g == nil {
			g = &group{MapKey: k}
			byKey[k] = g
		}
		if fx.VolumeTotal != nil {
			g.Volume += *fx.VolumeTotal
		}
	}

	for i := range outcomes {
		oc := outcomes[i]
		fx, ok := fixtures[oc.MarketRowID]
		if !ok || fx.MapKey == nil {
			continue
		}
		k := strings.TrimSpace(*fx.MapKey)
		if _, ok := runnableKeys[k]; !ok {
			continue
		}
		if oc.MapKey == nil || strings.TrimSpace(*oc.MapKey) == "" {
			mk := k
			oc.MapKey = &mk
		}
		g := byKey[k]
		if g == nil {
			continue
		}
		g.Outcomes = append(g.Outcomes, oc)
		if g.MarketsByRowID == nil {
			g.MarketsByRowID = make(map[uint]persistententity.Market)
		}
		g.MarketsByRowID[oc.MarketRowID] = fx
	}
	list := make([]group, 0, len(byKey))
	for _, g := range byKey {
		hadFB := prepareFBOutcomes(g)
		if len(g.Outcomes) == 0 || (hadFB && !hasTwoOutcomePlatforms(g.Outcomes)) {
			continue
		}
		list = append(list, *g)
	}
	sortGroups(list)
	matched := len(list)
	limit := LoadMaxGroups(ctx, d.ConfigStrategyRepo)
	if len(list) > limit {
		list = list[:limit]
	}
	return list, matched, nil
}

// sortGroups 成交额高的排前面，相同则按 map_key。
func sortGroups(list []group) {
	for i := 1; i < len(list); i++ {
		j := i
		for j > 0 && groupLess(list[j], list[j-1]) {
			list[j], list[j-1] = list[j-1], list[j]
			j--
		}
	}
}

// groupLess 比较两组谁该排前面。
func groupLess(a, b group) bool {
	if a.Volume == b.Volume {
		return a.MapKey < b.MapKey
	}
	return a.Volume > b.Volume
}

// signature 把一组盘口拼成签名，用来判断要不要换掉这组连接。
func signature(g group) string {
	parts := make([]string, 0, len(g.Outcomes))
	for _, oc := range g.Outcomes {
		part := strings.Join([]string{oc.Platform, oc.PlatformMarketOutcomeID, oc.YesTokenID, oc.NoTokenID}, "|")
		if key := g.FBOutcomeKeys[oc.ID]; key != "" {
			part += "|" + key
		}
		parts = append(parts, part)
	}
	for i := 1; i < len(parts); i++ {
		j := i
		for j > 0 && parts[j] < parts[j-1] {
			parts[j], parts[j-1] = parts[j-1], parts[j]
			j--
		}
	}
	return strings.Join(parts, ",")
}

var mapKeyBadOnce sync.Map

func alertMapKeyBad(ctx context.Context, kind, mapKey, platform string, marketIDs []uint) {
	key := kind + "|" + mapKey + "|" + platform
	if _, loaded := mapKeyBadOnce.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	ids := make([]string, 0, len(marketIDs))
	for _, id := range marketIDs {
		ids = append(ids, strconv.FormatUint(uint64(id), 10))
	}
	msg := "strategy_entry-map-key-dup-platform"
	if kind != "dup" {
		msg = "strategy_entry-map-key-bad"
	}
	notification.SendErrorLog(ctx, msg,
		zap.String("map_key", mapKey),
		zap.String("platform", platform),
		zap.String("reason", kind),
		zap.Strings("market_ids", ids))
}

// refreshCreds 每家取一条 ACTIVE 账号，供发单时直接使用。
func (e *Entry) refreshCreds(ctx context.Context) {
	c := creds{}
	if e.accountRepo == nil {
		e.credBox.Store(c)
		return
	}
	_, list, err := e.accountRepo.List(ctx, nil, map[string]interface{}{
		"status = ?": "ACTIVE",
	}, "id asc", "")
	if err != nil {
		return
	}
	for i := range list {
		a := list[i]
		switch strings.ToUpper(strings.TrimSpace(a.Platform)) {
		case appcommon.PlatformKalshi:
			if c.kalshiOK {
				continue
			}
			acc, ok := kalshiCred(a)
			if !ok {
				continue
			}
			c.kalshi = acc
			c.kalshiOK = true
		case appcommon.PlatformPolymarket:
			if c.polyOK {
				continue
			}
			acc, ok := polyCred(a)
			if !ok {
				continue
			}
			c.poly = acc
			c.polyOK = true
		case appcommon.PlatformPredict:
			if k := deref(a.APIKey); k != "" && !c.predictKeyOK {
				c.predictAPIKey = k
				c.predictKeyOK = true
			}
			if c.predictOK {
				continue
			}
			if acc, ok := predictCred(a); ok {
				c.predict = acc
				c.predictOK = true
				if !c.predictKeyOK && acc.APIKey != "" {
					c.predictAPIKey = acc.APIKey
					c.predictKeyOK = true
				}
			}
		case appcommon.PlatformSxbet:
			if c.sxbetOK {
				continue
			}
			if acc, ok := sxbetCred(a); ok {
				c.sxbet = acc
				c.sxbetOK = true
			}
		}
	}
	e.credBox.Store(c)
}

// credsNow 读当前账号。发单路径只读这份，不查库。
func (e *Entry) credsNow() creds {
	v := e.credBox.Load()
	if v == nil {
		return creds{}
	}
	return v.(creds)
}

// polyCred 拼出 Polymarket 下单身份。密钥或地址缺了就不可用。
func polyCred(a persistententity.Account) (httpentity.PolymarketAccount, bool) {
	sig := 0
	if a.SignatureType != nil {
		sig = *a.SignatureType
	}
	acc := httpentity.PolymarketAccount{
		APIKey:        deref(a.APIKey),
		APISecret:     deref(a.APISecretEnc),
		APIPassphrase: deref(a.APIPassphraseEnc),
		EOAAddress:    deref(a.EoaAddress),
		ProxyAddress:  deref(a.ProxyAddress),
		PrivateKey:    deref(a.PrivateKeyEnc),
		SignatureType: sig,
	}
	if acc.APIKey == "" || acc.APISecret == "" || acc.APIPassphrase == "" || acc.PrivateKey == "" {
		return acc, false
	}
	if acc.ProxyAddress == "" && acc.EOAAddress == "" {
		return acc, false
	}
	return acc, true
}

// predictCred Predict 发单：api_key + 私钥；proxy_address 为 Predict 智能账户（可选）。
func predictCred(a persistententity.Account) (httpentity.PredictAccount, bool) {
	acc := httpentity.PredictAccount{
		APIKey:         deref(a.APIKey),
		PrivateKey:     deref(a.PrivateKeyEnc),
		PredictAccount: deref(a.ProxyAddress),
		EOAAddress:     deref(a.EoaAddress),
	}
	if acc.APIKey == "" || acc.PrivateKey == "" {
		return acc, false
	}
	return acc, true
}

// kalshiCred 拼出 Kalshi 签名身份。key 或私钥缺了就不可用。
func kalshiCred(a persistententity.Account) (httpentity.KalshiAccount, bool) {
	acc := httpentity.KalshiAccount{
		KeyID:      deref(a.APIKey),
		PrivateKey: deref(a.APISecretEnc),
		Passphrase: deref(a.APIPassphraseEnc),
	}
	if acc.KeyID == "" || acc.PrivateKey == "" {
		return acc, false
	}
	return acc, true
}

// sxbetCred SX Bet 发单：api_key + 私钥（EOA）+ 已部署 proxy（官方要求，无 proxy 拒单）。
func sxbetCred(a persistententity.Account) (httpentity.SxbetAccount, bool) {
	acc := httpentity.SxbetAccount{
		APIKey:       deref(a.APIKey),
		PrivateKey:   deref(a.PrivateKeyEnc),
		EOAAddress:   deref(a.EoaAddress),
		ProxyAddress: deref(a.ProxyAddress),
	}
	if acc.APIKey == "" || acc.PrivateKey == "" || acc.ProxyAddress == "" {
		return acc, false
	}
	return acc, true
}

// deref 取出字符串并去掉空白。空指针当空串。
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}
