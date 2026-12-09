package strategyentry

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

type fbLockSnapshot struct {
	locked    bool
	reason    string
	updatedAt time.Time
}

// runFBExecutorBackground 常驻：周期 calibrate-favorites + market-locked 轮询。
// 策略进程里 FB 收藏坐标只在此链路写入：storeFBCalibrate → applyFBCalibrateResp（整表替换 fbFavoriteByMatch），没有第二条覆盖路径。
func (e *Entry) runFBExecutorBackground(ctx context.Context) {
	if e == nil || e.fbExecutor == nil {
		return
	}
	var calibTick, lockTick *time.Ticker
	var calibC, lockC <-chan time.Time
	resetTickers := func() {
		if calibTick != nil {
			calibTick.Stop()
		}
		if lockTick != nil {
			lockTick.Stop()
		}
		p := e.Params()
		calibEvery := time.Duration(p.FBCalibrateIntervalSec * float64(time.Second))
		lockEvery := time.Duration(p.FBMarketLockPollIntervalSec * float64(time.Second))
		if calibEvery < 5*time.Second {
			calibEvery = 5 * time.Second
		}
		if lockEvery < 500*time.Millisecond {
			lockEvery = 2 * time.Second
		}
		calibTick = time.NewTicker(calibEvery)
		lockTick = time.NewTicker(lockEvery)
		calibC = calibTick.C
		lockC = lockTick.C
	}
	resetTickers()
	e.storeFBCalibrate(ctx)
	defer func() {
		if calibTick != nil {
			calibTick.Stop()
		}
		if lockTick != nil {
			lockTick.Stop()
		}
	}()
	configRefresh := time.NewTicker(20 * time.Second)
	defer configRefresh.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-configRefresh.C:
			resetTickers()
		case <-calibC:
			e.storeFBCalibrate(ctx)
		case <-lockC:
			e.pollFBMarketLocks(ctx)
		}
	}
}

func (e *Entry) storeFBCalibrate(parent context.Context) {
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
		e.ensureRunningFBFavorites(parent)
		ids := e.runningFBMatchIDs()
		if len(ids) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(parent, 90*time.Second)
		defer cancel()
		out, err := e.fbExecutor.CalibrateFavorites(ctx, ids)
		if out.OK {
			memoryCached, applied := e.applyFBCalibrateResp(out)
			if !applied {
				e.notifyFBCalibrateFailed(
					parent,
					errors.New(fmt.Sprintf("校准结果未写入策略内存（仍用上轮坐标）；executor cached=%d", out.CachedCount)),
					out,
				)
				return
			}
			e.fbCalibMu.Lock()
			e.fbCalibAt = time.Now()
			e.fbCalibMu.Unlock()
			e.notifyFBCalibrateSuccess(parent, out, memoryCached)
			return
		}
		e.notifyFBCalibrateFailed(parent, err, out)
	}()
}

func (e *Entry) runningFBMatchIDs() []int64 {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	seen := map[int64]struct{}{}
	var ids []int64
	for _, rw := range e.watches {
		if rw == nil || rw.ws == nil {
			continue
		}
		for _, sel := range rw.ws.fbSelections {
			id := sel.selection.MatchID
			if id <= 0 {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	return ids
}

func (e *Entry) ensureRunningFBFavorites(ctx context.Context) {
	if e == nil || e.fbExecutor == nil {
		return
	}
	want := e.runningFBMatchIDs()
	if len(want) == 0 {
		return
	}
	listCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	listed, err := e.fbExecutor.ListFavoriteMatchIDs(listCtx)
	cancel()
	if err != nil || !listed.OK {
		return
	}
	have := make(map[int64]struct{}, len(listed.MatchIDs))
	for _, id := range listed.MatchIDs {
		have[id] = struct{}{}
	}
	for _, id := range want {
		if _, ok := have[id]; ok {
			continue
		}
		favCtx, favCancel := context.WithTimeout(ctx, 45*time.Second)
		out, favErr := e.fbExecutor.FavoriteMatch(favCtx, id)
		favCancel()
		if favErr != nil || !out.OK {
			reason := strings.TrimSpace(out.Reason)
			if reason == "" && favErr != nil {
				reason = favErr.Error()
			}
			if fbFavoriteRetryLater(reason) {
				continue
			}
			notification.SendErrorLog(ctx, "strategy_entry-fb-favorite-match-failed",
				zap.Int64("match_id", id),
				zap.String("reason", reason),
			)
			continue
		}
	}
}

func fbFavoriteRetryLater(reason string) bool {
	r := strings.ToLower(strings.TrimSpace(reason))
	return strings.Contains(r, "deadline exceeded") ||
		strings.Contains(r, "context canceled") ||
		strings.Contains(r, "worker busy")
}

func fbMatchTradableForCache(m httpentity.FBFavoriteCalibMatch) bool {
	if !m.OnScreen {
		return false
	}
	for _, s := range m.Slots {
		if s.Kind == "odds" && !s.Locked && (s.ClickX > 0 || s.ClickY > 0) {
			return true
		}
	}
	return false
}

func (e *Entry) applyFBCalibrateResp(out httpentity.FBCalibrateFavoritesResp) (memoryCount int, applied bool) {
	if e == nil || !out.OK {
		return 0, false
	}
	now := time.Now()
	next := make(map[int64]httpentity.FBFavoriteCalibMatch, out.CachedCount+1)
	for _, m := range out.Matches {
		if !fbMatchTradableForCache(m) {
			continue
		}
		next[m.MatchID] = m
	}
	if len(next) != out.CachedCount {
		e.fbCacheMu.RLock()
		prevN := len(e.fbFavoriteByMatch)
		e.fbCacheMu.RUnlock()
		return prevN, false
	}
	e.fbCacheMu.Lock()
	e.fbFavoriteByMatch = next
	e.fbCalibAt = now
	e.fbCacheMu.Unlock()
	return len(next), true
}

func fbLockKey(matchID int64, selectionType int) string {
	return fmt.Sprintf("%d:%d", matchID, selectionType)
}

func (e *Entry) pollFBMarketLocks(parent context.Context) {
	if e == nil || e.fbExecutor == nil {
		return
	}
	e.fbCacheMu.RLock()
	matches := make([]httpentity.FBFavoriteCalibMatch, 0, len(e.fbFavoriteByMatch))
	for _, m := range e.fbFavoriteByMatch {
		matches = append(matches, m)
	}
	e.fbCacheMu.RUnlock()
	if len(matches) == 0 {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	updates := make(map[string]fbLockSnapshot)
	for _, m := range matches {
		for _, slot := range m.Slots {
			if slot.SelectionType < 1 || slot.SelectionType > 3 {
				continue
			}
			req := httpentity.FBMarketLockReq{
				MatchID:       m.MatchID,
				MarketType:    1005,
				Period:        1001,
				SelectionType: slot.SelectionType,
			}
			resp, err := e.fbExecutor.MarketLocked(ctx, req)
			key := fbLockKey(m.MatchID, slot.SelectionType)
			snap := fbLockSnapshot{updatedAt: time.Now()}
			if err != nil {
				snap.locked = true
				snap.reason = err.Error()
			} else if !resp.OK {
				snap.locked = true
				snap.reason = strings.TrimSpace(resp.Reason)
				if snap.reason == "" {
					snap.reason = "market_lock_check_failed"
				}
			} else {
				snap.locked = resp.Locked
				snap.reason = strings.TrimSpace(resp.Reason)
			}
			updates[key] = snap
		}
	}
	if len(updates) == 0 {
		return
	}
	e.fbCacheMu.Lock()
	if e.fbLockByKey == nil {
		e.fbLockByKey = make(map[string]fbLockSnapshot)
	}
	for k, v := range updates {
		e.fbLockByKey[k] = v
	}
	e.fbCacheMu.Unlock()
}

func (e *Entry) fbFirePrecheckOutcome(oc *persistententity.MarketOutcome) (blocked bool, reason string) {
	if e == nil || oc == nil {
		return true, "fb_executor_not_ready"
	}
	if !strings.EqualFold(strings.TrimSpace(oc.Platform), appcommon.PlatformFB) {
		return false, ""
	}
	cfg, err := broker.ParseFBOutcomeConfig(oc)
	if err != nil {
		return true, err.Error()
	}
	pollMaxAge := time.Duration(e.Params().FBMarketLockPollIntervalSec*float64(time.Second)) * 4
	if pollMaxAge < 4*time.Second {
		pollMaxAge = 8 * time.Second
	}
	calibMaxAge := time.Duration(e.Params().FBCalibrateIntervalSec*float64(time.Second)) * 3
	if calibMaxAge < 30*time.Second {
		calibMaxAge = 120 * time.Second
	}
	now := time.Now()

	e.fbCacheMu.RLock()
	defer e.fbCacheMu.RUnlock()

	if e.fbCalibAt.IsZero() || now.Sub(e.fbCalibAt) > calibMaxAge {
		return true, "fb_calibrate_stale_or_missing"
	}
	fav, ok := e.fbFavoriteByMatch[cfg.MatchID]
	if !ok {
		return true, "fb_calibrate_match_not_cached"
	}
	if !fav.OnScreen {
		return true, "fb_calibrate_match_not_on_screen"
	}
	var slot *httpentity.FBFavoriteCalibSlot
	for i := range fav.Slots {
		if fav.Slots[i].SelectionType == cfg.Selection {
			copy := fav.Slots[i]
			slot = &copy
			break
		}
	}
	if slot == nil || slot.Kind == "miss" || slot.Kind == "lock" || slot.Locked || (slot.ClickX <= 0 && slot.ClickY <= 0) {
		return true, "fb_calibrate_slot_missing"
	}
	key := fbLockKey(cfg.MatchID, cfg.Selection)
	snap, ok := e.fbLockByKey[key]
	if !ok || snap.updatedAt.IsZero() || now.Sub(snap.updatedAt) > pollMaxAge {
		return true, "fb_market_lock_cache_stale"
	}
	if snap.locked {
		r := strings.TrimSpace(snap.reason)
		if r == "" {
			r = "market_locked"
		}
		return true, "fb_market_locked:" + r
	}
	return false, ""
}

func (e *Entry) notifyFBFirePrecheckSkipped(ctx context.Context, mapKey, reason string, matchID int64, home, away string) {
	const minGap = 90 * time.Second
	e.fbSkipNotifyMu.Lock()
	if e.fbSkipNotifyAt == nil {
		e.fbSkipNotifyAt = make(map[string]time.Time)
	}
	key := mapKey + "|" + reason + "|" + strconv.FormatInt(matchID, 10)
	if t, ok := e.fbSkipNotifyAt[key]; ok && time.Since(t) < minGap {
		e.fbSkipNotifyMu.Unlock()
		return
	}
	e.fbSkipNotifyAt[key] = time.Now()
	e.fbSkipNotifyMu.Unlock()

	notification.SendErrorLog(ctx, "strategy_entry-fb-fire-precheck-blocked",
		zap.String("map_key", mapKey),
		zap.String("reason", reason),
		zap.Int64("match_id", matchID),
	)
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "差异报价 FB未下单", []notification.FieldPair{
		{Key: "map_key", Value: mapKey},
		{Key: "match_id", Value: strconv.FormatInt(matchID, 10)},
		{Key: "对阵", Value: home + " vs " + away},
		{Key: "reason", Value: reason},
	})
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

func (e *Entry) notifyFBCalibrateSuccess(ctx context.Context, out httpentity.FBCalibrateFavoritesResp, memoryCached int) {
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

	total := out.FavoritesTotal
	if total <= 0 {
		total = len(out.Matches)
	}
	title := "差异报价 FB在跑场次坐标"
	fields := []notification.FieldPair{
		{Key: "在跑场次", Value: strconv.Itoa(total)},
		{Key: "已写入内存", Value: strconv.Itoa(memoryCached)},
		{Key: "锁盘跳过", Value: strconv.Itoa(out.LockedSkipCount)},
	}
	var lines []string
	for _, m := range out.Matches {
		tag := "OK"
		if !m.OnScreen {
			if strings.Contains(m.Reason, "market_locked_skip") {
				tag = "LOCK"
			} else {
				tag = "FAIL"
			}
		}
		line := formatFBCalibMatchPositions(m)
		if !m.OnScreen && strings.TrimSpace(m.Reason) != "" {
			line += " | " + m.Reason
		}
		lines = append(lines, tag+" "+line)
	}
	if len(lines) == 0 {
		lines = append(lines, "(在跑场次没有可写入的坐标)")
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
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, title, fields)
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