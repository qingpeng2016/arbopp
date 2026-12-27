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
		Outcomes: w.Outcomes,

		BeginTimeline: w.beginFireTimeline, EndTimeline: w.endFireTimeline,
	}
	if w.entry != nil {
		execution.SendLocal = w.sendLocalLeg
	}
	execution.Bind(&w.Ops)
}

// sendLocalLeg is the shared exchange boundary for ALL and legs owned by this node.
func (w *watch) sendLocalLeg(outcomeIndex int, platform string, buyYes bool, px, qty float64) (watchgroup.SendResult, error) {
	oc := &w.Outcomes[outcomeIndex]
	if strings.EqualFold(platform, appcommon.PlatformSxbet) {
		return watchgroup.SendResult{}, errors.New("SXBET execution disabled: only FB and POLYMARKET are allowed")
	}
	if w.Ops.SimOrdersEnabled != nil && w.Ops.SimOrdersEnabled() {
		return w.sendMockLeg(outcomeIndex, buyYes, px, qty, 0)
	}
	if strings.EqualFold(platform, appcommon.PlatformFB) {
		return w.sendFBLeg(outcomeIndex, buyYes, px, qty, false)
	}
	c := w.entry.credsNow()
	orderQty := qty
	view, now := w.StrategySnapshot()
	if strings.EqualFold(platform, appcommon.PlatformPolymarket) {
		token := strings.TrimSpace(oc.YesTokenID)
		if !buyYes {
			token = strings.TrimSpace(oc.NoTokenID)
		}
		b, _ := view.Get(appcommon.PlatformPolymarket, token)
		plan, err := broker.PlanPolyBuy(px, qty, w.predictSlippage().Abs, w.entry.Params().MaxOrderAmount, b, now)
		if err != nil {
			return watchgroup.SendResult{}, err
		}
		w.recordPreAPI(platform)
		res, err := broker.SendPoly(w.entry.poly, broker.PolyCreds{Account: c.poly, OK: c.polyOK}, token, plan.Limit, plan.Size, true,
			outcomeIndex < len(w.negRisk) && w.negRisk[outcomeIndex])
		res.PolyBuy = &plan
		w.mergeSendTiming(platform, res.Timing)
		return res, err
	}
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
	if w.entry == nil {
		return watchgroup.SendResult{}, errors.New("FB user token is not ready")
	}
	sess := w.entry.FBUserSession()
	if !sess.Ready() {
		return watchgroup.SendResult{}, errors.New("FB user token is not ready")
	}
	if err := w.entry.waitFBSubmitTurn(context.Background()); err != nil {
		return watchgroup.SendResult{}, err
	}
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

func (w *watch) sendMockLeg(outcomeIndex int, buyYes bool, px, qty float64, _ uint8) (watchgroup.SendResult, error) {
	platform := strings.ToUpper(strings.TrimSpace(w.Outcomes[outcomeIndex].Platform))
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
