package strategyentry

import (
	"testing"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

func TestFBFavoriteRetryLater(t *testing.T) {
	if !fbFavoriteRetryLater("fb executor POST /v1/fb/favorite-match: context deadline exceeded") {
		t.Fatal("deadline should retry without alarm")
	}
	if !fbFavoriteRetryLater("worker busy") {
		t.Fatal("busy should retry without alarm")
	}
	if fbFavoriteRetryLater("store follow update failed") {
		t.Fatal("real failure should still alarm")
	}
}

func TestApplyFBCalibrateKeepsOnlyTradable(t *testing.T) {
	e := &Entry{fbFavoriteByMatch: map[int64]httpentity.FBFavoriteCalibMatch{
		9: {MatchID: 9, OnScreen: true},
	}}
	out := httpentity.FBCalibrateFavoritesResp{
		OK:          true,
		CachedCount: 1,
		Matches: []httpentity.FBFavoriteCalibMatch{
			{
				MatchID:  1,
				OnScreen: true,
				Slots: []httpentity.FBFavoriteCalibSlot{
					{SelectionType: 1, Kind: "odds", ClickX: 10, ClickY: 20},
				},
			},
			{
				MatchID:  2,
				OnScreen: false,
				Reason:   "market_locked_skip",
				Slots: []httpentity.FBFavoriteCalibSlot{
					{SelectionType: 1, Kind: "lock", Locked: true},
				},
			},
		},
	}
	n, applied := e.applyFBCalibrateResp(out)
	if !applied || n != 1 {
		t.Fatalf("applied=%v n=%d", applied, n)
	}
	if _, ok := e.fbFavoriteByMatch[1]; !ok {
		t.Fatal("tradable match missing from memory")
	}
	if _, ok := e.fbFavoriteByMatch[2]; ok {
		t.Fatal("locked match entered memory")
	}
	if _, ok := e.fbFavoriteByMatch[9]; ok {
		t.Fatal("previous match was not replaced")
	}
}

func TestApplyFBCalibrateRefusesCountMismatch(t *testing.T) {
	e := &Entry{fbFavoriteByMatch: map[int64]httpentity.FBFavoriteCalibMatch{
		9: {MatchID: 9, OnScreen: true},
	}}
	out := httpentity.FBCalibrateFavoritesResp{
		OK:          true,
		CachedCount: 2,
		Matches: []httpentity.FBFavoriteCalibMatch{
			{MatchID: 1, OnScreen: true, Slots: []httpentity.FBFavoriteCalibSlot{{Kind: "odds", ClickX: 1, ClickY: 2}}},
		},
	}
	n, applied := e.applyFBCalibrateResp(out)
	if applied || n != 1 {
		t.Fatalf("applied=%v n=%d", applied, n)
	}
	if _, ok := e.fbFavoriteByMatch[9]; !ok {
		t.Fatal("memory was overwritten")
	}
}
