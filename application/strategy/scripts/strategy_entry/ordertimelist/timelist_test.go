package ordertimelist

import (
	"encoding/json"
	"testing"
)

func TestTimeListJSON(t *testing.T) {
	tl := NewWS(1000)
	tl.SetPreAPI("PREDICT", 1001)
	tl.SetPreAPI("POLYMARKET", 1002)
	tl.SetWait("FB", 1100)
	ex := int64(1005)
	tl.SetTerminal("PREDICT", &ex, 1010)
	tl.SetTerminal("POLYMARKET", nil, 1003)
	raw := tl.JSON()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	if m["trigger_ms"].(float64) != 1000 {
		t.Fatalf("trigger_ms=%v", m["trigger_ms"])
	}
	pre := m["pre_api_ms"].(map[string]any)
	if len(pre) != 2 {
		t.Fatalf("pre_api_ms=%v", pre)
	}
	wait := m["wait_ms"].(map[string]any)
	if wait["FB"].(float64) != 1100 {
		t.Fatalf("wait_ms=%v", wait)
	}
	term := m["terminal_ms"].(map[string]any)
	pred := term["PREDICT"].(map[string]any)
	if pred["known_ms"].(float64) != 1010 {
		t.Fatalf("predict known=%v", pred["known_ms"])
	}
	poly := term["POLYMARKET"].(map[string]any)
	if _, ok := poly["exchange_ms"]; ok {
		t.Fatalf("poly relay should omit exchange_ms, got %v", poly)
	}
}
