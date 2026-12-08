package strategyentry

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"go.uber.org/zap"
)

const fbCalibrateInterval = 10 * time.Second

func (e *Entry) runFBCalibrateLoop(ctx context.Context) {
	if e == nil || e.fbExecutor == nil {
		return
	}
	ticker := time.NewTicker(fbCalibrateInterval)
	defer ticker.Stop()
	e.tickFBCalibrate(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.tickFBCalibrate(ctx)
		}
	}
}

func (e *Entry) tickFBCalibrate(parent context.Context) {
	if e == nil || e.fbExecutor == nil {
		return
	}
	e.fbCalibMu.Lock()
	if e.fbCalibRunning {
		e.fbCalibMu.Unlock()
		return
	}
	e.fbCalibRunning = true
	e.fbCalibMu.Unlock()

	go func() {
		defer func() {
			e.fbCalibMu.Lock()
			e.fbCalibRunning = false
			e.fbCalibMu.Unlock()
		}()
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, 45*time.Second)
		defer cancel()
		out, err := e.fbExecutor.CalibrateFavorites(ctx)
		if err == nil && out.OK {
			e.fbCalibMu.Lock()
			e.fbCalibAt = time.Now()
			e.fbCalibMu.Unlock()
			return
		}
		e.notifyFBCalibrateFailed(parent, err, out)
	}()
}

func (e *Entry) notifyFBCalibrateFailed(ctx context.Context, err error, out httpentity.FBCalibrateFavoritesResp) {
	const minNotifyGap = 2 * time.Minute
	e.fbCalibMu.Lock()
	if !e.fbCalibNotifyAt.IsZero() && time.Since(e.fbCalibNotifyAt) < minNotifyGap {
		e.fbCalibMu.Unlock()
		return
	}
	e.fbCalibNotifyAt = time.Now()
	e.fbCalibMu.Unlock()

	reason := strings.TrimSpace(out.Reason)
	if reason == "" && err != nil {
		reason = err.Error()
	}
	if reason == "" {
		reason = "calibrate_favorites_failed"
	}
	notification.SendErrorLog(ctx, "strategy_entry-fb-calibrate-failed",
		zap.Error(err),
		zap.String("reason", reason),
		zap.Int("cached_count", out.CachedCount),
	)
	fields := []notification.FieldPair{
		{Key: "reason", Value: reason},
		{Key: "cached_count", Value: strconv.Itoa(out.CachedCount)},
	}
	if err != nil {
		fields = append(fields, notification.FieldPair{Key: "error", Value: err.Error()})
	}
	if len(out.Matches) > 0 {
		var brief []string
		for _, m := range out.Matches {
			line := fmt.Sprintf("%d %s vs %s on_screen=%v", m.MatchID, m.Home, m.Away, m.OnScreen)
			if m.Reason != "" {
				line += " (" + m.Reason + ")"
			}
			brief = append(brief, line)
		}
		fields = append(fields, notification.FieldPair{Key: "matches", Value: strings.Join(brief, "; ")})
	}
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "差异报价 FB收藏校准", fields)
}