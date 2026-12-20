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
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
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

func TestGrabOneFBPolyReleasesOnlyConfirmedZeroFillRejection(t *testing.T) {
	t.Setenv("RUN_NODE", "ALL")
	logger.NewLogger("strategy-test", t.TempDir(), zap.ErrorLevel)
	for _, tt := range []struct {
		name     string
		result   watchgroup.SendResult
		err      error
		released bool
		closed   bool
		detail   string
	}{
		{name: "rejected", err: broker.ErrFBRejected, released: true, detail: "fb_rejected_zero_fill_released"},
		{name: "closed market", err: errors.Join(broker.ErrFBRejected, broker.ErrFBMarketClosed), released: true, closed: true, detail: "fb_market_closed_quote_invalidated"},
		{name: "pending", result: watchgroup.SendResult{Pending: true}, err: context.DeadlineExceeded, detail: "fb_order_pending_confirmation"},
		{name: "partial fill", result: watchgroup.SendResult{Fill: 2}, detail: "fb_order_filled_below_target"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const fb, poly = appcommon.PlatformFB, appcommon.PlatformPolymarket
				fixture := "v1|英超|epl-ars-sun-2026-11-21"
				start := "2026-11-21 16:00:00"
				fbConfig := `{"match_id":42,"market_id":321,"selection_type":1}`
				ticks := book.NewStore()
				now := time.Now().UTC()
				ticks.ApplyFBQuote("fb", []book.Level{{Price: .4, Size: 660}}, 0, false, now)
				ticks.ApplyPolyBook("pn", nil, []book.Level{{Price: .45, Size: 80}}, .01, 1, now)
				opps := &captureOpportunityRepo{}
				orders := &captureRelayOrderRepo{}
				pinned, attempts, writes := false, 0, 0
				w := &watchgroup.Watch{
					Ctx: t.Context(), MapKey: fixture, Books: ticks, OutcomeKeys: map[uint]string{1: "arsenal", 2: "arsenal"},
					MarketsByRowID: map[uint]entity.Market{
						1: {EventStartTime: &start}, 2: {EventStartTime: &start},
					},
					Outcomes: []entity.MarketOutcome{
						{ID: 1, MarketRowID: 1, Platform: fb, PlatformMarketOutcomeID: "fb", OutcomeType: "moneyline", MapKey: &fixture, Config: &fbConfig},
						{ID: 2, MarketRowID: 2, Platform: poly, PlatformMarketOutcomeID: "pm", OutcomeType: "moneyline", MapKey: &fixture, NoTokenID: "pn"},
					},
					Ops: watchgroup.Ops{
						StrategyParams: func() (float64, float64) { return .94, 80 },
						MapKeyOrderBlockSource: func(string) string {
							if pinned {
								return "database_order_protection"
							}
							return ""
						},
						TryAcquireMapKeyFire: func(string) bool {
							pinned = true
							return true
						},
						ReleaseMapKeyFire:     func(string) { pinned = false },
						NoteOpenOrdersWritten: func(string) { writes++ },
						OppRepo:               func() repository.ArbBinaryOpportunityRepo { return opps },
						OrderRepo:             func() repository.ArbBinaryOrderRepo { return orders },
						SendOnOutcome: func(index int, _ bool, _, _ float64, _ uint8) (watchgroup.SendResult, error) {
							if index != 0 {
								t.Error("POLY order sent after unsuccessful FB order")
							}
							attempts++
							return tt.result, tt.err
						},
					},
				}
				r := Entry(w)
				for i := 0; i < 2; i++ {
					r.OnBookUpdate(2, poly, now)
					synctest.Wait()
				}
				wantAttempts, wantWrites := 1, 1
				if tt.released {
					wantWrites = 0
				}
				if tt.released && !tt.closed {
					wantAttempts, wantWrites = 2, 0
				}
				if attempts != wantAttempts || writes != wantWrites || len(orders.rows) != 2*wantAttempts || pinned == tt.released {
					t.Fatalf("attempts = %d, write callbacks = %d, order rows = %d, pinned = %t", attempts, writes, len(orders.rows), pinned)
				}
				if len(opps.rows) != 2 || opps.rows[0].ExtData == nil || opps.rows[1].ExtData == nil {
					t.Fatalf("expected two audited opportunities, got %d", len(opps.rows))
				}
				first := decodeSizeCheckFields(*opps.rows[0].ExtData)
				serial, ok := first["serial_execution"].(map[string]any)
				if !ok || serial["poly_sent"] != false || serial["match_released_after_fb_rejection"] != tt.released {
					t.Fatalf("unexpected serial audit: %v", first)
				}
				if first["skip_order_detail"] != tt.detail || first["skip_order_reason_desc"] != blockDetailDescriptions[tt.detail] {
					t.Fatalf("unexpected block detail: %v", first)
				}
				if tt.closed {
					second := decodeSizeCheckFields(*opps.rows[1].ExtData)
					if second["skip_order_reason"] != fbMarketClosedWaitingQuote || second["skip_order_detail"] != "fb_quote_not_newer_than_closed_rejection" ||
						second["fb_market_id"] != float64(321) || second["fb_quote_at_ms"] != second["fb_closed_at_ms"] ||
						serial["fb_closed_at_ms"] != second["fb_closed_at_ms"] || opps.rows[1].ArbOppNo != "" {
						t.Fatalf("unexpected closed-market audit: %v", second)
					}
					for i := 0; i < 56; i++ {
						ticks.ApplyPolyBook("pn", nil, []book.Level{{Price: .45, Size: float64(80 + i)}}, .01, 1, time.Now())
						r.OnBookUpdate(2, poly, time.Now())
					}
					synctest.Wait()
					if attempts != 1 || len(opps.rows) != 2 || !r.fbQuoteBlockedAt(456, now).IsZero() {
						t.Fatalf("duplicate or unrelated market suppression: attempts=%d opportunities=%d", attempts, len(opps.rows))
					}
					time.Sleep(time.Millisecond)
					// A new open observation may have the same price. Its timestamp must be after the rejection.
					ticks.ApplyFBQuote("fb", []book.Level{{Price: .4, Size: 660}}, 0, false, time.Now())
					r.OnFBQuotes([]uint{1}, time.Now())
					synctest.Wait()
					if attempts != 2 || len(opps.rows) != 3 || len(orders.rows) != 4 {
						t.Fatalf("fresh FB quote did not retry: attempts=%d opportunities=%d orders=%d", attempts, len(opps.rows), len(orders.rows))
					}
				}
				if !tt.released {
					second := decodeSizeCheckFields(*opps.rows[1].ExtData)
					if second["skip_order_reason"] != "non_terminal_orders" || second["skip_order_detail"] != "database_order_protection" ||
						second["order_block_source"] != "database_order_protection" {
						t.Fatalf("unexpected blocked audit: %v", second)
					}
				}
			})
		})
	}
}

func TestSerialPolyBlockAuditDistinguishesMissingAskAndCostLimit(t *testing.T) {
	for _, tt := range []struct {
		name    string
		ask     float64
		askErr  error
		detail  string
		hasCost bool
	}{
		{name: "unavailable", askErr: errors.New("stale poly book"), detail: "poly_latest_ask_unavailable"},
		{name: "at limit", ask: .61, detail: "poly_combined_cost_at_or_above_limit", hasCost: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			evidence := map[string]any{}
			check := &polyAskCheckError{fbPrice: .4, ask: tt.ask, limit: 1.01, cause: tt.askErr}
			reason, detail := serialBlockAudit(watchgroup.SendResult{Fill: 10}, nil, check, false, evidence)
			_, hasCost := evidence["combined_cost"]
			if reason != "fb_poly_serial_price_limit" || detail != tt.detail || hasCost != tt.hasCost || evidence["poly_best_ask"] != tt.ask {
				t.Fatalf("reason = %q, detail = %q, evidence = %v", reason, detail, evidence)
			}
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
