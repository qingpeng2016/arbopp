package makerarb

import (
	"context"
	"sync"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/wsbookqueue"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
)

// BotEntry 供主进程 Scheduler（bot_schedule_config）统一调度的长驻适配封装。
// 完全独立于 strategy_entry：首次 Run 启动后台 Runner，后续周期幂等返回；
// 当 bot_schedule_config 禁用或主进程退出时，Stop 会立刻触发优雅停机并撤光挂单。
type BotEntry struct {
	runner *Runner

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// NewBotEntry 供 boot/boot.go dig 容器自动装配。
func NewBotEntry(
	markerRepo persistentrepo.ConfigStrategyMarkerRepo,
	marketRepo persistentrepo.MarketRepo,
	outcomeRepo persistentrepo.MarketOutcomeRepo,
	platformRepo persistentrepo.PlatformRepo,
	accountRepo persistentrepo.AccountRepo,
	orderRepo persistentrepo.ArbBinaryOrderRepo,
	profitRepo persistentrepo.MakerArbProfitRepo,
	wsBookQueue *wsbookqueue.Queue,
	sxRepo httprepo.SxbetRepo,
	polyRepo httprepo.PolymarketRepo,
) *BotEntry {
	var pusher WSBookQueuePusher
	if wsBookQueue != nil {
		pusher = wsBookQueue
	}
	return &BotEntry{
		runner: NewRunner(RunnerDeps{
			MarkerRepo:   markerRepo,
			MarketRepo:   marketRepo,
			OutcomeRepo:  outcomeRepo,
			PlatformRepo: platformRepo,
			AccountRepo:  accountRepo,
			OrderRepo:    orderRepo,
			ProfitRepo:   profitRepo,
			WSBookQueue:  pusher,
			SXRepo:       sxRepo,
			PolyRepo:     polyRepo,
		}),
	}
}

// Run 幂等启动后台 Maker 套利主循环（已运行时直接返回）。
func (b *BotEntry) Run(context.Context) {
	if b == nil || b.runner == nil {
		return
	}
	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	b.running = true
	b.cancel = cancel
	b.done = done
	b.mu.Unlock()

	go func() {
		defer close(done)
		if err := b.runner.Run(ctx); err != nil && ctx.Err() == nil {
			logger.WarnZ(context.Background(), "maker_arb-bot-entry-exited", zap.Error(err))
		}
		b.mu.Lock()
		b.running = false
		b.cancel = nil
		b.mu.Unlock()
	}()
}

// Stop 优雅停止后台 Runner 并等待全部挂单撤完。
func (b *BotEntry) Stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	cancel := b.cancel
	done := b.done
	b.running = false
	b.cancel = nil
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		logger.WarnZ(context.Background(), "maker_arb-bot-entry-stop-timeout")
	}
}

// IsRunning 返回当前后台循环是否正在运行（便于状态检查与测试）。
func (b *BotEntry) IsRunning() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}
