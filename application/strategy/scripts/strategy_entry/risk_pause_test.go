package strategyentry

import (
	"context"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

type riskOrders struct {
	repository.ArbBinaryOrderRepo
	blocked bool
}

func (r *riskOrders) ListNonTerminalMapKeys(context.Context) ([]string, error) {
	if r.blocked {
		return []string{"match"}, nil
	}
	return nil, nil
}

func (r *riskOrders) HasNonTerminalByMapKey(_ context.Context, key string) (bool, error) {
	return key == "match" && r.blocked, nil
}

func TestRiskPauseOnlyAffectedMatch(t *testing.T) {
	repo := &riskOrders{}
	e := &Entry{orderRepo: repo, mapKeyPins: map[string]time.Time{"match": {}}}
	e.refreshOpenOrderKeys(t.Context())
	if !e.MapKeyHasOpenOrders("match") || e.MapKeyHasOpenOrders("other") {
		t.Fatal("in-flight pin must survive reconciliation and only block this match")
	}
	repo.blocked = true
	e.mapKeyPins["match"] = time.Now().Add(-2 * openOrderPersistGrace)
	e.refreshMapKeyOpenState(t.Context(), "match")
	if !e.MapKeyHasOpenOrders("match") {
		t.Fatal("short refresh released an exposed match")
	}
	restarted := &Entry{orderRepo: repo}
	restarted.refreshOpenOrderKeys(t.Context())
	if !restarted.MapKeyHasOpenOrders("match") || restarted.MapKeyHasOpenOrders("other") {
		t.Fatal("must restore only the blocked match")
	}
	repo.blocked = false
	e.refreshOpenOrderKeys(t.Context())
	if e.MapKeyHasOpenOrders("match") {
		t.Fatal("reconciled two-sided result should release the match")
	}
}

func TestReleaseMapKeyFirePreservesDatabaseProtection(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		repo := &riskOrders{blocked: blocked}
		e := &Entry{orderRepo: repo, mapKeyPins: map[string]time.Time{"match": {}}}
		e.refreshOpenOrderKeys(t.Context())
		e.ReleaseMapKeyFire("match")
		want := ""
		if blocked {
			want = "database_order_protection"
		}
		if got := e.MapKeyOrderBlockSource("match"); got != want {
			t.Fatalf("db blocked = %t, source = %q, want %q", blocked, got, want)
		}
		if acquired := e.TryAcquireMapKeyFire("match"); acquired == blocked {
			t.Fatalf("db blocked = %t, acquired = %t", blocked, acquired)
		}
	}
}

func TestStrategyLocksAllowDifferentStrategiesOnSameMatch(t *testing.T) {
	e := &Entry{mapKeyPins: map[string]time.Time{}}
	binaryKey := watchgroup.StrategyLockKey("match", "BINARY_YES_NO")
	oneXTwoKey := watchgroup.StrategyLockKey("match", "ONE_X2_YES_TRIPLE")
	if !e.TryAcquireMapKeyFire(binaryKey) {
		t.Fatal("binary strategy should acquire its own lock")
	}
	if !e.TryAcquireMapKeyFire(oneXTwoKey) {
		t.Fatal("different strategy on the same match must acquire independently")
	}
	if e.TryAcquireMapKeyFire(binaryKey) {
		t.Fatal("same match and strategy must remain blocked")
	}
}
