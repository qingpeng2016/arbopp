package broker

import (
	"math"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
)

func TestPolyBuyBudgetAtExecution(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name                   string
		ask, qty, cap, minSize float64
		age                    time.Duration
		asks                   []book.Level
		want                   float64
	}{
		{"Egypt draw above ceiling", .23, 17.85, 10, 0, 0, []book.Level{{Price: .35, Size: 168}}, 4.11},
		{"Egypt third improved", .53, 17.85, 10, 0, 0, []book.Level{{Price: .51, Size: 418.16}}, 9.11},
		{"Egypt old quantity hard cap", .53, 18.88679245, 10, 0, 0, []book.Level{{Price: .56, Size: 300}}, 10},
		{"walk two asks", .53, 17.85, 10, 0, 0, []book.Level{{Price: .50, Size: 10}, {Price: .51, Size: 408.16}}, 9.01},
		{"stale ignored", .53, 17.85, 10, 0, 6 * time.Second, []book.Level{{Price: .40, Size: 100}}, 9.47},
		{"min shares", .53, 5, 10, 5, 0, nil, 2.65},
		{"no dollar cap", .53, 20, 0, 0, 0, nil, 10.6},
		{"min stake tight", .53, 18, 10, 0, 0, nil, 9.54},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PlanPolyBuy(tc.ask, tc.qty, .03, tc.cap, book.Book{Live: true, Tick: .01, ExchangeTS: now.Add(-tc.age), Asks: tc.asks, MinSize: tc.minSize}, now)
			if err != nil || plan.Budget != tc.want || plan.Target != tc.qty || plan.Size > tc.qty || plan.Limit > tc.ask+.03+1e-9 {
				t.Fatalf("plan=%+v err=%v", plan, err)
			}
		})
	}
}

func TestPolyBuySignedCentsDoNotExceedBudget(t *testing.T) {
	for ticks := 1; ticks <= 990; ticks++ {
		for _, q := range []float64{5, 14.720588235, 17.85, 18.88679245, 28.4, 125.54, 900.1} {
			ask := float64(ticks) / 1000
			p, err := PlanPolyBuy(ask, q, .03, 10, book.Book{}, time.Now())
			if err != nil {
				if q*ask >= 1 {
					t.Fatalf("ask=%v qty=%v err=%v", ask, q, err)
				}
				continue
			}
			paid := int64(math.Round(p.Limit*10000)) * int64(math.Round(p.Size*100)) / 10000
			if paid > 1000 || paid < 100 || float64(paid)/100 != p.Budget || p.Size > q+1e-10 || p.Limit > ask+.03+1e-10 {
				t.Fatalf("ask=%v qty=%v plan=%+v paid=%d", ask, q, p, paid)
			}
		}
	}
}
