package legrepair

import (
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

type order = entity.ArbBinaryOrder

type limits struct {
	threshold, maxAmount, maxLoss, maxSlip, mismatch float64
}

type exposure struct {
	legs         []*order
	target, paid float64
	missing      []*order
}

func amount(o *order) float64 {
	cost := o.TradeAmount.InexactFloat64()
	if cost <= 0 {
		cost = o.TradePrice.InexactFloat64() * o.TradeQty.InexactFloat64()
	}
	return cost + o.Fee.InexactFloat64()
}

func safeToRepair(o *order) bool {
	switch o.Status {
	case "FILLED", "PARTIAL":
		return o.TradeQty.IsPositive() && o.TradePrice.IsPositive()
	case "NO_FILL":
		return o.TradeQty.IsZero() && o.PlatformOrderID != ""
	case "ERROR":
		// Only deterministic failures. A timeout can have reached the exchange.
		if o.PlatformOrderID != "" || !o.TradeQty.IsZero() {
			return false
		}
		s := strings.ToLower(o.ErrMsg)
		return strings.HasPrefix(s, "not sent: fb leg ") || strings.Contains(s, "polymarket order was not sent") ||
			strings.HasPrefix(s, "polymarket latest ask ") || strings.Contains(s, "no orders found to match") ||
			strings.Contains(s, "minimum tick size rule")
	}
	return false
}

func inspect(legs []*order, mismatch float64) (exposure, bool) {
	var x exposure
	if len(legs) < 2 || legs[0] == nil || entity.StrategyLegCount(legs[0].StrategyType) != len(legs) {
		return x, false
	}
	first := legs[0]
	fixed := math.Inf(1)
	var high float64
	seen := map[uint8]bool{}
	for _, o := range legs {
		if !o.RepairSource() || o.StrategyType != first.StrategyType || o.MapKey != first.MapKey || o.ArbOppNo != first.ArbOppNo ||
			seen[o.SideNo] || o.SideNo == 0 || int(o.SideNo) > len(legs) || (o.Side != "YES" && o.Side != "NO") ||
			!o.Qty.IsPositive() || !o.Price.IsPositive() || !safeToRepair(o) {
			return x, false
		}
		seen[o.SideNo] = true
		q := o.TradeQty.InexactFloat64()
		high = math.Max(high, q)
		x.paid += amount(o)
		if o.Platform == "FB" && (o.Status != "FILLED" || q+1e-8 < o.Qty.InexactFloat64()) {
			return x, false
		}
		if o.Platform != "POLYMARKET" && o.Platform != "SXBET" {
			if q <= 0 {
				return x, false
			}
			fixed = math.Min(fixed, q)
		}
	}
	if high <= 0 {
		return x, false
	}
	// Anchor on confirmed FB (or another non-maker venue). Without one,
	// don't chase an accidental overfill beyond the planned common payout.
	x.target = fixed
	if math.IsInf(fixed, 1) {
		x.target = math.Min(high, first.Qty.InexactFloat64())
	}
	x.legs = legs
	for _, o := range legs {
		if x.target-o.TradeQty.InexactFloat64() <= math.Max(1e-6, x.target*mismatch) {
			continue
		}
		if (o.Platform == "POLYMARKET" && o.TokenID != "") || (o.Platform == "SXBET" && o.PlatformMarketOutcomeID != "") {
			x.missing = append(x.missing, o)
		} else {
			return x, false
		}
	}
	return x, len(x.missing) > 0
}

type market struct {
	tick, minSize, ask, makerFee float64
	negRisk                      bool
}
type proposal struct {
	row     *order
	stake   float64
	negRisk bool
}

// The CLOB truncates size to hundredths and money to cents. Walk prices
// down until the signed ratio is on tick and the residual is within tolerance.
func polyMaker(price, gap, tick, minSize, tolerance float64) (float64, float64) {
	if tick < .0001 || tick >= 1 || gap <= 0 {
		return 0, 0
	}
	for n := int(math.Floor(price/tick + 1e-9)); n > 0; n-- {
		p := float64(n) * tick
		a, b := int64(math.Round(p*10000)), int64(10000)
		for b != 0 {
			a, b = b, a%b
		}
		step := int64(10000) / a
		qty := float64(int64(math.Floor(gap*100+1e-9))/step*step) / 100
		if qty > 0 && qty+1e-9 >= minSize && gap-qty <= tolerance+1e-8 && p*qty+1e-9 >= 1 {
			return p, qty
		}
	}
	return 0, 0
}

func (x exposure) plan(l limits, markets map[uint]market) []proposal {
	mult := entity.StrategyPayoutMultiplier(x.legs[0].StrategyType)
	// The configured threshold is the allowed cost of one unit of
	// coverage. NO triples pay two units. Limit absolute loss separately.
	budget := math.Min(x.target*mult*l.threshold, x.target*mult+l.maxLoss) - x.paid
	if l.maxAmount > 0 {
		budget = math.Min(budget, l.maxAmount)
	}
	if budget <= 0 {
		return nil
	}
	var weight float64
	fills := make([]float64, len(x.legs))
	for _, o := range x.legs {
		fills[o.SideNo-1] = o.TradeQty.InexactFloat64()
	}
	for _, o := range x.missing {
		weight += (x.target - o.TradeQty.InexactFloat64()) * o.Price.InexactFloat64()
	}
	if weight <= 0 {
		return nil
	}
	var batch []proposal
	var spent float64
	for _, o := range x.missing {
		m := markets[o.ID]
		if !(m.tick > 0 && m.tick < 1) || m.makerFee < 0 || m.makerFee >= 1 {
			return nil
		}
		gap := x.target - o.TradeQty.InexactFloat64()
		ref := o.Price.InexactFloat64()
		ceiling := math.Min(budget*ref/weight, ref+l.maxSlip)
		if m.ask > 0 {
			ceiling = math.Min(ceiling, math.Ceil(m.ask/m.tick-1e-9)*m.tick-m.tick)
		}
		ceiling = math.Min(ceiling, 1-m.tick)
		if !(ceiling > 0) {
			return nil
		}
		var price, qty, stake float64
		if o.Platform == "SXBET" {
			// SX signs stake, not payout shares. Invert the net payout fee.
			f := m.makerFee
			price = floorToTick(ceiling*(1-f)/(1-ceiling*f), m.tick)
			net := 1 - f*(1-price)
			stake = math.Floor(gap*price/net*1e6+1e-8) / 1e6
			if price <= 0 || stake <= 0 {
				return nil
			}
			qty = stake * net / price
		} else {
			price, qty = polyMaker(ceiling, gap, m.tick, m.minSize, x.target*l.mismatch)
			stake = qty * price
		}
		if price <= 0 || qty <= 0 || qty > gap+1e-8 || gap-qty > x.target*l.mismatch+1e-6 {
			return nil
		}
		fills[o.SideNo-1] += qty
		spent += stake
		id := entity.RepairOrderNo(o.ID)
		meta, _ := json.Marshal(map[string]any{"source_arb_opp_no": o.ArbOppNo, "source_strategy": o.StrategyType, "source_order_id": o.ID, "repair_order_no": id, "target_qty": x.target, "stake": stake, "order_type": "GTC", "post_only": true, "limit_price": price, "request_qty": qty})
		row := &order{StrategyType: repairType, StrategyMode: entity.StrategyModeWSTaker, ArbOppNo: o.ArbOppNo, ClientOrderID: id,
			MapKey: o.MapKey, SideNo: o.SideNo, Platform: o.Platform, PlatformMarketOutcomeID: o.PlatformMarketOutcomeID,
			TokenID: o.TokenID, Side: o.Side, Action: "BUY", Price: decimal.NewFromFloat(price).Round(8), Qty: decimal.NewFromFloat(qty).Round(8),
			Status: "PENDING", OrderTrigger: entity.OrderTriggerLocal, Node: o.Node, SentAt: time.Now(), TimeList: string(meta)}
		batch = append(batch, proposal{row, stake, m.negRisk})
	}
	payout := entity.GuaranteedPayout(x.legs[0].StrategyType, fills)
	if spent > budget+1e-8 || x.paid+spent > math.Min(payout*l.threshold, payout+l.maxLoss)+1e-8 {
		return nil
	}
	return batch
}
