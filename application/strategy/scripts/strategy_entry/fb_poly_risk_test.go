package strategyentry

import (
	"strconv"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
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
