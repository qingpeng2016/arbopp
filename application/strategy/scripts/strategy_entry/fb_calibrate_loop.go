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
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "差异报价 FB收藏校准失败", fields)
}

func (e *Entry) notifyFBCalibrateSuccess(ctx context.Context, out httpentity.FBCalibrateFavoritesResp) {
	if e == nil {
		return
	}
	interval := time.Duration(e.Params().FBCalibrateIntervalSec * float64(time.Second))
	minGap := interval
	if minGap < 30*time.Second {
		minGap = 30 * time.Second
	}
	e.fbCalibMu.Lock()
	if !e.fbCalibOKNotifyAt.IsZero() && time.Since(e.fbCalibOKNotifyAt) < minGap {
		e.fbCalibMu.Unlock()
		return
	}
	e.fbCalibOKNotifyAt = time.Now()
	e.fbCalibMu.Unlock()

	var onScreen []httpentity.FBFavoriteCalibMatch
	for _, m := range out.Matches {
		if m.OnScreen {
			onScreen = append(onScreen, m)
		}
	}
	fields := []notification.FieldPair{
		{Key: "cached_count", Value: strconv.Itoa(out.CachedCount)},
		{Key: "on_screen", Value: strconv.Itoa(len(onScreen))},
		{Key: "interval_sec", Value: strconv.FormatFloat(e.Params().FBCalibrateIntervalSec, 'f', 0, 64)},
	}
	var lines []string
	for _, m := range onScreen {
		lines = append(lines, formatFBCalibMatchPositions(m))
	}
	if len(lines) == 0 {
		lines = append(lines, "(无 on_screen 场次)")
	}
	const maxLines = 18
	if len(lines) > maxLines {
		extra := len(lines) - maxLines
		lines = lines[:maxLines]
		lines = append(lines, fmt.Sprintf("…另有 %d 场省略", extra))
	}
	for i, line := range lines {
		fields = append(fields, notification.FieldPair{
			Key:   fmt.Sprintf("pos_%02d", i+1),
			Value: line,
		})
	}
	notification.SendErrorLog(ctx, "strategy_entry-fb-calibrate-ok",
		zap.Int("cached_count", out.CachedCount),
		zap.Int("on_screen", len(onScreen)),
	)
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "差异报价 FB内存坐标已更新", fields)
}

func formatFBCalibMatchPositions(m httpentity.FBFavoriteCalibMatch) string {
	var legs []string
	for _, s := range m.Slots {
		if s.SelectionType < 1 || s.SelectionType > 3 {
			continue
		}
		side := "主"
		if s.SelectionType == 2 {
			side = "客"
		} else if s.SelectionType == 3 {
			side = "和"
		}
		switch s.Kind {
		case "lock":
			legs = append(legs, side+"=封")
		case "miss":
			legs = append(legs, side+"=miss")
		default:
			odds := strings.TrimSpace(s.Odds)
			if odds == "" {
				odds = "-"
			}
			legs = append(legs, fmt.Sprintf("%s(%s)@%d,%d", side, odds, s.ClickX, s.ClickY))
		}
	}
	scroll := m.ListScrollTop
	return fmt.Sprintf("%d %s vs %s scroll=%d | %s", m.MatchID, m.Home, m.Away, scroll, strings.Join(legs, " "))
}