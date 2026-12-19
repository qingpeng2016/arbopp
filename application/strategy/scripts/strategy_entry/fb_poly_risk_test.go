package strategyentry

import (
	"strconv"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestCheckFBPolyRESTOrder(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		edit func(*watchgroup.FBPolyOrderCheck, *broker.FBLiveQuote, *httpentity.OrderBookResponse, *Params)
		want string
	}{
		{"pass", func(*watchgroup.FBPolyOrderCheck, *broker.FBLiveQuote, *httpentity.OrderBookResponse, *Params) {}, ""},
		{"odds_changed", func(_ *watchgroup.FBPolyOrderCheck, f *broker.FBLiveQuote, _ *httpentity.OrderBookResponse, _ *Params) {
			f.Odds = 2.2
		}, "fb_poly_rest_fb_odds_changed"},
		{"stake_limit", func(_ *watchgroup.FBPolyOrderCheck, f *broker.FBLiveQuote, _ *httpentity.OrderBookResponse, _ *Params) {
			f.MaxStake = 70
		}, "fb_poly_rest_fb_stake_limit"},
		{"depth", func(_ *watchgroup.FBPolyOrderCheck, _ *broker.FBLiveQuote, b *httpentity.OrderBookResponse, _ *Params) {
			b.Asks[0].Size = "1"
		}, "fb_poly_rest_poly_depth"},
		{"slip_and_fees_exceed_cost", func(o *watchgroup.FBPolyOrderCheck, _ *broker.FBLiveQuote, _ *httpentity.OrderBookResponse, _ *Params) {
			o.MaxCost = .79
		}, "fb_poly_rest_cost_limit"},
		{"stale", func(_ *watchgroup.FBPolyOrderCheck, _ *broker.FBLiveQuote, b *httpentity.OrderBookResponse, _ *Params) {
			b.Timestamp = "1"
		}, "fb_poly_rest_stale_book"},
		{"amount", func(_ *watchgroup.FBPolyOrderCheck, _ *broker.FBLiveQuote, _ *httpentity.OrderBookResponse, p *Params) {
			p.MaxOrderAmount = 10
		}, "fb_poly_rest_amount_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := watchgroup.FBPolyOrderCheck{FBPrice: .40, PolyPrice: .35, Qty: 30, PolyFee: .05, MaxCost: .95}
			f := broker.FBLiveQuote{Odds: 2.5, SaleStatus: 1, MinStake: 10, MaxStake: 300}
			b := &httpentity.OrderBookResponse{Timestamp: strconv.FormatInt(now.UnixMilli(), 10), MinOrderSize: "5", TickSize: ".01",
				Asks: []httpentity.OrderBookEntry{{Price: ".35", Size: "40"}}}
			p := defaultParams()
			p.prefireREST = prefireRESTParams{enabled: true, maxAge: 1500 * time.Millisecond}
			tc.edit(&o, &f, b, &p)
			if got := checkFBPolyRESTOrder(o, f, b, p, now); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestFBPolyCooldownProbeRateLimit(t *testing.T) {
	p := defaultParams()
	p.prefireREST = prefireRESTParams{enabled: true, timeout: 500 * time.Millisecond, cooldownProbeInterval: time.Second}
	e := &Entry{}
	e.paramBox.Store(p)
	e.fbUserBox.Store(FBUserSession{Token: "test", APIBase: "https://example.invalid"})
	cfg := `{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1}`
	w := &watch{entry: e, Watch: &watchgroup.Watch{Ctx: t.Context(), Outcomes: []persistententity.MarketOutcome{
		{Platform: "FB", PlatformMarketID: "42", PlatformMarketOutcomeID: "321:1", Config: &cfg},
	}}, cooldownProbes: map[int]fbCooldownProbe{0: {started: time.Now()}}}
	o := watchgroup.FBPolyOrderCheck{FBIndex: 0}
	detail := map[string]any{}
	w.fbPolyCooldownProbe(o, detail)
	if detail["status"] != "rate_limited" {
		t.Fatalf("in-flight request not protected: %+v", detail)
	}
	// 已完成的报价在限频窗口内可用于后续拦截记录，且不创建第二次请求。
	w.cooldownProbes[0] = fbCooldownProbe{started: time.Now(), finished: time.Now(), result: map[string]any{"fb_quote": broker.FBLiveQuote{SaleStatus: 0, Odds: 1.24}}}
	detail = map[string]any{}
	w.fbPolyCooldownProbe(o, detail)
	if detail["status"] != "rate_limited" || detail["previous"] == nil {
		t.Fatalf("missing cached result: %+v", detail)
	}
	p.prefireREST.cooldownProbeInterval = 0
	e.paramBox.Store(p)
	detail = map[string]any{}
	w.fbPolyCooldownProbe(o, detail)
	if detail["status"] != "disabled" || detail["previous"] != nil {
		t.Fatalf("probe should be disabled: %+v", detail)
	}
}

func TestFBPolyCooldownRecheckRateLimit(t *testing.T) {
	p := defaultParams()
	p.jump.Enabled = true
	p.prefireREST = prefireRESTParams{enabled: true, cooldownRecheckEnabled: true}
	e := &Entry{}
	e.paramBox.Store(p)
	w := &watch{entry: e}
	order := watchgroup.FBPolyOrderCheck{FBIndex: 0}
	if !w.fbPolyCooldownRecheckAllowed(order, map[string]any{}) {
		t.Fatal("first request should be allowed")
	}
	detail := map[string]any{}
	if w.fbPolyCooldownRecheckAllowed(order, detail) || detail["status"] != "rate_limited" {
		t.Fatalf("duplicate request was not limited: %+v", detail)
	}
	w.cooldownRechecks[0] = time.Now().Add(-cooldownRecheckInterval)
	if !w.fbPolyCooldownRecheckAllowed(order, map[string]any{}) {
		t.Fatal("request should be allowed after limit expires")
	}
	p.prefireREST.cooldownRecheckEnabled = false
	e.paramBox.Store(p)
	if w.fbPolyCooldownRecheckAllowed(watchgroup.FBPolyOrderCheck{FBIndex: 1}, map[string]any{}) {
		t.Fatal("disabled recheck allowed request")
	}
}
