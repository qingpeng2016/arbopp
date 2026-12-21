package watchgroup

import "testing"

func TestStrategyLockKeyRoundTrip(t *testing.T) {
	key := StrategyLockKey("match-1", "BINARY_YES_NO")
	mapKey, strategyType, ok := SplitStrategyLockKey(key)
	if !ok || mapKey != "match-1" || strategyType != "BINARY_YES_NO" {
		t.Fatalf("round trip failed: key=%q map_key=%q strategy=%q ok=%v", key, mapKey, strategyType, ok)
	}
}

func TestStrategyLockKeyRejectsMalformedKey(t *testing.T) {
	for _, key := range []string{"", "match-1", "match-1\x1f", "\x1fBINARY_YES_NO", "match-1\x1fBINARY\x1fEXTRA"} {
		if _, _, ok := SplitStrategyLockKey(key); ok {
			t.Fatalf("malformed key accepted: %q", key)
		}
	}
}
