package strategyentry

import (
	"context"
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

// runFBExecutorBackground 常驻：周期 calibrate-favorites + 高频 market-locked 轮询，结果只写内存。
func (e *Entry) runFBExecutorBackground(ctx context.Context) {
	if e == nil || e.fbExecutor == nil {
		return
	}
	e.storeFBCalibrate(context.Background())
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
			calibEvery = 45 * time.Second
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
		ctx, cancel := context.WithTimeout(parent, 50*time.Second)
		defer cancel()
		out, err := e.fbExecutor.CalibrateFavorites(ctx)
		if err == nil && out.OK {
			e.applyFBCalibrateResp(out)
			e.fbCalibMu.Lock()
			e.fbCalibAt = time.Now()
			e.fbCalibMu.Unlock()
			e.notifyFBCalibrateSuccess(parent, out)
			return
		}
		e.notifyFBCalibrateFailed(parent, err, out)
	}()
}

func (e *Entry) applyFBCalibrateResp(out httpentity.FBCalibrateFavoritesResp) {
	if e == nil {
		return
	}
	now := time.Now()
	next := make(map[int64]httpentity.FBFavoriteCalibMatch, len(out.Matches))
	for _, m := range out.Matches {
		if !m.OnScreen || len(m.Slots) < 3 {
			continue
		}
		ready := false
		for _, s := range m.Slots {
			if s.Kind != "miss" && (s.ClickX > 0 || s.ClickY > 0) {
				ready = true
				break
			}
		}
		if !ready {
			continue
		}
		next[m.MatchID] = m
	}
	e.fbCacheMu.Lock()
	e.fbFavoriteByMatch = next
	e.fbCalibAt = now
	e.fbCacheMu.Unlock()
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
	if slot == nil || slot.Kind == "miss" || (slot.ClickX <= 0 && slot.ClickY <= 0) {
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