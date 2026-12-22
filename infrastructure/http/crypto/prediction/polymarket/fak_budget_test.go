package polymarket

import (
	"fmt"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
)

// Exercise the production amount conversion without a wallet or HTTP.
func TestFAKStrategyBudgetMatchesOrderAmounts(t *testing.T) {
	p := newTestPolymarket()
	for _, tc := range []struct {
		ask, latest, qty float64
		want             string
	}{
		{.23, .23, 17.85, "4110000"},
		{.53, .51, 17.85, "9110000"},
		{.53, .56, 18.88679245, "10000000"},
		{.68, .68, 14.72058823527941, "10000000"},
	} {
		now := time.Now()
		plan, err := broker.PlanPolyBuy(tc.ask, tc.qty, .03, 10, book.Book{Live: true, ExchangeTS: now, Asks: []book.Level{{Price: tc.latest, Size: 200}}}, now)
		if err != nil {
			t.Fatal(err)
		}
		order := map[string]any{"token_id": "123", "side": "BUY", "order_type": "FAK", "price": fmt.Sprintf("%.4f", plan.Limit), "size": fmt.Sprintf("%.4f", plan.Size)}
		_, _, maker, _, _, err := p.computeOrderAmountsV2(order)
		if err != nil || maker.String() != tc.want {
			t.Fatalf("plan=%+v maker=%v err=%v", plan, maker, err)
		}
	}
}
