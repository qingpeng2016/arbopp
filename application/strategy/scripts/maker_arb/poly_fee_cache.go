package makerarb

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

const (
	defaultPolyFeeCacheTTL = 30 * time.Minute
	defaultPolyFeeBaseURL  = "https://clob.polymarket.com"
)

type polyFeeEntry struct {
	baseFeeBps int
	fetchedAt  time.Time
}

// PolyFeeCache 按 Polymarket token_id 缓存真实 /fee-rate（base_fee bps）。
//   - base_fee == 0 的零费盘口：真实费率系数为 0.0（直接省出 1.0%~1.25% 报价空间）。
//   - base_fee > 0 的收费盘口：按 base_fee / 1000 * fallbackCoef 计算（base_fee=1000 时等于全局 poly_taker_fee_coef）。
//   - 尚未拉取或拉取失败的 token：安全兜底返回 fallbackCoef，绝不低估手续费。
type PolyFeeCache struct {
	mu      sync.RWMutex
	entries map[string]polyFeeEntry
	ttl     time.Duration
	client  *http.Client
	baseURL string
}

// NewPolyFeeCache 创建带 30 分钟 TTL 的 Polymarket 真实费率缓存。
func NewPolyFeeCache() *PolyFeeCache {
	return &PolyFeeCache{
		entries: make(map[string]polyFeeEntry),
		ttl:     defaultPolyFeeCacheTTL,
		client:  &http.Client{Timeout: 5 * time.Second},
		baseURL: defaultPolyFeeBaseURL,
	}
}

// Set 手动写入缓存项（供单元测试或启动预热使用）。
func (c *PolyFeeCache) Set(tokenID string, baseFeeBps int, now time.Time) {
	if c == nil {
		return
	}
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	c.mu.Lock()
	c.entries[tokenID] = polyFeeEntry{baseFeeBps: baseFeeBps, fetchedAt: now}
	c.mu.Unlock()
}

// Lookup 查询未过期的缓存费率（bps）。
func (c *PolyFeeCache) Lookup(tokenID string, now time.Time) (baseFeeBps int, ok bool) {
	if c == nil {
		return 0, false
	}
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return 0, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	c.mu.RLock()
	e, exists := c.entries[tokenID]
	ttl := c.ttl
	c.mu.RUnlock()
	if !exists {
		return 0, false
	}
	if ttl > 0 && now.Sub(e.fetchedAt) > ttl {
		return 0, false
	}
	return e.baseFeeBps, true
}

// EffectiveCoef 返回指定 token 的生效 Polymarket Taker 费率系数（用于 coef * p * (1 - p)）。
// 未命中缓存时安全兜底返回 fallbackCoef（fail-safe）。
func (c *PolyFeeCache) EffectiveCoef(tokenID string, fallbackCoef float64, now time.Time) float64 {
	if fallbackCoef < 0 {
		fallbackCoef = 0
	}
	bps, ok := c.Lookup(tokenID, now)
	if !ok {
		return fallbackCoef
	}
	return FeeBpsToEffectiveCoef(bps, fallbackCoef)
}

// FeeBpsToEffectiveCoef 将 Polymarket /fee-rate 返回的 base_fee（bps）映射为曲线系数。
//   - base_fee <= 0：0 费盘口 -> 0.0
//   - base_fee >= 1000：按 fallbackCoef（默认 0.05）保守覆盖
//   - 0 < base_fee < 1000：按比例缩放 fallbackCoef * (bps / 1000.0)
func FeeBpsToEffectiveCoef(baseFeeBps int, fallbackCoef float64) float64 {
	if baseFeeBps <= 0 || fallbackCoef <= 0 {
		return 0
	}
	if baseFeeBps >= 1000 {
		return fallbackCoef
	}
	return math.Round(fallbackCoef*(float64(baseFeeBps)/1000.0)*1e6) / 1e6
}

// Stats 返回当前已缓存的 token 数与其中零费率 token 数（供诊断日志输出）。
func (c *PolyFeeCache) Stats(now time.Time) (cached int, zeroFee int) {
	if c == nil {
		return 0, 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, e := range c.entries {
		if c.ttl > 0 && now.Sub(e.fetchedAt) > c.ttl {
			continue
		}
		cached++
		if e.baseFeeBps <= 0 {
			zeroFee++
		}
	}
	return cached, zeroFee
}

// RefreshTokens 并发（限流 4 协程）刷新缺失或已过期的 token 真实费率。
// 优先通过 PolymarketRepo.GetPolymarketFeeRate 查询；模拟盘无 Poly 凭据时走公开 GET /fee-rate 兜底。
func (c *PolyFeeCache) RefreshTokens(
	ctx context.Context,
	tokenIDs []string,
	polyRepo httprepo.PolymarketRepo,
	acc httpentity.PolymarketAccount,
	hasAcc bool,
) (fetched int, errs int) {
	if c == nil || len(tokenIDs) == 0 {
		return 0, 0
	}
	now := time.Now().UTC()
	pending := make([]string, 0, len(tokenIDs))
	seen := make(map[string]struct{}, len(tokenIDs))
	for _, tid := range tokenIDs {
		tid = strings.TrimSpace(tid)
		if tid == "" {
			continue
		}
		if _, dup := seen[tid]; dup {
			continue
		}
		seen[tid] = struct{}{}
		if _, ok := c.Lookup(tid, now); ok {
			continue
		}
		pending = append(pending, tid)
	}
	if len(pending) == 0 {
		return 0, 0
	}

	const maxWorkers = 4
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, tid := range pending {
		if ctx.Err() != nil {
			break
		}
		tid := tid
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() {
				<-sem
				wg.Done()
			}()
			callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			bps, err := c.fetchOne(callCtx, tid, polyRepo, acc, hasAcc)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs++
				return
			}
			c.Set(tid, bps, time.Now().UTC())
			fetched++
		}()
	}
	wg.Wait()
	return fetched, errs
}

func (c *PolyFeeCache) fetchOne(
	ctx context.Context,
	tokenID string,
	polyRepo httprepo.PolymarketRepo,
	acc httpentity.PolymarketAccount,
	hasAcc bool,
) (int, error) {
	if polyRepo != nil && hasAcc {
		raw, err := polyRepo.GetPolymarketFeeRate(ctx, tokenID, acc)
		if err == nil {
			return parseBaseFeeBps(raw)
		}
	}
	return c.fetchPublicFeeRate(ctx, tokenID)
}

func (c *PolyFeeCache) fetchPublicFeeRate(ctx context.Context, tokenID string) (int, error) {
	base := strings.TrimRight(c.baseURL, "/")
	if base == "" {
		base = defaultPolyFeeBaseURL
	}
	u := base + "/fee-rate?token_id=" + url.QueryEscape(tokenID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	cli := c.client
	if cli == nil {
		cli = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return 0, err
	}
	var payload struct {
		BaseFee int `json:"base_fee"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0, err
	}
	return payload.BaseFee, nil
}

func parseBaseFeeBps(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	if v, err := strconv.Atoi(raw); err == nil {
		return v, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, err
	}
	return int(math.Round(f)), nil
}
