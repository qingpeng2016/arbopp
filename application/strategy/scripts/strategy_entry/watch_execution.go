package strategyentry

import (
	"context"
	"errors"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/standalone"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

func (w *watch) bindExecution() {
	if w.entry != nil && w.entry.distributed != nil {
		w.bindDistributedExecution()
		return
	}
	execution := &standalone.WatchExecution{
		Outcomes: w.Outcomes, CanTradeLocal: w.canTradeLocal,

		BeginTimeline: w.beginFireTimeline, EndTimeline: w.endFireTimeline,
	}
	if w.entry != nil {
		execution.SendLocal = w.sendLocalLeg
	}
	execution.Bind(&w.Ops)
}

func (w *watch) canTradeLocal(platform string) bool {
	return w.entry != nil && w.entry.canTradeLocalCreds(strings.ToUpper(strings.TrimSpace(platform)))
}

// sendLocalLeg is the shared exchange boundary for ALL and legs owned by this node.
func (w *watch) sendLocalLeg(outcomeIndex int, platform string, buyYes bool, px, qty float64) (watchgroup.SendResult, error) {
	oc := &w.Outcomes[outcomeIndex]
	if strings.EqualFold(platform, appcommon.PlatformFB) {
		return w.sendFBLeg(outcomeIndex, buyYes, px, qty, false)
	}
	if w.entry.Params().SimOrdersEnabled {
		return w.sendMockLeg(outcomeIndex, buyYes, px, qty, 0)
	}
	c := w.entry.credsNow()
	orderQty := qty
	view, _ := w.StrategySnapshot()
	es, esOK := yesno.QuoteExecSide(w.Watch, view, outcomeIndex)
	if esOK {
		orderQty = es.OrderShares(buyYes, qty)
	}
	w.recordPreAPI(platform)
	res, err := broker.SendOnOutcome(
		w.entry.poly, w.entry.kalshi, w.entry.predict, w.entry.sxbet,
		broker.PolyCreds{Account: c.poly, OK: c.polyOK},
		broker.KalshiCreds{Account: c.kalshi, OK: c.kalshiOK},
		broker.PredictCreds{Account: c.predict, OK: c.predictOK},
		broker.SxbetCreds{Account: c.sxbet, OK: c.sxbetOK},
		oc, buyYes, px, orderQty,
		outcomeIndex < len(w.negRisk) && w.negRisk[outcomeIndex],
		w.predictSlippage(),
	)
	if esOK {
		res.Fill = es.FillToNet(buyYes, res.Fill)
	}
	if res.Timing.KnownMS == 0 && err == nil {
		now := time.Now().UnixMilli()
		res.Timing.KnownMS = now
		if res.Timing.ExchangeMS == 0 {
			res.Timing.ExchangeMS = now
		}
	}
	w.mergeSendTiming(platform, res.Timing)
	return res, err
}

func (w *watch) sendFBLeg(outcomeIndex int, buyYes bool, px, qty float64, dryRun bool) (watchgroup.SendResult, error) {
	if w.entry != nil {
		if sess := w.entry.FBUserSession(); sess.Ready() {
			w.recordPreAPI(appcommon.PlatformFB)
			res, err := broker.SendFBUser(
				context.Background(),
				sess.APIBase,
				sess.Token,
				&w.Outcomes[outcomeIndex],
				buyYes,
				qty,
				px,
				broker.FBSendOpts{MapKey: w.MapKey, DryRun: dryRun, DeadlineMS: 5_000},
			)
			if res.Timing.KnownMS == 0 && err == nil {
				now := time.Now().UnixMilli()
				res.Timing.KnownMS = now
				if res.Timing.ExchangeMS == 0 {
					res.Timing.ExchangeMS = now
				}
			}
			w.mergeSendTiming(appcommon.PlatformFB, res.Timing)
			return res, err
		}
	}
	if w.entry == nil || w.entry.fbExecutor == nil {
		return watchgroup.SendResult{}, errors.New("FB browser executor is not configured")
	}
	platform := strings.ToUpper(strings.TrimSpace(w.Outcomes[outcomeIndex].Platform))
	w.recordPreAPI(platform)
	res, err := broker.SendFB(
		context.Background(),
		w.entry.fbExecutor,
		&w.Outcomes[outcomeIndex],
		buyYes,
		qty,
		px,
		broker.FBSendOpts{MapKey: w.MapKey, DryRun: dryRun, DeadlineMS: 5_000},
	)
	if res.Timing.KnownMS == 0 && err == nil {
		now := time.Now().UnixMilli()
		res.Timing.KnownMS = now
		if res.Timing.ExchangeMS == 0 {
			res.Timing.ExchangeMS = now
		}
	}
	w.mergeSendTiming(platform, res.Timing)
	return res, err
}

func (w *watch) sendMockLeg(outcomeIndex int, buyYes bool, px, qty float64, _ uint8) (watchgroup.SendResult, error) {
	platform := strings.ToUpper(strings.TrimSpace(w.Outcomes[outcomeIndex].Platform))
	if strings.EqualFold(platform, appcommon.PlatformFB) {
		return w.sendFBLeg(outcomeIndex, buyYes, px, qty, false)
	}
	w.recordPreAPI(platform)
	res := broker.SimulateSend(px, qty)
	now := time.Now().UnixMilli()
	res.Timing = watchgroup.LegTiming{PreAPIMS: now, KnownMS: now, ExchangeMS: now}
	w.mergeSendTiming(platform, res.Timing)
	return res, nil
}

func (w *watch) predictSlippage() broker.PredictSlippage {
	if w.entry == nil {
		return broker.PredictSlippage{Abs: 0.03}
	}
	p := w.entry.Params()
	abs := p.PredictSlippage
	if !(abs > 0) {
		abs = 0.03
	}
	return broker.PredictSlippage{Abs: abs}
}

func (w *watch) flattenOnOutcome(outcomeIndex int, boughtYes bool, mine, other float64) {
	if outcomeIndex < 0 || outcomeIndex >= len(w.Outcomes) || w.entry == nil || mine <= 0 || other > 0 {
		return
	}
	oc := &w.Outcomes[outcomeIndex]
	c := w.entry.credsNow()
	qty := mine
	view, _ := w.StrategySnapshot()
	if es, esOK := yesno.QuoteExecSide(w.Watch, view, outcomeIndex); esOK {
		qty = es.OrderShares(boughtYes, mine)
	}
	broker.FlattenOnOutcome(
		w.entry.poly, w.entry.kalshi, w.entry.predict, w.entry.sxbet,
		broker.PolyCreds{Account: c.poly, OK: c.polyOK},
		broker.KalshiCreds{Account: c.kalshi, OK: c.kalshiOK},
		broker.PredictCreds{Account: c.predict, OK: c.predictOK},
		broker.SxbetCreds{Account: c.sxbet, OK: c.sxbetOK},
		oc, boughtYes, qty, 0,
		outcomeIndex < len(w.negRisk) && w.negRisk[outcomeIndex],
		w.predictSlippage(),
	)
}
