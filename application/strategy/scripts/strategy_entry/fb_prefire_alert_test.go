package strategyentry

import "testing"

func TestPrefireClosedNotifiesOnceUntilReopen(t *testing.T) {
	g := &fbSaleGate{}
	if !g.notePrefireClosed("match", 9, 1) {
		t.Fatal("first close should notify")
	}
	if g.notePrefireClosed("match", 9, 1) {
		t.Fatal("same close should not notify again")
	}
	g.clearPrefireClosed("match", 9, 1)
	if !g.notePrefireClosed("match", 9, 1) {
		t.Fatal("close after reopen should notify")
	}
}
