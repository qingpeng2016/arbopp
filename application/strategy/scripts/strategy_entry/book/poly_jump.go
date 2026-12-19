package book

import (
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
)

// PolyJumpLimits 用绝对价格差判断突变，例如 0.88 → 0.73 的差值为 0.15。
type PolyJumpLimits struct {
	Enabled                           bool
	ShortWindow, LongWindow, Cooldown time.Duration
	ShortDelta, LongDelta             float64
}

const polyAskRetention = 2 * time.Minute
const maxPolyAskSamples = 4096

type polyAskSample struct {
	at    time.Time
	price float64
}

// EnablePolyAskHistory 仅由包含 FB/Poly 的实盘 watch 启用。
// 风控开关关闭时仍积累这组行情历史，便于参数热更新后立即检查。
func (s *Store) EnablePolyAskHistory() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.polyAsks == nil {
		s.polyAsks = make(map[string][]polyAskSample)
	}
}

// recordPolyAsk 在 Store 锁内记录每次卖一变动，按本地接收时间计算。
// 保留窗口开始前的基准价，避免盘口长时间不动后突然跳价却漏检。
func (s *Store) recordPolyAsk(b *Book, at time.Time) {
	if s.polyAsks == nil {
		return
	}
	price := 0.0
	if b.Live && len(b.Asks) > 0 {
		price = b.Asks[0].Price
	}
	history := s.polyAsks[b.ID]
	if len(history) > 0 && history[len(history)-1].price == price {
		return
	}
	cut := at.Add(-polyAskRetention)
	first := 0
	for first+1 < len(history) && history[first+1].at.Before(cut) {
		first++
	}
	if first > 0 {
		copy(history, history[first:])
		history = history[:len(history)-first]
	}
	if len(history) >= maxPolyAskSamples {
		copy(history, history[1:])
		history = history[:len(history)-1]
	}
	s.polyAsks[b.ID] = append(history, polyAskSample{at, price})
}

// PolyJumpReason 检查短、长两个窗口内是否出现过突变，并在最后一次突变后等待冷却。
// 历史缺失、盘口断开时暂停开仓，直到积累完整有效窗口。
func (s *Store) PolyJumpReason(token string, now time.Time, l PolyJumpLimits) string {
	return s.PolyJumpAssessment(token, now, l, nil)
}

// PolyJumpAssessment 同一次检查记录阈值、历史范围和触发冷却的价格证据。
func (s *Store) PolyJumpAssessment(token string, now time.Time, l PolyJumpLimits, detail map[string]any) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if detail != nil {
		detail["token_id"] = token
		detail["checked_at_ms"] = now.UnixMilli()
		detail["short_window_ms"] = l.ShortWindow.Milliseconds()
		detail["long_window_ms"] = l.LongWindow.Milliseconds()
		detail["cooldown_ms"] = l.Cooldown.Milliseconds()
		detail["short_delta"] = l.ShortDelta
		detail["long_delta"] = l.LongDelta
	}
	if l.ShortWindow <= 0 || l.LongWindow < l.ShortWindow || l.Cooldown <= 0 ||
		l.LongWindow+l.Cooldown > polyAskRetention || !(l.ShortDelta > 0 && l.ShortDelta < 1) ||
		!(l.LongDelta > 0 && l.LongDelta < 1) {
		return "fb_poly_jump_invalid_config"
	}
	h := s.polyAsks[token]
	if detail != nil {
		detail["sample_count"] = len(h)
		if len(h) > 0 {
			detail["first_sample_at_ms"] = h[0].at.UnixMilli()
			detail["last_sample_at_ms"] = h[len(h)-1].at.UnixMilli()
			detail["last_sample_at_ns"] = h[len(h)-1].at.UnixNano()
			detail["last_ask"] = h[len(h)-1].price
		}
		if b := s.books[key(appcommon.PlatformPolymarket, token)]; b != nil && b.Live && !b.ExchangeTS.IsZero() {
			detail["book_exchange_at_ms"] = b.ExchangeTS.UnixMilli()
		}
	}
	if len(h) == 0 || h[0].at.After(now.Add(-max(l.LongWindow, l.Cooldown))) {
		return "fb_poly_jump_warming_up"
	}
	if len(h) == maxPolyAskSamples && h[0].at.After(now.Add(-l.LongWindow-l.Cooldown)) {
		return "fb_poly_jump_history_overflow"
	}
	if h[len(h)-1].price <= 0 {
		return "fb_poly_jump_book_unavailable"
	}
	if jumpWithin(h, now, l.ShortWindow, l.Cooldown, l.ShortDelta, detail) {
		if detail != nil {
			// 短窗口优先用于原始拦截原因，但提前复核必须同时满足长窗口。
			long := map[string]any{}
			longBlocked := jumpWithin(h, now, l.LongWindow, l.Cooldown, l.LongDelta, long)
			detail["cooldown_recheck_eligible"] = downwardCooldown(detail, h, now, l) &&
				(!longBlocked || downwardCooldown(long, h, now, l))
			if longBlocked {
				detail["long_trigger"] = long["trigger"]
			}
		}
		return "fb_poly_jump_short_window"
	}
	if jumpWithin(h, now, l.LongWindow, l.Cooldown, l.LongDelta, detail) {
		if detail != nil {
			detail["cooldown_recheck_eligible"] = downwardCooldown(detail, h, now, l)
		}
		return "fb_poly_jump_long_window"
	}
	return ""
}

// downwardCooldown 只允许尝试复核卖一向下突变且尚未反弹的机会。
// 最近有断流或空簿时，仍需等待完整历史窗口和冷却时间。
func downwardCooldown(detail map[string]any, h []polyAskSample, now time.Time, l PolyJumpLimits) bool {
	tr, ok := detail["trigger"].(map[string]any)
	if !ok || detail["cooldown_downward_only"] != true {
		return false
	}
	minAsk, ok := tr["min_ask"].(float64)
	if !ok || !ValidPrice(minAsk) || h[len(h)-1].price > minAsk+1e-9 {
		return false
	}
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].price <= 0 {
			return false
		}
		if h[i].at.Before(now.Add(-l.LongWindow - l.Cooldown)) {
			break
		}
	}
	return true
}

// 滑动窗口使用单调队列维护极值，每条历史最多进出队列一次。
// 旧价格持续到下一次变价，窗口边界保留该价格作为基准。
func jumpWithin(h []polyAskSample, now time.Time, window, cooldown time.Duration, delta float64, detail map[string]any) bool {
	lastTrigger, triggerLow, triggerHigh := -1, 0, 0
	downwardOnly := true
	var low, high []int
	start := 0
	for i, sample := range h {
		cut := sample.at.Add(-window)
		for start+1 < i && !h[start+1].at.After(cut) {
			start++
		}
		for len(low) > 0 && low[0] < start {
			low = low[1:]
		}
		for len(high) > 0 && high[0] < start {
			high = high[1:]
		}
		for len(low) > 0 && h[low[len(low)-1]].price >= sample.price {
			low = low[:len(low)-1]
		}
		for len(high) > 0 && h[high[len(high)-1]].price <= sample.price {
			high = high[:len(high)-1]
		}
		low = append(low, i)
		high = append(high, i)
		if h[low[0]].price <= 0 || h[high[0]].price-h[low[0]].price+1e-9 >= delta {
			if now.Before(sample.at.Add(cooldown)) {
				if detail == nil {
					return true
				}
				lastTrigger, triggerLow, triggerHigh = i, low[0], high[0]
				// 冷却尚未结束的上涨或断流，即使后续再次下跌，也必须继续拦截。
				downwardOnly = downwardOnly && triggerLow == i && h[triggerLow].price > 0
			}
			// 本次突变已计入冷却，从触发价重新累计新的波幅。
			// 避免旧极值使后续一分钱的波动反复重置冷却，同时保留新一轮
			// 累计下跌、上涨或反向突变的检测。历史触发也必须重置基准。
			start = i
			low = low[:1]
			low[0] = i
			high = high[:1]
			high[0] = i
		}
	}
	if lastTrigger >= 0 {
		sample, lowSample, highSample := h[lastTrigger], h[triggerLow], h[triggerHigh]
		detail["cooldown_downward_only"] = downwardOnly
		detail["trigger"] = map[string]any{
			"at_ms": sample.at.UnixMilli(), "window_ms": window.Milliseconds(),
			"min_ask": lowSample.price, "max_ask": highSample.price,
			"min_at_ms": lowSample.at.UnixMilli(), "max_at_ms": highSample.at.UnixMilli(),
			"delta": highSample.price - lowSample.price, "threshold": delta,
			"book_gap":              lowSample.price <= 0,
			"cooldown_until_ms":     sample.at.Add(cooldown).UnixMilli(),
			"cooldown_remaining_ms": max(int64(0), sample.at.Add(cooldown).Sub(now).Milliseconds()),
		}
		return true
	}
	// 即使没有新变价，也必须等待断流后的完整历史窗口。
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].price <= 0 {
			blocked := i+1 == len(h) || h[i+1].at.After(now.Add(-window))
			if blocked && detail != nil {
				detail["trigger"] = map[string]any{"book_gap": true, "gap_at_ms": h[i].at.UnixMilli(), "window_ms": window.Milliseconds()}
			}
			return blocked
		}
		if h[i].at.Before(now.Add(-window)) {
			break
		}
	}
	return false
}
