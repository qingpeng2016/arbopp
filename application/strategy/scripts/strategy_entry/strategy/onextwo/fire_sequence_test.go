package onextwo

import (
	"errors"
	"reflect"
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

func sequencePick(platforms ...string) TriplePick {
	var pick TriplePick
	pick.LegCount = len(platforms)
	pick.Qty = 1
	for i, platform := range platforms {
		pick.Legs[i] = yesno.ExecSide{Side: yesno.Side{Index: i}, Platform: platform}
		pick.Prices[i] = .4
	}
	return pick
}

func TestFireTripleFBFirstAndPolySerial(t *testing.T) {
	pick := sequencePick(appcommon.PlatformPolymarket, appcommon.PlatformFB, appcommon.PlatformPolymarket)
	var calls []string
	_, errs, _ := fireTriple(func(index int, _ bool, _, _ float64, _ uint8) (watchgroup.SendResult, error) {
		calls = append(calls, pick.Legs[index].Platform)
		return watchgroup.SendResult{Fill: 1}, nil
	}, pick)
	if !reflect.DeepEqual(calls, []string{appcommon.PlatformFB, appcommon.PlatformPolymarket, appcommon.PlatformPolymarket}) {
		t.Fatalf("call order = %#v", calls)
	}
	if errs[1] != nil || errs[2] != nil {
		t.Fatalf("unexpected errors: %#v", errs)
	}
}

func TestFireTripleFBFailureDoesNotSendPoly(t *testing.T) {
	pick := sequencePick(appcommon.PlatformFB, appcommon.PlatformPolymarket, appcommon.PlatformPolymarket)
	var calls []string
	_, errs, _ := fireTriple(func(index int, _ bool, _, _ float64, _ uint8) (watchgroup.SendResult, error) {
		calls = append(calls, pick.Legs[index].Platform)
		return watchgroup.SendResult{}, errors.New("fb rejected")
	}, pick)
	if !reflect.DeepEqual(calls, []string{appcommon.PlatformFB}) {
		t.Fatalf("call order = %#v", calls)
	}
	if errs[0] == nil {
		t.Fatal("expected FB error")
	}
}

func TestFireCrossFBFirstAndPolySerial(t *testing.T) {
	pick := sequencePick(appcommon.PlatformPolymarket, appcommon.PlatformFB, appcommon.PlatformPolymarket)
	var calls []string
	_, errs, _ := fireCross(func(index int, _ bool, _, _ float64, _ uint8) (watchgroup.SendResult, error) {
		calls = append(calls, pick.Legs[index].Platform)
		return watchgroup.SendResult{Fill: 1}, nil
	}, pick)
	if !reflect.DeepEqual(calls, []string{appcommon.PlatformFB, appcommon.PlatformPolymarket, appcommon.PlatformPolymarket}) {
		t.Fatalf("call order = %#v", calls)
	}
	if errs[1] != nil || errs[2] != nil {
		t.Fatalf("unexpected errors: %#v", errs)
	}
}
