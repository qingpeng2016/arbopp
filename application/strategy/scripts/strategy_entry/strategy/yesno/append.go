package yesno

import (
	"context"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

// appendPublisherForPick creates the callback used at the original FB barrier.
// It intentionally does not acquire the normal map lock. The original order is
// already in flight, and append is an explicit same-match burst.
func (r *Runner) appendPublisher(sourceArbOppNo string, pick FilledPick, sender watchgroup.LegSender, fbQty, maxCost float64, trigger time.Time) appendPublisher {
	if r == nil || r.w == nil || sender == nil || r.w.Ops.PublishAppend == nil || pick.mockOnly() || r.w.Ops.SimOrdersEnabled != nil && r.w.Ops.SimOrdersEnabled() {
		return nil
	}
	if !isFBPolyPair(pick.Yes.Platform, pick.No.Platform) {
		return nil
	}
	return func(fb Side, fbBuyYes, polyBuyYes bool, poly Side, qty float64, _ watchgroup.SendResult) {
		fbIndex := fb.Index
		r.w.Ops.PublishAppend(sourceArbOppNo, r.w.MapKey, fbIndex, fbBuyYes, SidePx(fb, fbBuyYes), qty, func() (string, bool) {
			return r.executeAppend(sourceArbOppNo, pick, sender, fbQty, maxCost, trigger)
		})
	}
}

func (r *Runner) executeAppend(sourceArbOppNo string, pick FilledPick, sender watchgroup.LegSender, fbQty, maxCost float64, trigger time.Time) (string, bool) {
	if r == nil || r.w == nil || sender == nil || r.w.Context().Err() != nil {
		return "", false
	}
	appendArbOppNo := newArbID()
	fireStart := time.Now()
	var yesRes, noRes watchgroup.SendResult
	var yesErr, noErr error
	var timeListJSON string
	snd := outcomeSender{r: r, send: sender, notifyLegs: false}
	fireFn := func() {
		yesRes, noRes, yesErr, noErr = fireWithAppend(snd, pick.Yes, pick.No, pick.YesBuyYes, pick.NoBuyYes, fbQty, maxCost, nil)
		if r.w.Ops.FireTimeListJSON != nil {
			timeListJSON = r.w.Ops.FireTimeListJSON()
		}
	}
	triggerMs := trigger.UnixMilli()
	if triggerMs <= 0 {
		triggerMs = time.Now().UnixMilli()
	}
	if r.w.Ops.WithFireArbID != nil {
		r.w.Ops.WithFireArbID(appendArbOppNo, strategyTypeYesNo, triggerMs, fireFn)
	} else {
		fireFn()
	}

	fbRes, fbErr := yesRes, yesErr
	if strings.EqualFold(pick.No.Platform, appcommon.PlatformFB) {
		fbRes, fbErr = noRes, noErr
	}
	if !fbRes.FBConfirmed(fbErr, fbQty) {
		return "", false
	}

	appendPick := pick
	appendPick.At = time.Now().UTC()
	hit := r.buildGrabHit(appendPick, r.limits())
	hit.DryRun = false
	hit.ArbOppNo = appendArbOppNo
	hit.TimeListJSON = timeListJSON
	hit.YesFill, hit.NoFill = yesRes.Fill, noRes.Fill
	hit.YesErr, hit.NoErr = yesErr, noErr
	hit.YesSend, hit.NoSend = yesRes, noRes
	fireEnd := time.Now()
	platforms := []string{pick.Yes.Platform, pick.No.Platform}
	trace := FireTraceBase(appendArbOppNo, appcommon.PlatformFB, trigger, fireStart, fireStart, fireEnd, platforms, r.w.Ops.BookAgeMs)
	execution := map[string]any{
		"ordered":           true,
		"append":            true,
		"source_arb_opp_no": sourceArbOppNo,
		"order_qty":         pick.Qty,
		"fills":             []float64{yesRes.Fill, noRes.Fill},
		"poly_buy_plans":    []*watchgroup.PolyBuyPlan{yesRes.PolyBuy, noRes.PolyBuy},
	}
	hit.ExtData = ExtDataJSON(trace, execution)
	ctx, cancel := context.WithTimeout(r.w.Context(), 15*time.Second)
	defer cancel()
	if !SaveGrabHit(ctx, r.grabPersist(), r.w.MapKey, hit) {
		return "", false
	}
	return appendArbOppNo, true
}
