package makerarb

import (
	"strings"
	"testing"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
)

func TestWSLinkHealthStaleAndGrace(t *testing.T) {
	var h wsLinkHealth
	now := time.Now().UTC()
	if h.healthy(now) {
		t.Fatalf("empty health must be unhealthy")
	}
	h.markConn(now)
	if !h.healthy(now.Add(30 * time.Second)) {
		t.Fatalf("within connect grace should be healthy")
	}
	if h.healthy(now.Add(wsConnectGrace + time.Second)) {
		t.Fatalf("after connect grace without rx should be unhealthy")
	}
	h.touch(now)
	if !h.healthy(now.Add(3 * time.Minute)) {
		t.Fatalf("within stale window should be healthy")
	}
	if h.healthy(now.Add(wsStaleAfter + time.Second)) {
		t.Fatalf("after stale window should be unhealthy")
	}
}

func TestDiffPairSetsAndHeartbeatFields(t *testing.T) {
	prev := map[string]struct{}{"a": {}, "b": {}}
	next := map[string]struct{}{"b": {}, "c": {}, "d": {}}
	removed, added := diffPairSets(prev, next)
	if removed != 1 || added != 2 {
		t.Fatalf("want removed=1 added=2, got removed=%d added=%d", removed, added)
	}

	fields := buildWSHeartbeatFields(wsHeartbeatSnapshot{
		Pairs:            4,
		MapKeys:          2,
		PairStratDist:    "BINARY_YES_NO=2, HANDICAP_HALF_YES_NO=1, TOTAL_HALF_YES_NO=1",
		MultiLegPairs:    2,
		ActiveQuotes:     5,
		ActivePre:        3,
		ActiveLive:       2,
		TotalSlots:       8,
		ActiveStratDist:  "BINARY_YES_NO=3,HANDICAP_HALF_YES_NO=1,ONE_X2_YES_TRIPLE=1",
		PolyTokens:       8,
		PolySubActive:    true,
		PolyHealthy:      true,
		SXMarkets:        4,
		SXPublicActive:   true,
		SXPublicHealthy:  true,
		SXPrivateWant:    true,
		SXPrivateActive:  true,
		SXPrivateHealthy: true,
		SimMode:          true,
	})
	joined := ""
	for _, f := range fields {
		joined += f.Key + "=" + f.Value + ";"
	}
	if !strings.Contains(joined, "模式=模拟盘") {
		t.Fatalf("missing sim mode: %s", joined)
	}
	if !strings.Contains(joined, "监控盘口分布=BINARY_YES_NO=2, HANDICAP_HALF_YES_NO=1, TOTAL_HALF_YES_NO=1 (含3腿路径盘口=2)") {
		t.Fatalf("missing pair strat dist: %s", joined)
	}
	if !strings.Contains(joined, "在挂单槽位(YES+NO)=5/8 (赛前 3 / 滚球 2)") {
		t.Fatalf("missing active slots: %s", joined)
	}
	if !strings.Contains(joined, "执行策略分布=BINARY_YES_NO=3,HANDICAP_HALF_YES_NO=1,ONE_X2_YES_TRIPLE=1") {
		t.Fatalf("missing active strat dist: %s", joined)
	}
	if !strings.Contains(joined, appcommon.PlatformPolymarket+" WS=4/4 正常") {
		t.Fatalf("poly ratio mismatch: %s", joined)
	}
	if !strings.Contains(joined, appcommon.PlatformSxbet+" 私有WS=1/1 正常") {
		t.Fatalf("private ratio mismatch: %s", joined)
	}
	if !strings.Contains(joined, "状态=心跳正常") {
		t.Fatalf("status mismatch: %s", joined)
	}

	bad := buildWSHeartbeatFields(wsHeartbeatSnapshot{
		Pairs:           1,
		PolySubActive:   true,
		PolyHealthy:     false,
		SXPublicActive:  true,
		SXPublicHealthy: true,
	})
	badJoined := ""
	for _, f := range bad {
		badJoined += f.Key + "=" + f.Value + ";"
	}
	if !strings.Contains(badJoined, "状态=有差异或异常") {
		t.Fatalf("expected abnormal status: %s", badJoined)
	}
}

func TestCountCSVItems(t *testing.T) {
	if n := countCSVItems(""); n != 0 {
		t.Fatalf("empty => 0, got %d", n)
	}
	if n := countCSVItems("a"); n != 1 {
		t.Fatalf("single => 1, got %d", n)
	}
	if n := countCSVItems("a,b,c"); n != 3 {
		t.Fatalf("three => 3, got %d", n)
	}
}

func TestSummarizePairStrategies(t *testing.T) {
	pairs := []QuotePair{
		{
			SXMarketHash: "0x1",
			StrategyType: "BINARY_YES_NO",
			YesHedgeRoutes: []HedgeRoute{
				{StrategyType: "ONE_X2_YES_TRIPLE", Legs: []PolyHedgeLeg{{TokenID: "a"}, {TokenID: "b"}}},
			},
		},
		{
			SXMarketHash: "0x2",
			StrategyType: "HANDICAP_HALF_YES_NO",
		},
		{
			SXMarketHash: "0x3",
			StrategyType: "TOTAL_HALF_YES_NO",
		},
	}
	dist, multi := summarizePairStrategies(pairs)
	want := "BINARY_YES_NO=1, HANDICAP_HALF_YES_NO=1, TOTAL_HALF_YES_NO=1"
	if dist != want || multi != 1 {
		t.Fatalf("got dist=%q multi=%d, want %q / 1", dist, multi, want)
	}
}
