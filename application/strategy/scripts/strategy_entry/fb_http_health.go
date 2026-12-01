package strategyentry

import (
	"errors"
	"fmt"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

type fbHTTPStatus struct {
	updatedAt time.Time
	available int
	err       error
}

func (w *watch) recordFBFailure(err error) {
	if w.Ctx.Err() != nil {
		return
	}
	w.ApplyBookEvent(func() bool {
		w.Books.PausePlatform(appcommon.PlatformFB)
		return true
	})
	state := &fbHTTPStatus{err: err}
	if prev := w.fbHTTP.Load(); prev != nil {
		state.updatedAt = prev.updatedAt
	}
	w.fbHTTP.Store(state)
}

func fbHTTPHeartbeat(want map[string]group, listening map[string]*fbHTTPStatus, now time.Time) (string, bool) {
	total := 0
	for _, g := range want {
		if len(g.FBOutcomeKeys) > 0 {
			total++
		}
	}
	if total == 0 {
		return "无监控场次", true
	}
	// Allow a full round of batches plus a retry window. Strategy price freshness uses its own limit.
	rounds := (total + fbDetailBatchSize - 1) / fbDetailBatchSize
	maxAge := max(15*time.Second, 2*time.Duration(rounds)*(fbPollInterval+fbPollTimeout))
	var healthy, available, pending, stale, failed int
	var latest time.Time
	var failure string
	for key, g := range want {
		if len(g.FBOutcomeKeys) == 0 {
			continue
		}
		status := listening[key]
		if status == nil {
			pending++
			continue
		}
		if status.updatedAt.After(latest) {
			latest = status.updatedAt
		}
		switch {
		case status.err != nil:
			failed++
			reason := status.err.Error()
			if errors.Is(status.err, httprepo.ErrFBRateLimited) {
				reason = "HTTP 429 限流"
			}
			if failure == "" || reason < failure {
				failure = reason
			}
		case status.updatedAt.IsZero() || now.Sub(status.updatedAt) > maxAge:
			stale++
		default:
			healthy++
			available += status.available
		}
	}
	state := "正常"
	if healthy != total {
		state = "有异常"
		if pending == total {
			state = "等待首轮"
		}
	}
	line := fmt.Sprintf("%d/%d %s | 可报价选项 %d", healthy, total, state, available)
	if !latest.IsZero() {
		line += fmt.Sprintf(" | 最近更新 %d 秒前", int(max(0, now.Sub(latest))/time.Second))
	}
	if pending > 0 && pending != total {
		line += fmt.Sprintf(" | 等待首轮 %d 场", pending)
	}
	if stale > 0 {
		line += fmt.Sprintf(" | 超时 %d 场", stale)
	}
	if failed > 0 {
		line += fmt.Sprintf(" | 失败 %d 场（%s）", failed, failure)
	}
	return line, healthy == total
}
