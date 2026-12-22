package broker

import (
	"fmt"
	"math"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
)

// PlanPolyBuy separates the target payout from a FAK's minimum receive size.
// A better execution can spend the whole maker amount. Budget for the shares
// wanted at the current asks, retaining the original slippage ceiling.
func PlanPolyBuy(ask, target, slip, maxUSD float64, b book.Book, now time.Time) (watchgroup.PolyBuyPlan, error) {
	if !book.ValidPrice(ask) || !(target > 0) || math.IsInf(target, 0) || math.IsNaN(maxUSD) {
		return watchgroup.PolyBuyPlan{}, fmt.Errorf("invalid POLY buy parameters")
	}
	// Exactly the precision of SendPoly and the limit order amount conversion.
	limitTicks := int64(math.Floor(LimitPriceWithAbsSlip(ask, slip)*10000 + 1e-9))
	sizeUnits := int64(math.Floor(target*100 + 1e-9))
	if limitTicks <= 0 || limitTicks >= 10000 || sizeUnits <= 0 || sizeUnits > math.MaxInt64/10000 {
		return watchgroup.PolyBuyPlan{}, fmt.Errorf("invalid POLY limit or share precision")
	}
	limit := float64(limitTicks) / 10000
	spend, remaining := 0.0, target
	age := now.Sub(b.ExchangeTS)
	if b.Live && age >= 0 && age <= 5*time.Second {
		for _, lv := range b.Asks {
			if !book.ValidPrice(lv.Price) || !(lv.Size > 0) {
				continue
			}
			if lv.Price > limit {
				break
			}
			take := math.Min(remaining, lv.Size)
			spend += take * lv.Price
			remaining -= take
			if remaining <= 0 {
				break
			}
		}
	}
	// If depth vanished, still attempt the FAK within the original limit.
	// Don't add a second slippage allowance to a refreshed quote.
	spend += remaining * math.Min(ask, limit)
	capCents := sizeUnits * limitTicks / 10000
	if maxUSD > 0 && maxUSD < float64(capCents)/100 {
		capCents = int64(math.Floor(maxUSD*100 + 1e-9))
	}
	cents := min(capCents, max(int64(100), int64(math.Ceil(spend*100-1e-9))))
	if cents < 100 {
		return watchgroup.PolyBuyPlan{}, fmt.Errorf("POLY buy budget below 1 USDC (%.2f)", float64(cents)/100)
	}
	// Smallest 0.01-share request that signs exactly this many USDC cents.
	// limitTicks < 10000, so one size step cannot skip a cent.
	wireUnits := (cents*10000 + limitTicks - 1) / limitTicks
	if minUnits := int64(math.Ceil(b.MinSize*100 - 1e-9)); minUnits > wireUnits {
		if minUnits > sizeUnits {
			return watchgroup.PolyBuyPlan{}, fmt.Errorf("POLY minimum size exceeds target")
		}
		// Keep the token minimum by tightening price instead of increasing
		// spend. A full-tick ceiling can consume the entire allowed slip.
		wireUnits = minUnits
		tick := max(int64(1), int64(math.Round(b.Tick*10000)))
		limitTicks = min(limitTicks, ((cents+1)*10000-1)/wireUnits/tick*tick)
		cents = wireUnits * limitTicks / 10000
		if cents < 100 || cents > capCents {
			return watchgroup.PolyBuyPlan{}, fmt.Errorf("no POLY limit within minimum size and budget")
		}
		limit = float64(limitTicks) / 10000
	}
	return watchgroup.PolyBuyPlan{Limit: limit, Size: float64(wireUnits) / 100, Budget: float64(cents) / 100, Target: target}, nil
}
