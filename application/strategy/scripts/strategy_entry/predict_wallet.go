package strategyentry

import (
	"context"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

type predictWalletWatch struct {
	account entity.PredictAccount
	cancel  context.CancelFunc
}

func (w *predictWalletWatch) stop() {
	if w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
}

func (e *Entry) refreshPredictWallet(ctx context.Context, watch *predictWalletWatch, sim bool) {
	wallet, ok := e.predict.(interface {
		WatchWalletOrders(context.Context, entity.PredictAccount)
	})
	if !ok {
		return
	}
	c := e.credsNow()
	if e.distributed != nil {
		profile := e.distributed.Profile()
		if profile == nil || !profile.IsLocalPlatform(appcommon.PlatformPredict) {
			watch.stop()
			return
		}
	}
	if sim || !c.predictOK {
		watch.stop()
		return
	}
	if watch.cancel != nil && watch.account == c.predict {
		return
	}
	watch.stop()
	walletCtx, cancel := context.WithCancel(ctx)
	watch.account, watch.cancel = c.predict, cancel
	go wallet.WatchWalletOrders(walletCtx, c.predict)
}
