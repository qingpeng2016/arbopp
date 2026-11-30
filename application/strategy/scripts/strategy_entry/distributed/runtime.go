package distributed

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderisk"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderoute"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

type Config struct {
	Node       string
	NodeConfig persistentrepo.NodeConfigRepo
	NodeRoute  persistentrepo.NodeRouteRepo
	Threshold  persistentrepo.ConfigStrategyThresholdRepo
	Stat       persistentrepo.StatKVRepo
}

type Runtime struct {
	config  Config
	profile atomic.Pointer[noderoute.Profile]
	hub     atomic.Pointer[noderelay.Hub]
	guard   atomic.Pointer[noderisk.Guard]
}

func New(config Config) *Runtime {
	return &Runtime{config: config}
}

func (r *Runtime) Profile() *noderoute.Profile { return r.profile.Load() }
func (r *Runtime) Hub() *noderelay.Hub         { return r.hub.Load() }
func (r *Runtime) Guard() *noderisk.Guard      { return r.guard.Load() }

func (r *Runtime) Start(ctx context.Context, beforeHub func(context.Context), onBook noderelay.BookHandler, onHedge noderelay.HedgeHandler) error {
	node := r.config.Node
	if r.config.NodeConfig == nil || r.config.NodeRoute == nil {
		return fmt.Errorf("node %s: node_config/node_route repo not wired", node)
	}
	prof, err := noderoute.Load(ctx, r.config.NodeConfig, r.config.NodeRoute)
	if err != nil {
		return fmt.Errorf("node %s: load route: %w", node, err)
	}
	if prof == nil {
		return fmt.Errorf("node %s: empty profile", node)
	}
	if len(prof.Edges) == 0 {
		return fmt.Errorf("node %s: no enabled routes", node)
	}
	r.profile.Store(prof)
	guard := noderisk.NewGuard(ctx, prof, r.config.Threshold, node)
	r.guard.Store(guard)
	if guard != nil {
		guard.SetStatRepo(r.config.Stat)
	}
	beforeHub(ctx)
	hub := noderelay.NewHub(ctx, prof, onBook, onHedge, nil, guard)
	r.hub.Store(hub)
	if hub == nil {
		r.profile.Store(nil)
		return fmt.Errorf("node %s: relay hub not started", node)
	}
	if guard != nil {
		guard.SetPeerPing(func() {
			if hub := r.Hub(); hub != nil {
				hub.PingPeers()
			}
		})
		guard.Start()
	}
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, "node-relay-started", []notification.FieldPair{
		{Key: "node", Value: prof.NodeCode},
		{Key: "local", Value: prof.LocalPlatform},
		{Key: "listen", Value: prof.RelayListen},
	})
	return nil
}

func (r *Runtime) Stop() {
	if hub := r.hub.Swap(nil); hub != nil {
		hub.Stop()
	}
	if guard := r.guard.Swap(nil); guard != nil {
		guard.Stop()
	}
	r.profile.Store(nil)
}

func (r *Runtime) CanTrade(platform string, local func(string) bool) bool {
	if guard := r.Guard(); guard != nil && !guard.Allow(platform) {
		return false
	}
	if prof := r.Profile(); prof != nil && !prof.IsLocalPlatform(platform) {
		return r.Hub() != nil && prof.EdgeForPlatform(platform) != nil
	}
	return local(platform)
}

func (r *Runtime) MayInitiate(platform string) bool {
	prof := r.Profile()
	return prof == nil || prof.MayInitiateArb(platform)
}

func (r *Runtime) NeedsOfficialWS(platform string) bool {
	prof := r.Profile()
	return prof == nil || prof.ServesOfficialWS(platform)
}

func (r *Runtime) NeedsMirror(platform string) bool {
	prof := r.Profile()
	platform = strings.ToUpper(strings.TrimSpace(platform))
	return prof != nil && !prof.ServesOfficialWS(platform) && prof.EdgeForPlatform(platform) != nil
}
