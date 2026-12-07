package makerarb

import (
	"fmt"
	"math"
	"time"
)

type priceSample struct {
	at    time.Time
	price float64
}

// liveToxicGuard 滚球防毒流监测器（由 Engine.mu 保护，无额外锁开销）：
//   1. 滚球 Poly 卖一短窗剧烈跳价监测（5 秒内变动 >= 3% -> 0 延迟急撤 + 冷静期）。
//   2. 滚球 SX 卖一短窗急跌监测（聪明钱抢先扫 SX -> 0 延迟急撤 + 冷静期）。
type liveToxicGuard struct {
	polyHist map[string][]priceSample
	sxHist   map[string][]priceSample
}

func newLiveToxicGuard() *liveToxicGuard {
	return &liveToxicGuard{
		polyHist: make(map[string][]priceSample),
		sxHist:   make(map[string][]priceSample),
	}
}

// recordPolyAsk 记录 Poly token 卖一并检测短窗剧烈跳价（双向跳变均触发急撤）。
func (g *liveToxicGuard) recordPolyAsk(tokenID string, ask float64, now time.Time, windowSec int, threshold float64) (jumped bool, delta float64) {
	if g == nil || tokenID == "" || !(ask > 0 && ask < 1) || windowSec <= 0 || threshold <= 0 {
		return false, 0
	}
	cutoff := now.Add(-time.Duration(windowSec) * time.Second)
	hist := pruneSamples(g.polyHist[tokenID], cutoff)
	maxAbs := 0.0
	for _, s := range hist {
		d := math.Abs(ask - s.price)
		if d > maxAbs {
			maxAbs = d
		}
	}
	hist = appendSampleCapped(hist, priceSample{at: now, price: ask})
	g.polyHist[tokenID] = hist
	if maxAbs >= threshold-1e-9 {
		return true, maxAbs
	}
	return false, maxAbs
}

// recordSXAsk 记录 SX 卖一并检测短窗急跌（prevAsk - curAsk >= threshold 说明同方向被聪明钱猛砸）。
func (g *liveToxicGuard) recordSXAsk(slotKey string, ask float64, now time.Time, windowSec int, threshold float64) (dropped bool, delta float64) {
	if g == nil || slotKey == "" || !(ask > 0 && ask < 1) || windowSec <= 0 || threshold <= 0 {
		return false, 0
	}
	cutoff := now.Add(-time.Duration(windowSec) * time.Second)
	hist := pruneSamples(g.sxHist[slotKey], cutoff)
	maxDrop := 0.0
	for _, s := range hist {
		d := s.price - ask
		if d > maxDrop {
			maxDrop = d
		}
	}
	hist = appendSampleCapped(hist, priceSample{at: now, price: ask})
	g.sxHist[slotKey] = hist
	if maxDrop >= threshold-1e-9 {
		return true, maxDrop
	}
	return false, maxDrop
}

// resetPoly 触发跳价冷静期后将历史窗重置为当前新基准价，避免同一跳变在 5s 窗口内被毫秒级反复重触、无限续期冷静期。
func (g *liveToxicGuard) resetPoly(tokenID string, ask float64, now time.Time) {
	if g == nil || tokenID == "" {
		return
	}
	g.polyHist[tokenID] = []priceSample{{at: now, price: ask}}
}

// resetSX 触发 SX 急跌急撤后将历史窗重置为当前新基准价，防止同一次急跌反复重触。
func (g *liveToxicGuard) resetSX(slotKey string, ask float64, now time.Time) {
	if g == nil || slotKey == "" {
		return
	}
	g.sxHist[slotKey] = []priceSample{{at: now, price: ask}}
}

func pruneSamples(hist []priceSample, cutoff time.Time) []priceSample {
	if len(hist) == 0 {
		return hist
	}
	idx := 0
	for idx < len(hist) && hist[idx].at.Before(cutoff) {
		idx++
	}
	if idx == 0 {
		return hist
	}
	if idx >= len(hist) {
		return hist[:0]
	}
	copy(hist, hist[idx:])
	return hist[:len(hist)-idx]
}

func appendSampleCapped(hist []priceSample, s priceSample) []priceSample {
	const maxSamples = 64
	if len(hist) > 0 && math.Abs(hist[len(hist)-1].price-s.price) < 1e-9 && s.at.Sub(hist[len(hist)-1].at) < 200*time.Millisecond {
		hist[len(hist)-1].at = s.at
		return hist
	}
	if len(hist) >= maxSamples {
		copy(hist, hist[1:])
		hist[maxSamples-1] = s
		return hist
	}
	return append(hist, s)
}

// CheckLiveToxicGate 校验滚球静态防毒流门槛（延迟隔离 + 终场窗口保护）。
// 返回空串表示放行；非空串为拒绝/急撤原因。
func CheckLiveToxicGate(pair QuotePair, now time.Time, cfg Config) string {
	if !pair.IsLive(now) {
		return ""
	}
	// 1. 滚球专用延迟上限（默认 0s，严禁滚球做有延迟的足球/电竞盘口，防止延迟窗内被毒流击穿）
	if cfg.LiveMaxPolyDelaySec >= 0 && pair.PolyDelaySec > cfg.LiveMaxPolyDelaySec {
		return fmt.Sprintf("live_poly_delay_%ds>%ds", pair.PolyDelaySec, cfg.LiveMaxPolyDelaySec)
	}
	// 2. 终场前防毒流窗口（仅当 EventEndTime 有效且晚于 EventStartTime 时生效）
	if cfg.LiveEndGuardMinutes > 0 && pair.HasEventEnd && !pair.EventEndTime.IsZero() &&
		(!pair.HasEventStart || pair.EventEndTime.After(pair.EventStartTime)) {
		guard := time.Duration(cfg.LiveEndGuardMinutes) * time.Minute
		if !now.UTC().Before(pair.EventEndTime.UTC().Add(-guard)) {
			return "live_end_of_game_guard"
		}
	}
	return ""
}

// CheckLiveExtremePrice 校验滚球极端价格防爆赔保护（<0.08 或 >0.92 拒绝挂单）。
func CheckLiveExtremePrice(isLive bool, polyPrice, sxPrice float64, cfg Config) string {
	if !isLive {
		return ""
	}
	minP := cfg.LiveMinPolyPrice
	maxP := cfg.LiveMaxPolyPrice
	if minP > 0 {
		if (polyPrice > 0 && polyPrice < minP-1e-9) || (sxPrice > 0 && sxPrice < minP-1e-9) {
			return "live_extreme_low_price"
		}
	}
	if maxP > 0 && maxP < 1 {
		if (polyPrice > 0 && polyPrice > maxP+1e-9) || (sxPrice > 0 && sxPrice > maxP+1e-9) {
			return "live_extreme_high_price"
		}
	}
	return ""
}
