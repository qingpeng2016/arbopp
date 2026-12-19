package book

import (
	"testing"
	"time"
)

func TestPolyJumpRisk(t *testing.T) {
	l := PolyJumpLimits{Enabled: true, ShortWindow: 2 * time.Second, LongWindow: 5 * time.Second,
		Cooldown: 5 * time.Second, ShortDelta: .05, LongDelta: .10}
	now := time.Now()
	for _, tc := range []struct {
		name    string
		samples []polyAskSample
		want    string
	}{
		{"sparse_drop", []polyAskSample{{now.Add(-time.Minute), .88}, {now.Add(-time.Second), .73}}, "fb_poly_jump_short_window"},
		{"sparse_rise", []polyAskSample{{now.Add(-time.Minute), .15}, {now.Add(-time.Second), .27}}, "fb_poly_jump_short_window"},
		{"long_move", []polyAskSample{{now.Add(-time.Minute), .50}, {now.Add(-4500 * time.Millisecond), .46}, {now.Add(-2500 * time.Millisecond), .42}, {now.Add(-500 * time.Millisecond), .38}}, "fb_poly_jump_long_window"},
		{"cooled", []polyAskSample{{now.Add(-time.Minute), .88}, {now.Add(-6 * time.Second), .73}}, ""},
		{"stable", []polyAskSample{{now.Add(-time.Minute), .73}, {now.Add(-time.Second), .71}}, ""},
		{"disconnect", []polyAskSample{{now.Add(-time.Minute), .73}, {now.Add(-time.Second), 0}}, "fb_poly_jump_book_unavailable"},
		{"warming_up", []polyAskSample{{now.Add(-time.Second), .73}}, "fb_poly_jump_warming_up"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore()
			s.EnablePolyAskHistory()
			b := &Book{ID: "token", Live: true}
			for _, sample := range tc.samples {
				b.Asks = []Level{{Price: sample.price, Size: 20}}
				s.recordPolyAsk(b, sample.at)
			}
			if got := s.PolyJumpReason("token", now, l); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPolyBatchJumpUsesFinalBook(t *testing.T) {
	s := NewStore()
	s.EnablePolyAskHistory()
	now := time.Now()
	s.ApplyPolyBook("token", nil, []Level{{Price: .73, Size: 100}}, .01, 5, now)
	// 同一条消息先删再加同价档，不能把中间空簿误判为断流。
	s.ApplyPolyLevels([]PolyChange{{ID: "token", Side: "SELL", Price: .73, Size: 0},
		{ID: "token", Side: "SELL", Price: .73, Size: 80}}, now)
	if h := s.polyAsks["token"]; len(h) != 1 || h[0].price != .73 {
		t.Fatalf("unexpected history %+v", h)
	}
}

func TestPolyJumpAssessmentEvidence(t *testing.T) {
	l := PolyJumpLimits{Enabled: true, ShortWindow: 2 * time.Second, LongWindow: 5 * time.Second,
		Cooldown: 5 * time.Second, ShortDelta: .05, LongDelta: .10}
	now := time.UnixMilli(1797665040892)
	s := NewStore()
	s.EnablePolyAskHistory()
	exchangeAt := now.Add(-400 * time.Millisecond)
	s.ApplyPolyBook("token", nil, []Level{{Price: .34, Size: 100}}, .01, 5, exchangeAt)
	s.polyAsks["token"] = []polyAskSample{
		{now.Add(-time.Minute), .62},
		{now.Add(-1087 * time.Millisecond), .61},
		{now.Add(-415 * time.Millisecond), .34},
	}
	detail := map[string]any{}
	if got := s.PolyJumpAssessment("token", now, l, detail); got != "fb_poly_jump_short_window" {
		t.Fatal(got)
	}
	trigger := detail["trigger"].(map[string]any)
	if trigger["at_ms"] != now.Add(-415*time.Millisecond).UnixMilli() || trigger["min_ask"] != .34 ||
		trigger["max_ask"] != .62 || trigger["cooldown_remaining_ms"] != int64(4585) {
		t.Fatalf("incorrect trigger evidence: %+v", trigger)
	}
	if detail["book_exchange_at_ms"] != exchangeAt.UnixMilli() ||
		detail["last_sample_at_ns"] != now.Add(-415*time.Millisecond).UnixNano() ||
		detail["cooldown_recheck_eligible"] != true {
		t.Fatalf("incorrect cooldown recheck evidence: %+v", detail)
	}
	if got := s.PolyJumpAssessment("token", now.Add(5*time.Second), l, map[string]any{}); got != "" {
		t.Fatal(got)
	}
}

func TestPolyJumpSmallMovesDoNotRenewCooldown(t *testing.T) {
	l := PolyJumpLimits{Enabled: true, ShortWindow: 2 * time.Second, LongWindow: 5 * time.Second,
		Cooldown: 2 * time.Second, ShortDelta: .05, LongDelta: .10}
	start := time.Now()
	s := NewStore()
	s.EnablePolyAskHistory()
	s.polyAsks["token"] = []polyAskSample{
		{start.Add(-time.Minute), .65}, {start, .45}, {start.Add(9 * time.Millisecond), .44},
		{start.Add(895 * time.Millisecond), .43}, {start.Add(1014 * time.Millisecond), .44},
		{start.Add(1297 * time.Millisecond), .43},
	}
	detail := map[string]any{}
	if got := s.PolyJumpAssessment("token", start.Add(1500*time.Millisecond), l, detail); got != "fb_poly_jump_short_window" {
		t.Fatal(got)
	}
	if got := detail["trigger"].(map[string]any)["at_ms"]; got != start.UnixMilli() {
		t.Fatalf("small moves renewed cooldown: %v", got)
	}
	s.polyAsks["token"] = append(s.polyAsks["token"], polyAskSample{start.Add(2 * time.Second), .44})
	if got := s.PolyJumpReason("token", start.Add(2*time.Second), l); got != "" {
		t.Fatalf("cooldown should have expired: %s", got)
	}
	// 触发后再次累计跌幅达到短窗口阈值，必须重新冷却。
	s.polyAsks["token"] = append(s.polyAsks["token"], polyAskSample{start.Add(2100 * time.Millisecond), .40}, polyAskSample{start.Add(2200 * time.Millisecond), .38})
	if got := s.PolyJumpReason("token", start.Add(2300*time.Millisecond), l); got != "fb_poly_jump_short_window" {
		t.Fatalf("second genuine jump missed: %s", got)
	}
}

func TestPolyJumpCooldownRecheckEligibility(t *testing.T) {
	l := PolyJumpLimits{Enabled: true, ShortWindow: 2 * time.Second, LongWindow: 5 * time.Second,
		Cooldown: 2 * time.Second, ShortDelta: .05, LongDelta: .10}
	now := time.Now()
	for _, tc := range []struct {
		name    string
		samples []polyAskSample
		want    bool
	}{
		{"downward", []polyAskSample{{now.Add(-time.Minute), .16}, {now.Add(-time.Second), .09}}, true},
		{"long_downward", []polyAskSample{{now.Add(-time.Minute), .50}, {now.Add(-4500 * time.Millisecond), .46},
			{now.Add(-2500 * time.Millisecond), .42}, {now.Add(-500 * time.Millisecond), .38}}, true},
		{"upward", []polyAskSample{{now.Add(-time.Minute), .09}, {now.Add(-time.Second), .16}}, false},
		{"rebound", []polyAskSample{{now.Add(-time.Minute), .16}, {now.Add(-time.Second), .09}, {now.Add(-500 * time.Millisecond), .10}}, false},
		{"whipsaw", []polyAskSample{{now.Add(-time.Minute), .09}, {now.Add(-1500 * time.Millisecond), .16}, {now.Add(-time.Second), .09}}, false},
		{"long_upward_short_downward", []polyAskSample{{now.Add(-time.Minute), .10}, {now.Add(-4 * time.Second), .14},
			{now.Add(-2500 * time.Millisecond), .18}, {now.Add(-1500 * time.Millisecond), .22}, {now.Add(-time.Second), .16}}, false},
		{"recent_gap", []polyAskSample{{now.Add(-time.Minute), .16}, {now.Add(-3 * time.Second), 0},
			{now.Add(-2500 * time.Millisecond), .16}, {now.Add(-time.Second), .09}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore()
			s.EnablePolyAskHistory()
			s.polyAsks["token"] = tc.samples
			detail := map[string]any{}
			if got := s.PolyJumpAssessment("token", now, l, detail); got == "" {
				t.Fatal("expected an active cooldown")
			}
			if got := detail["cooldown_recheck_eligible"]; got != tc.want {
				t.Fatalf("got %v want %v: %+v", got, tc.want, detail)
			}
		})
	}
}
