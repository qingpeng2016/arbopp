package makerarb

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketmap"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

// QuotePair 一组已对齐的「SX Bet 挂单腿 ↔ Polymarket 对冲腿」同赛果配对。
// 约定：
//   - SX BuyYes=true（押 OutcomeOne） ↔ 对冲去 Poly 买 PolyNoTokenID
//   - SX BuyYes=false（押 OutcomeTwo/Not） ↔ 对冲去 Poly 买 PolyYesTokenID
type QuotePair struct {
	MapKey         string
	Category       string
	SubCategory    string
	EventStartTime time.Time
	HasEventStart  bool
	Volume         float64
	GroupKey       string

	SXMarketHash  string
	SXOutcomeID   uint
	SXMarketRowID uint

	PolyConditionID string
	PolyOutcomeID   uint
	PolyMarketRowID uint
	PolyYesTokenID  string
	PolyNoTokenID   string
	PolyNegRisk     bool
	PolyDelaySec    int // 0=无滚球延迟（如NBA），1=1秒，3=3秒
	MarketName      string
	OutcomeName     string
}

// IsLive 判断给定时刻该比赛是否已进入滚球阶段。
func (p QuotePair) IsLive(now time.Time) bool {
	if !p.HasEventStart {
		return false
	}
	return !now.UTC().Before(p.EventStartTime.UTC())
}

// HedgeTokenForSide 返回 SX 某方向成交后，需要去 Polymarket 买入的对冲 token。
func (p QuotePair) HedgeTokenForSide(sxBuyYes bool) (tokenID string, polySide string) {
	if sxBuyYes {
		return p.PolyNoTokenID, "NO"
	}
	return p.PolyYesTokenID, "YES"
}

// AccountCreds SX Bet 与 Polymarket 实盘发单账号凭据。
type AccountCreds struct {
	SX     httpentity.SxbetAccount
	SXOK   bool
	Poly   httpentity.PolymarketAccount
	PolyOK bool
}

var blockedSubCategories = map[string]bool{
	"tennis": true, // 网球退赛规则各交易所口径差异极大，Maker 套利黑名单
}

// IsBlockedSubCategory 检查是否命中结算规则黑名单。
func IsBlockedSubCategory(sub string) bool {
	return blockedSubCategories[strings.ToLower(strings.TrimSpace(sub))]
}

// ReadPolyConfigMeta 从 Polymarket market_outcome.config JSON 提取 negRisk 与滚球延迟秒数。
func ReadPolyConfigMeta(cfg *string) (negRisk bool, delaySec int) {
	if cfg == nil || strings.TrimSpace(*cfg) == "" {
		return false, 0
	}
	var body struct {
		NegRisk      bool    `json:"negRisk"`
		IsNegRisk    *bool   `json:"isNegRisk"`
		SecondsDelay *int    `json:"secondsDelay"`
		TakerDelayMs *int    `json:"takerDelayMs"`
		Trading      *struct {
			SecondsDelay *int `json:"secondsDelay"`
			TakerDelayMs *int `json:"takerDelayMs"`
		} `json:"trading"`
	}
	if err := json.Unmarshal([]byte(*cfg), &body); err != nil {
		return false, 0
	}
	negRisk = body.NegRisk
	if body.IsNegRisk != nil {
		negRisk = *body.IsNegRisk
	}
	if body.TakerDelayMs != nil && *body.TakerDelayMs > 0 {
		delaySec = int(math.Ceil(float64(*body.TakerDelayMs) / 1000.0))
	} else if body.Trading != nil && body.Trading.TakerDelayMs != nil && *body.Trading.TakerDelayMs > 0 {
		delaySec = int(math.Ceil(float64(*body.Trading.TakerDelayMs) / 1000.0))
	} else if body.SecondsDelay != nil && *body.SecondsDelay > 0 {
		delaySec = *body.SecondsDelay
	} else if body.Trading != nil && body.Trading.SecondsDelay != nil && *body.Trading.SecondsDelay > 0 {
		delaySec = *body.Trading.SecondsDelay
	}
	return negRisk, delaySec
}

var eventTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05Z",
}

func parseEventTimeUTC(raw *string) (time.Time, bool) {
	if raw == nil {
		return time.Time{}, false
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range eventTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

type selectedKeyMeta struct {
	mapKey      string
	category    string
	subCategory string
	startTime   time.Time
	hasStart    bool
	volume      float64
	rowIDs      []uint
}

func selectEligibleKeys(fixtures map[uint]persistententity.Market, cfg Config, now time.Time) map[string]selectedKeyMeta {
	nowU := now.UTC()
	byKey := map[string][]persistententity.Market{}
	for _, fx := range fixtures {
		if fx.MapVerified != 1 || fx.MapKey == nil {
			continue
		}
		mk := strings.TrimSpace(*fx.MapKey)
		if mk == "" {
			continue
		}
		if !cfg.WatchCategories.Allows(derefStr(fx.Category), derefStr(fx.SubCategory)) {
			continue
		}
		if IsBlockedSubCategory(derefStr(fx.SubCategory)) {
			continue
		}
		plat := strings.ToUpper(strings.TrimSpace(fx.Platform))
		if plat != appcommon.PlatformSxbet && plat != appcommon.PlatformPolymarket {
			continue
		}
		byKey[mk] = append(byKey[mk], fx)
	}

	metas := make([]selectedKeyMeta, 0, len(byKey))
	for mk, rows := range byKey {
		hasSX, hasPoly := false, false
		var start time.Time
		hasStart := false
		outOfEnd := false
		var vol float64
		var cat, sub string
		rowIDs := make([]uint, 0, len(rows))
		for _, r := range rows {
			p := strings.ToUpper(strings.TrimSpace(r.Platform))
			if p == appcommon.PlatformSxbet {
				hasSX = true
			}
			if p == appcommon.PlatformPolymarket {
				hasPoly = true
			}
			rowIDs = append(rowIDs, r.ID)
			if cat == "" {
				cat = derefStr(r.Category)
			}
			if sub == "" {
				sub = derefStr(r.SubCategory)
			}
			if r.VolumeTotal != nil && *r.VolumeTotal > 0 {
				vol += *r.VolumeTotal
			}
			if t, ok := parseEventTimeUTC(r.EventStartTime); ok {
				if !hasStart || t.Before(start) {
					start, hasStart = t, true
				}
			}
			if cfg.EndEventScanMinutes > 0 {
				if end, ok := parseEventTimeUTC(r.EventEndTime); ok {
					if !end.Add(time.Duration(cfg.EndEventScanMinutes) * time.Minute).After(nowU) {
						outOfEnd = true
					}
				}
			}
		}
		if !hasSX || !hasPoly || outOfEnd {
			continue
		}
		if !cfg.AllowPreEvent && !cfg.AllowLiveEvent {
			continue
		}
		if hasStart {
			isLive := !nowU.Before(start)
			if !isLive && !cfg.AllowPreEvent {
				continue
			}
			if isLive && !cfg.AllowLiveEvent {
				continue
			}
			// 若未填 EventEndTime，以开赛时间 + EndEventScanMinutes 作为赛后退出兜底
			if cfg.EndEventScanMinutes > 0 && !start.Add(time.Duration(cfg.EndEventScanMinutes)*time.Minute).After(nowU) {
				continue
			}
		}
		if cfg.PreEventScanMinutes > 0 {
			if !hasStart {
				continue
			}
			if start.After(nowU.Add(time.Duration(cfg.PreEventScanMinutes) * time.Minute)) {
				continue
			}
		}
		metas = append(metas, selectedKeyMeta{
			mapKey:      mk,
			category:    cat,
			subCategory: sub,
			startTime:   start,
			hasStart:    hasStart,
			volume:      vol,
			rowIDs:      rowIDs,
		})
	}

	sort.Slice(metas, func(i, j int) bool {
		if metas[i].volume == metas[j].volume {
			return metas[i].mapKey < metas[j].mapKey
		}
		return metas[i].volume > metas[j].volume
	})
	if cfg.MaxGroups > 0 && len(metas) > cfg.MaxGroups {
		metas = metas[:cfg.MaxGroups]
	}
	selected := make(map[string]selectedKeyMeta, len(metas))
	for _, m := range metas {
		selected[m.mapKey] = m
	}
	return selected
}

// BuildQuotePairs 从已加载的 market 与 market_outcome 构建过滤后的 SXBET↔POLYMARKET 配对列表。
// 纯内存逻辑，便于单元测试直接验证全部过滤与配对边界。
func BuildQuotePairs(
	fixtures map[uint]persistententity.Market,
	outcomes []persistententity.MarketOutcome,
	cfg Config,
	now time.Time,
) []QuotePair {
	selected := selectEligibleKeys(fixtures, cfg, now)
	if len(selected) == 0 {
		return nil
	}

	// 按 map_key + OutcomeGroupKeyForWatch 配对 SXBET 与 POLYMARKET outcome
	type bucket struct {
		meta selectedKeyMeta
		sx   *persistententity.MarketOutcome
		poly *persistententity.MarketOutcome
		gkey string
	}
	buckets := map[string]*bucket{}
	for i := range outcomes {
		oc := &outcomes[i]
		fx, ok := fixtures[oc.MarketRowID]
		if !ok || fx.MapKey == nil {
			continue
		}
		mk := strings.TrimSpace(*fx.MapKey)
		km, ok := selected[mk]
		if !ok {
			continue
		}
		gkey := marketmap.OutcomeGroupKeyForWatch(oc, mk)
		if gkey == "" {
			continue
		}
		bkKey := mk + "|" + gkey
		b := buckets[bkKey]
		if b == nil {
			b = &bucket{meta: km, gkey: gkey}
			buckets[bkKey] = b
		}
		switch strings.ToUpper(strings.TrimSpace(oc.Platform)) {
		case appcommon.PlatformSxbet:
			if b.sx == nil && strings.TrimSpace(oc.PlatformMarketOutcomeID) != "" {
				b.sx = oc
			}
		case appcommon.PlatformPolymarket:
			if b.poly == nil && strings.TrimSpace(oc.YesTokenID) != "" && strings.TrimSpace(oc.NoTokenID) != "" && oc.YesTokenID != oc.NoTokenID {
				b.poly = oc
			}
		}
	}

	pairs := make([]QuotePair, 0, len(buckets))
	for _, b := range buckets {
		if b.sx == nil || b.poly == nil {
			continue
		}
		negRisk, delaySec := ReadPolyConfigMeta(b.poly.Config)
		// 仅在已配置 max_poly_delay_sec >= 0 时过滤超限市场
		if cfg.MaxPolyDelaySec >= 0 && delaySec > cfg.MaxPolyDelaySec {
			continue
		}
		pairs = append(pairs, QuotePair{
			MapKey:          b.meta.mapKey,
			Category:        b.meta.category,
			SubCategory:     b.meta.subCategory,
			EventStartTime:  b.meta.startTime,
			HasEventStart:   b.meta.hasStart,
			Volume:          b.meta.volume,
			GroupKey:        b.gkey,
			SXMarketHash:    strings.TrimSpace(b.sx.PlatformMarketOutcomeID),
			SXOutcomeID:     b.sx.ID,
			SXMarketRowID:   b.sx.MarketRowID,
			PolyConditionID: strings.TrimSpace(b.poly.PlatformMarketOutcomeID),
			PolyOutcomeID:   b.poly.ID,
			PolyMarketRowID: b.poly.MarketRowID,
			PolyYesTokenID:  strings.TrimSpace(b.poly.YesTokenID),
			PolyNoTokenID:   strings.TrimSpace(b.poly.NoTokenID),
			PolyNegRisk:     negRisk,
			PolyDelaySec:    delaySec,
			MarketName:      derefStr(b.poly.MarketName),
			OutcomeName:     derefStr(b.poly.OutcomeName),
		})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].Volume != pairs[j].Volume {
			return pairs[i].Volume > pairs[j].Volume
		}
		if pairs[i].MapKey != pairs[j].MapKey {
			return pairs[i].MapKey < pairs[j].MapKey
		}
		return pairs[i].SXMarketHash < pairs[j].SXMarketHash
	})
	return pairs
}

// LoadQuotePairsFromDB 从数据库加载已核对的 SXBET↔POLYMARKET 配对列表（仅拉 SXBET+POLYMARKET，低延迟）。
func LoadQuotePairsFromDB(
	ctx context.Context,
	marketRepo persistentrepo.MarketRepo,
	outcomeRepo persistentrepo.MarketOutcomeRepo,
	platformRepo persistentrepo.PlatformRepo,
	cfg Config,
	now time.Time,
) ([]QuotePair, error) {
	if marketRepo == nil || outcomeRepo == nil {
		return nil, nil
	}
	if platformRepo != nil {
		_, plats, err := platformRepo.List(ctx, nil, map[string]interface{}{
			"status = ?": "ACTIVE",
			"slug IN ?":  []string{appcommon.PlatformSxbet, appcommon.PlatformPolymarket},
		}, "id asc", "")
		if err != nil {
			return nil, err
		}
		hasSX, hasPoly := false, false
		for _, p := range plats {
			switch strings.ToUpper(strings.TrimSpace(p.Slug)) {
			case appcommon.PlatformSxbet:
				hasSX = true
			case appcommon.PlatformPolymarket:
				hasPoly = true
			}
		}
		if !hasSX || !hasPoly {
			return nil, nil
		}
	}
	_, marketRows, err := marketRepo.List(ctx, nil, map[string]interface{}{
		"status = ?":       "ACTIVE",
		"map_verified = ?": 1,
		"map_key <> ?":     "",
		"platform IN ?":    []string{appcommon.PlatformSxbet, appcommon.PlatformPolymarket},
	}, "map_key asc, platform asc, id asc", "")
	if err != nil {
		return nil, err
	}
	fixtures := make(map[uint]persistententity.Market, len(marketRows))
	for i := range marketRows {
		if marketRows[i].MapKey == nil || strings.TrimSpace(*marketRows[i].MapKey) == "" {
			continue
		}
		fixtures[marketRows[i].ID] = marketRows[i]
	}
	selected := selectEligibleKeys(fixtures, cfg, now)
	if len(selected) == 0 {
		return nil, nil
	}
	rowIDs := make([]uint, 0, len(selected)*2)
	for _, m := range selected {
		rowIDs = append(rowIDs, m.rowIDs...)
	}
	const chunkSize = 200
	var allOutcomes []persistententity.MarketOutcome
	for i := 0; i < len(rowIDs); i += chunkSize {
		end := i + chunkSize
		if end > len(rowIDs) {
			end = len(rowIDs)
		}
		_, list, err := outcomeRepo.List(ctx, nil, map[string]interface{}{
			"market_row_id IN ?": rowIDs[i:end],
		}, "id asc", "")
		if err != nil {
			return nil, err
		}
		allOutcomes = append(allOutcomes, list...)
	}
	return BuildQuotePairs(fixtures, allOutcomes, cfg, now), nil
}

// LoadAccountCreds 加载 ACTIVE 的 SX Bet 与 Polymarket 账号凭据（与 strategy_entry 字段口径一致）。
func LoadAccountCreds(ctx context.Context, accountRepo persistentrepo.AccountRepo) (AccountCreds, error) {
	var out AccountCreds
	if accountRepo == nil {
		return out, nil
	}
	_, list, err := accountRepo.List(ctx, nil, map[string]interface{}{"status = ?": "ACTIVE"}, "id asc", "")
	if err != nil {
		return out, err
	}
	for _, a := range list {
		switch strings.ToUpper(strings.TrimSpace(a.Platform)) {
		case appcommon.PlatformSxbet:
			if out.SXOK {
				continue
			}
			acc := httpentity.SxbetAccount{
				APIKey:       derefStr(a.APIKey),
				PrivateKey:   derefStr(a.PrivateKeyEnc),
				EOAAddress:   derefStr(a.EoaAddress),
				ProxyAddress: derefStr(a.ProxyAddress),
			}
			if acc.APIKey != "" && acc.PrivateKey != "" && acc.ProxyAddress != "" {
				out.SX = acc
				out.SXOK = true
			}
		case appcommon.PlatformPolymarket:
			if out.PolyOK {
				continue
			}
			sig := 0
			if a.SignatureType != nil {
				sig = *a.SignatureType
			}
			acc := httpentity.PolymarketAccount{
				APIKey:        derefStr(a.APIKey),
				APISecret:     derefStr(a.APISecretEnc),
				APIPassphrase: derefStr(a.APIPassphraseEnc),
				EOAAddress:    derefStr(a.EoaAddress),
				ProxyAddress:  derefStr(a.ProxyAddress),
				PrivateKey:    derefStr(a.PrivateKeyEnc),
				SignatureType: sig,
			}
			if acc.APIKey != "" && acc.APISecret != "" && acc.APIPassphrase != "" && acc.PrivateKey != "" && (acc.ProxyAddress != "" || acc.EOAAddress != "") {
				out.Poly = acc
				out.PolyOK = true
			}
		}
	}
	return out, nil
}
