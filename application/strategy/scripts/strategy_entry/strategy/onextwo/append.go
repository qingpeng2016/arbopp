package onextwo

import (
	"context"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

// appendPublisherForTriple publishes a same-pick FB→POLY burst after the
// original FB leg is confirmed and before the original POLY legs are sent.
func (r *Runner) appendPublisherForTriple(sourceArbOppNo string, pick TriplePick, sender watchgroup.LegSender, trigger time.Time) func(int, float64, watchgroup.SendResult) {
	if r == nil || r.w == nil || sender == nil || r.w.Ops.PublishAppend == nil || r.w.Ops.SimOrdersEnabled != nil && r.w.Ops.SimOrdersEnabled() {
		return nil
	}
	fbCount, polyCount := 0, 0
	for i := 0; i < pick.count(); i++ {
		switch {
		case strings.EqualFold(pick.Legs[i].Platform, appcommon.PlatformFB):
			fbCount++
		case strings.EqualFold(pick.Legs[i].Platform, appcommon.PlatformPolymarket):
			polyCount++
		}
	}
	if fbCount != 1 || polyCount == 0 {
		return nil
	}
	return func(fbIndex int, qty float64, _ watchgroup.SendResult) {
		fb := pick.Legs[fbIndex]
		fbBuyYes := pick.buyYesAt(fbIndex)
		r.w.Ops.PublishAppend(sourceArbOppNo, r.w.MapKey, fb.Index, fbBuyYes, pick.Prices[fbIndex], qty, func() (string, bool) {
			return r.executeAppendTriple(sourceArbOppNo, pick, sender, trigger)
		})
	}
}

func (r *Runner) executeAppendTriple(sourceArbOppNo string, pick TriplePick, sender watchgroup.LegSender, trigger time.Time) (string, bool) {
	if r == nil || r.w == nil || sender == nil || r.w.Context().Err() != nil {
		return "", false
	}
	appendArbOppNo := yesno.NewArbID()
	fireStart := time.Now()
	var fills [3]float64
	var fillErrs [3]error
	var sends [3]watchgroup.SendResult
	var timeListJSON string
	fireFn := func() {
		fills, fillErrs, sends = fireTriple(sender, pick)
		if r.w.Ops.FireTimeListJSON != nil {
			timeListJSON = r.w.Ops.FireTimeListJSON()
		}
	}
	triggerMs := trigger.UnixMilli()
	if triggerMs <= 0 {
		triggerMs = time.Now().UnixMilli()
	}
	if r.w.Ops.WithFireArbID != nil {
		r.w.Ops.WithFireArbID(appendArbOppNo, pick.Kind, triggerMs, fireFn)
	} else {
		fireFn()
	}
	for i := 0; i < pick.count(); i++ {
		if strings.EqualFold(pick.Legs[i].Platform, appcommon.PlatformFB) && !sends[i].FBConfirmed(fillErrs[i], pick.qtyAt(i)) {
			return "", false
		}
	}

	appendPick := pick
	appendPick.At = time.Now().UTC()
	hit := GrabHit{
		Pick:         appendPick,
		Legs:         r.snapTripleLegs(appendPick),
		Limits:       r.limits(),
		ArbOppNo:     appendArbOppNo,
		TimeListJSON: timeListJSON,
		Fills:        fills,
		FillErrs:     fillErrs,
		Sends:        sends,
	}
	fireEnd := time.Now()
	platforms := make([]string, 0, pick.count())
	for i := 0; i < pick.count(); i++ {
		platforms = append(platforms, pick.Legs[i].Platform)
	}
	trace := yesno.FireTraceBase(appendArbOppNo, appcommon.PlatformFB, trigger, fireStart, fireStart, fireEnd, platforms, r.w.Ops.BookAgeMs)
	hit.ExtData = yesno.ExtDataJSON(pick.SizeCheck.Snapshot, nil, trace, map[string]any{
		"ordered":           true,
		"append":            true,
		"source_arb_opp_no": sourceArbOppNo,
		"order_qty":         pick.Qty,
		"fills":             fills,
		"poly_buy_plans":    [3]*watchgroup.PolyBuyPlan{sends[0].PolyBuy, sends[1].PolyBuy, sends[2].PolyBuy},
	})
	ctx, cancel := context.WithTimeout(r.w.Context(), 15*time.Second)
	defer cancel()
	if !SaveGrabHit(ctx, r.persistDeps(), r.w.MapKey, hit) {
		return "", false
	}
	return appendArbOppNo, true
}
