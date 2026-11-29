package noderisk

import (
	"context"
	"encoding/json"
	"time"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

const (
	statGroupRelayRisk = "relay_risk"
	statKeyPeerRTTMs   = "peer_rtt_ms"
)

type peerRTTPayload struct {
	Node        string                       `json:"node"`
	UpdatedAtMs int64                        `json:"updated_at_ms"`
	MaxLimitMs  float64                      `json:"max_limit_ms"`
	ByPlatform  map[string]peerRTTPlatform   `json:"by_platform"`
}

type peerRTTPlatform struct {
	MinMs    float64 `json:"min_ms"`
	MaxMs    float64 `json:"max_ms"`
	AvgMs    float64 `json:"avg_ms"`
	LastMs   float64 `json:"last_ms"`
	Samples  int64   `json:"samples"`
}

func (g *Guard) recordRTTSample(platform string, rtt time.Duration) {
	if g == nil || rtt <= 0 {
		return
	}
	ms := float64(rtt) / float64(time.Millisecond)
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.platState(platform)
	st.lastRTT = rtt
	st.lastRTTAt = time.Now()
	st.rttCount++
	st.rttSumMs += ms
	if !st.rttStatsOn {
		st.rttMinMs = ms
		st.rttMaxMs = ms
		st.rttStatsOn = true
	} else {
		if ms < st.rttMinMs {
			st.rttMinMs = ms
		}
		if ms > st.rttMaxMs {
			st.rttMaxMs = ms
		}
	}
}

func (g *Guard) flushRTTStatsAsync() {
	if g == nil || g.statRepo == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = g.flushRTTStats(ctx)
	}()
}

func (g *Guard) flushRTTStats(ctx context.Context) error {
	cfg := g.Config()
	payload := peerRTTPayload{
		Node:        g.nodeCode,
		UpdatedAtMs: time.Now().UnixMilli(),
		MaxLimitMs:  float64(cfg.MaxRTT) / float64(time.Millisecond),
		ByPlatform:  make(map[string]peerRTTPlatform),
	}
	g.mu.RLock()
	for _, plat := range g.platforms {
		st, ok := g.plat[plat]
		if !ok || st == nil || !st.rttStatsOn || st.rttCount == 0 {
			continue
		}
		lastMs := 0.0
		if st.lastRTT > 0 {
			lastMs = float64(st.lastRTT) / float64(time.Millisecond)
		}
		payload.ByPlatform[plat] = peerRTTPlatform{
			MinMs:   roundMs(st.rttMinMs),
			MaxMs:   roundMs(st.rttMaxMs),
			AvgMs:   roundMs(st.rttSumMs / float64(st.rttCount)),
			LastMs:  roundMs(lastMs),
			Samples: st.rttCount,
		}
	}
	g.mu.RUnlock()
	if len(payload.ByPlatform) == 0 {
		return nil
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	row := &persistententity.StatKV{
		GroupName:   statGroupRelayRisk,
		ItemKey:     statKeyPeerRTTMs,
		ItemValue:   string(raw),
		ValueType:   "json",
		Description: "节点 relay 内网 PING-PONG RTT 统计（min/max/avg/last/samples）；风控后台周期更新，不占 WS 热路径",
		SortNo:      0,
		IsEnabled:   1,
	}
	return g.statRepo.UpsertBatch(ctx, nil, []*persistententity.StatKV{row})
}

// SetStatRepo 可选：写入 stat_kv relay_risk.peer_rtt_ms。
func (g *Guard) SetStatRepo(repo persistentrepo.StatKVRepo) {
	if g == nil {
		return
	}
	g.statRepo = repo
}

func roundMs(v float64) float64 {
	if v < 0 {
		return 0
	}
	return float64(int64(v*100+0.5)) / 100
}