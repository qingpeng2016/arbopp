package strategyentry

import (
	"testing"
	"time"
)

func TestTryReserveFireIntervalZeroAlwaysAllows(t *testing.T) {
	e := &Entry{}
	e.paramBox.Store(Params{FireMinIntervalSec: 0})
	if !e.TryReserveFireInterval(time.Now()) || !e.TryReserveFireInterval(time.Now()) {
		t.Fatal("zero interval should always allow")
	}
}

func TestTryReserveFireIntervalBlocksWithinWindow(t *testing.T) {
	e := &Entry{}
	e.paramBox.Store(Params{FireMinIntervalSec: 10})
	t0 := time.Now()
	if !e.TryReserveFireInterval(t0) {
		t.Fatal("first reserve should pass")
	}
	if e.TryReserveFireInterval(t0.Add(3 * time.Second)) {
		t.Fatal("should block within 10s")
	}
	if !e.TryReserveFireInterval(t0.Add(11 * time.Second)) {
		t.Fatal("should allow after 10s")
	}
}