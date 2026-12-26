package onextwo

import (
	"errors"
	"reflect"
	"sort"
	"sync"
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
	var mu sync.Mutex
	_, errs, _ := fireTriple(func(index int, _ bool, _, _ float64, _ uint8) (watchgroup.SendResult, error) {
		mu.Lock()
		calls = append(calls, pick.Legs[index].Platform)
		mu.Unlock()
		return watchgroup.SendResult{Fill: 1}, nil
	}, pick)
	sort.Strings(calls)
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
	var mu sync.Mutex
	_, errs, _ := fireTriple(func(index int, _ bool, _, _ float64, _ uint8) (watchgroup.SendResult, error) {
		mu.Lock()
		calls = append(calls, pick.Legs[index].Platform)
		mu.Unlock()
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
	var mu sync.Mutex
	_, errs, _ := fireCross(func(index int, _ bool, _, _ float64, _ uint8) (watchgroup.SendResult, error) {
		mu.Lock()
		calls = append(calls, pick.Legs[index].Platform)
		mu.Unlock()
		return watchgroup.SendResult{Fill: 1}, nil
	}, pick)
	if !reflect.DeepEqual(calls, []string{appcommon.PlatformFB, appcommon.PlatformPolymarket, appcommon.PlatformPolymarket}) {
		t.Fatalf("call order = %#v", calls)
	}
	if errs[1] != nil || errs[2] != nil {
		t.Fatalf("unexpected errors: %#v", errs)
	}
}

func TestTwoFBSelectionsMustBothConfirmBeforePoly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second watchgroup.SendResult
		err    error
		want   []int
	}{
		{"both filled", watchgroup.SendResult{Fill: 1}, nil, []int{0, 2, 1}},
		{"rejected", watchgroup.SendResult{}, errors.New("market closed"), []int{0, 2}},
		{"pending", watchgroup.SendResult{Pending: true, Fill: 1}, nil, []int{0, 2}},
		{"partial", watchgroup.SendResult{Fill: .5}, nil, []int{0, 2}},
		{"ordered only", watchgroup.SendResult{OrderedQty: 1}, nil, []int{0, 2}},
		{"relay only", watchgroup.SendResult{RoutedPeer: true}, nil, []int{0, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pick := sequencePick("FB", "POLYMARKET", "FB")
			var calls []int
			var mu sync.Mutex
			fills, errs, _ := fireTriple(func(i int, _ bool, _, qty float64, sideNo uint8) (watchgroup.SendResult, error) {
				if int(sideNo) != i+1 {
					t.Errorf("wrong side number %d for %d", sideNo, i)
				}
				mu.Lock()
				calls = append(calls, i)
				mu.Unlock()
				if i == 2 {
					return tc.second, tc.err
				}
				return watchgroup.SendResult{Fill: qty}, nil
			}, pick)
			sort.Ints(calls)
			want := append([]int(nil), tc.want...)
			sort.Ints(want)
			if !reflect.DeepEqual(calls, want) || fills[0] != 1 || (errs[1] != nil) != (len(tc.want) == 2) {
				t.Fatalf("calls=%v fills=%v errors=%v", calls, fills, errs)
			}
		})
	}
}

func TestFireTripleUsesFlexibleLegQuantities(t *testing.T) {
	pick := sequencePick("POLYMARKET", "FB", "POLYMARKET")
	pick.Qty = 8
	pick.QtyByLeg = [3]float64{8, 8.68, 8}
	var got []float64
	var mu sync.Mutex
	_, errs, _ := fireTriple(func(index int, _ bool, _, qty float64, _ uint8) (watchgroup.SendResult, error) {
		mu.Lock()
		got = append(got, qty)
		mu.Unlock()
		return watchgroup.SendResult{Fill: qty}, nil
	}, pick)
	sort.Float64s(got)
	if !reflect.DeepEqual(got, []float64{8.68, 8.68, 8.68}) || errs[0] != nil || errs[1] != nil || errs[2] != nil {
		t.Fatalf("quantities=%v errors=%v", got, errs)
	}
}

func TestFireTripleUsesActualFBFillForPolyHedge(t *testing.T) {
	pick := sequencePick(appcommon.PlatformPolymarket, appcommon.PlatformFB, appcommon.PlatformPolymarket)
	pick.QtyByLeg = [3]float64{8, 8, 8}
	got := make(map[int]float64)
	var mu sync.Mutex
	_, errs, _ := fireTriple(func(index int, _ bool, _, qty float64, _ uint8) (watchgroup.SendResult, error) {
		mu.Lock()
		got[index] = qty
		mu.Unlock()
		if index == 1 {
			return watchgroup.SendResult{Fill: 8.68}, nil
		}
		return watchgroup.SendResult{Fill: qty}, nil
	}, pick)
	if got[1] != 8 || got[0] != 8.68 || got[2] != 8.68 || errs[0] != nil || errs[1] != nil || errs[2] != nil {
		t.Fatalf("quantities=%v errors=%v", got, errs)
	}
}

func TestFireTripleAppendHookRunsBetweenFBAndPoly(t *testing.T) {
	pick := sequencePick(appcommon.PlatformPolymarket, appcommon.PlatformFB, appcommon.PlatformPolymarket)
	var calls []string
	var mu sync.Mutex
	_, errs, _ := fireTripleWithHook(func(index int, _ bool, _, qty float64, _ uint8) (watchgroup.SendResult, error) {
		mu.Lock()
		calls = append(calls, "send:"+pick.Legs[index].Platform)
		mu.Unlock()
		return watchgroup.SendResult{Fill: qty}, nil
	}, pick, func(index int, qty float64, result watchgroup.SendResult) {
		if index != 1 || qty != 1 || result.Fill != 1 {
			t.Fatalf("unexpected append hook: index=%d qty=%v result=%+v", index, qty, result)
		}
		mu.Lock()
		calls = append(calls, "append")
		mu.Unlock()
	})
	if len(calls) != 4 || calls[0] != "send:FB" || calls[1] != "append" || calls[2] != "send:POLYMARKET" || calls[3] != "send:POLYMARKET" {
		t.Fatalf("call order = %#v", calls)
	}
	if errs[0] != nil || errs[1] != nil || errs[2] != nil {
		t.Fatalf("unexpected errors: %#v", errs)
	}
}
