package yesno

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

func TestGrabOnePolymarketSxbet(t *testing.T) {
	t.Setenv("RUN_NODE", "ALL")
	logger.NewLogger("strategy-test", t.TempDir(), zap.ErrorLevel)
	tests := []struct {
		name        string
		reason      string
		maxOrderQty float64
		lock        bool
	}{
		{name: "fires both legs", maxOrderQty: 80, lock: true},
		{name: "lock busy", reason: "map_key_lock_unavailable", maxOrderQty: 80},
		{name: "size check failed", reason: "size_check_failed", maxOrderQty: 0.01, lock: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const poly, sx = appcommon.PlatformPolymarket, appcommon.PlatformSxbet
				fixture := "v1|英超|epl-ars-sun-2026-11-21"
				start := "2026-11-21 16:00:00"
				name, sxName := "Will Arsenal win", "Arsenal vs Not Arsenal [1X2]"
				comp, slug := "英超", "epl-ars-sun-2026-11-21-ars"
				ticks := book.NewStore()
				now := time.Now().UTC()
				ticks.ApplyPolyBook("py", nil, []book.Level{{Price: .42, Size: 80}}, .01, 1, now)
				ticks.ApplySxbetBook("sx", nil, nil, now)
				ticks.ApplySxbetNotAsksBook("sx", []book.Level{{Price: .35, Size: 80}}, now)
				opps := &captureOpportunityRepo{}
				orders := &captureRelayOrderRepo{}
				w := &watchgroup.Watch{
					Ctx: t.Context(), MapKey: fixture, Books: ticks,
					MarketsByRowID: map[uint]entity.Market{
						1: {EventStartTime: &start}, 2: {EventStartTime: &start},
					},
					Outcomes: []entity.MarketOutcome{
						{ID: 1, MarketRowID: 1, Platform: poly, PlatformMarketOutcomeID: "pm", OutcomeType: "moneyline",
							MapKey: &fixture, OutcomeName: &name, Competition: &comp, Slug: &slug, YesTokenID: "py"},
						{ID: 2, MarketRowID: 2, Platform: sx, PlatformMarketOutcomeID: "sx", OutcomeType: "moneyline",
							MapKey: &fixture, OutcomeName: &sxName, Competition: &comp, Slug: &slug},
					},
					Ops: watchgroup.Ops{
						StrategyParams:       func() (float64, float64) { return .94, tt.maxOrderQty },
						TryAcquireMapKeyFire: func(string) bool { return tt.lock },
						OppRepo:              func() repository.ArbBinaryOpportunityRepo { return opps },
						OrderRepo:            func() repository.ArbBinaryOrderRepo { return orders },
						SendOnOutcome: func(_ int, _ bool, _, qty float64, _ uint8) (watchgroup.SendResult, error) {
							if tt.reason != "" {
								t.Error("called send for a blocked opportunity")
							}
							return watchgroup.SendResult{Fill: qty}, nil
						},
					},
				}
				r := Entry(w)

				r.OnBookUpdate(1, poly, now)
				synctest.Wait()
				if tt.reason != "" {
					r.OnBookUpdate(1, poly, now)
					synctest.Wait()
				}
				if len(opps.rows) != 1 {
					t.Fatalf("opportunity rows = %d, want 1", len(opps.rows))
				}
				row := opps.rows[0]
				if row.Leg1Platform == nil || *row.Leg1Platform != poly || row.Leg2Platform == nil || *row.Leg2Platform != sx || row.ExtData == nil {
					t.Fatalf("unexpected opportunity: %+v", row)
				}
				var data struct {
					Node       string `json:"node"`
					Ordered    bool   `json:"ordered"`
					SkipReason string `json:"skip_order_reason"`
				}
				if err := json.Unmarshal([]byte(*row.ExtData), &data); err != nil {
					t.Fatal(err)
				}
				fired := tt.reason == ""
				if data.Node != "ALL" || data.Ordered != fired || data.SkipReason != tt.reason {
					t.Fatalf("unexpected ext_data: %s", *row.ExtData)
				}
				if fired {
					if len(orders.rows) != 2 || row.ArbOppNo == "" {
						t.Fatalf("expected both legs to be saved with the opportunity number, got %d legs and %q", len(orders.rows), row.ArbOppNo)
					}
					for _, order := range orders.rows {
						if order.ArbOppNo != row.ArbOppNo {
							t.Fatalf("order opportunity number = %q, want %q", order.ArbOppNo, row.ArbOppNo)
						}
					}
				} else if len(orders.rows) != 0 {
					t.Fatalf("saved %d orders for a blocked opportunity", len(orders.rows))
				}
			})
		})
	}
}

func TestFBSaleSkipReason(t *testing.T) {
	fb := ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 3}}
	poly := ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 1}}
	if got := FBSaleSkipReason(&watchgroup.Ops{}, fb, poly); got != "" {
		t.Fatalf("missing check should not block, got %s", got)
	}
	ops := &watchgroup.Ops{FBSaleOpen: func(int, map[string]any) (bool, error) { return true, nil }}
	if got := FBSaleSkipReason(ops, fb, poly); got != "" {
		t.Fatalf("open market should pass, got %s", got)
	}
	ops.FBSaleOpen = func(int, map[string]any) (bool, error) { return false, nil }
	if got := FBSaleSkipReason(ops, poly, fb); got != "fb_sale_closed" {
		t.Fatalf("closed=%s", got)
	}
	ops.FBSaleOpen = func(int, map[string]any) (bool, error) { return false, errors.New("down") }
	if got := FBSaleSkipReason(ops, fb); got != "fb_sale_check_failed" {
		t.Fatalf("error=%s", got)
	}
	if got := FBSaleSkipReason(ops, poly); got != "" {
		t.Fatalf("non-fb=%s", got)
	}
}

type serialFireSender struct {
	calls      []string
	quantities []float64
	fill       float64
	err        error
}

func (s *serialFireSender) Send(side Side, _ bool, _, qty float64) (watchgroup.SendResult, error) {
	s.calls = append(s.calls, sideName(side))
	s.quantities = append(s.quantities, qty)
	return watchgroup.SendResult{Fill: s.fill}, s.err
}

func (s *serialFireSender) Flatten(Side, bool, float64, float64) {}

func sideName(side Side) string {
	if side.Index == 1 {
		return appcommon.PlatformFB
	}
	return appcommon.PlatformPolymarket
}

func TestFireFBPolySerialSuccess(t *testing.T) {
	snd := &serialFireSender{fill: 2}
	fb := ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: .4}}
	poly := ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, YesPx: .5}}
	ra, rb, errA, errB := Fire(snd, poly, fb, true, true, 2, 1.01)
	if got, want := strings.Join(snd.calls, ","), appcommon.PlatformFB+","+appcommon.PlatformPolymarket; got != want {
		t.Fatalf("send order = %q, want %q", got, want)
	}
	if ra.Fill != 2 || rb.Fill != 2 || errA != nil || errB != nil {
		t.Fatalf("unexpected serial result: ra=%+v rb=%+v errA=%v errB=%v", ra, rb, errA, errB)
	}
}

func TestFireFBPolyFailureSkipsPoly(t *testing.T) {
	snd := &serialFireSender{fill: 0, err: errors.New("fb rejected")}
	fb := ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: .4}}
	poly := ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, YesPx: .5}}
	ra, rb, errA, errB := Fire(snd, fb, poly, true, true, 2, 1.01)
	if got, want := strings.Join(snd.calls, ","), appcommon.PlatformFB; got != want {
		t.Fatalf("send order = %q, want %q", got, want)
	}
	if ra.Fill != 0 || rb.Fill != 0 || errA == nil || errB == nil {
		t.Fatalf("expected FB failure and synthetic POLY skip error: ra=%+v rb=%+v errA=%v errB=%v", ra, rb, errA, errB)
	}
}

type captureRelayOrderRepo struct {
	repository.ArbBinaryOrderRepo
	rows []*entity.ArbBinaryOrder
}

func (r *captureRelayOrderRepo) BatchCreate(_ context.Context, _ *gorm.DB, list []*entity.ArbBinaryOrder) error {
	r.rows = append(r.rows, list...)
	return nil
}

type serialAskSender struct {
	*serialFireSender
	ask, size float64
}

func (s *serialAskSender) LatestPolyAsk(string) (float64, float64, error) { return s.ask, s.size, nil }

func TestFireFBPolyShareMismatchUsesLatestDepth(t *testing.T) {
	fb := ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: .390625}}
	poly := ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, NoPx: .53}, NoToken: "poly-no"}
	for _, tt := range []struct{ depth, wantQty float64 }{{5, 5}, {10, 5.12}, {4, 5}} {
		snd := &serialAskSender{serialFireSender: &serialFireSender{fill: 5.12}, ask: .53, size: tt.depth}
		polyResult, _, errPoly, errFB := fire(snd, poly, fb, false, true, 5.12, 5, 1.01)
		if errFB != nil || errPoly != nil || len(snd.calls) != 2 || snd.calls[0] != appcommon.PlatformFB ||
			snd.quantities[0] != 5.12 || snd.quantities[1] != tt.wantQty || polyResult.OrderedQty != tt.wantQty {
			t.Fatalf("depth=%g calls=%v qty=%v result=%+v errFB=%v errPoly=%v", tt.depth, snd.calls, snd.quantities, polyResult, errFB, errPoly)
		}
	}
}

func TestFireFBPolySerialAskLimit(t *testing.T) {
	snd := &serialAskSender{serialFireSender: &serialFireSender{fill: 2}, ask: .62}
	fb := ExecSide{Platform: appcommon.PlatformFB, Side: Side{Index: 1, YesPx: .4}}
	poly := ExecSide{Platform: appcommon.PlatformPolymarket, Side: Side{Index: 2, YesPx: .5}, YesToken: "poly-yes"}
	_, rb, _, errB := Fire(snd, fb, poly, true, true, 2, 1.01)
	if len(snd.calls) != 1 || rb.Fill != 0 || !errors.Is(errB, errPolyAskLimit) {
		t.Fatalf("ask limit must skip POLY: calls=%v rb=%+v err=%v", snd.calls, rb, errB)
	}
}
