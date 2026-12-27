package onextwo

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

var crossTrailingLine = regexp.MustCompile(`([+-]?\d+(?:\.\d+)?)\s*$`)

type crossPolyLeg struct {
	idx  int
	team string
	draw bool
}

type crossHandicap struct {
	idx     int
	yesTeam string
	yesLine float64
	noTeam  string
	noLine  float64
}

// crossSpread is a single Polymarket spread outcome.  A -0.5 YES means the
// named team wins, while a +0.5 YES means the named team does not lose.
type crossSpread struct {
	idx  int
	team string
	line float64
}

func (r *Runner) OnCrossMarketUpdate(outcomeID uint, platform string, start time.Time) {
	if r == nil || r.w == nil || r.w.Ops.BacktestMode {
		return
	}
	if r.w.Ops.StrategyEnabled != nil && !r.w.Ops.StrategyEnabled("ONE_X2_VS_HALF_SPREAD_2LEG") &&
		!r.w.Ops.StrategyEnabled("ONE_X2_VS_HALF_SPREAD_3LEG") && !r.w.Ops.StrategyEnabled("ONE_X2_NO_VS_HALF_SPREAD_3LEG") {
		return
	}
	r.grabCross(outcomeID, platform, start)
}

func (r *Runner) grabCross(_ uint, platform string, start time.Time) {
	picks := r.crossPicks()
	if len(picks) == 0 {
		return
	}
	lim := r.limits()
	var best *TriplePick
	for i := range picks {
		p := &picks[i]
		if !p.SizeCheckOK || !crossEnabled(r.w, p.Kind) {
			continue
		}
		if best == nil || p.Per < best.Per {
			best = p
		}
	}
	mapKey := r.w.MapKey
	lockKey := watchgroup.MatchLockKey(mapKey)
	deps := r.persistDeps()
	blocked := yesno.OrderBlockSource(&r.w.Ops, lockKey)
	ordered := false
	var fills [3]float64
	var errs [3]error
	var sends [3]watchgroup.SendResult
	arbID := ""
	var fireJSON string
	if best != nil && blocked == "" && r.w.Context().Err() == nil && yesno.TryAcquireMapKeyFire(&r.w.Ops, lockKey) {
		if !yesno.TryConsumeOrderSlot(&r.w.Ops) {
			yesno.ReleaseMapKeyFire(&r.w.Ops, lockKey)
		} else {
			arbID = yesno.NewArbID()
			sender := r.w.Ops.SendOnOutcome
			if deps.simOrders {
				sender = r.w.Ops.SendMockOnOutcome
			}
			publishAppend := r.appendPublisherForTriple(arbID, *best, sender, start)
			fire := func() {
				if publishAppend == nil {
					fills, errs, sends = fireCross(sender, *best)
				} else {
					fills, errs, sends = fireTripleWithHook(sender, *best, publishAppend)
				}
				if r.w.Ops.FireTimeListJSON != nil {
					fireJSON = r.w.Ops.FireTimeListJSON()
				}
			}
			if r.w.Ops.WithFireArbID != nil {
				r.w.Ops.WithFireArbID(arbID, best.Kind, start.UnixMilli(), fire)
			} else {
				fire()
			}
			if r.w.Ops.NoteOpenOrdersWritten != nil {
				r.w.Ops.NoteOpenOrdersWritten(lockKey)
			}
			ordered = true
		}
	}
	// Deduplication must never discard a fire after orders have been sent.
	if !ordered {
		return
	}
	hit := GrabHit{Simulated: deps.simOrders, Pick: *best, Limits: lim, ArbOppNo: arbID, TimeListJSON: fireJSON, Fills: fills, FillErrs: errs, Sends: sends}
	hit.Legs = r.snapTripleLegs(*best)
	detail := map[string]any{"ordered": ordered, "trigger_platform": platform, "trigger_at_ms": start.UnixMilli(), "strategy_53": true, "route_strategy": best.Kind}
	detail["poly_buy_plans"] = [3]*watchgroup.PolyBuyPlan{sends[0].PolyBuy, sends[1].PolyBuy, sends[2].PolyBuy}
	hit.ExtData = yesno.ExtDataJSON(best.SizeCheck.Snapshot, detail)
	SaveGrabHitAsync(deps, mapKey, hit)
	go NotifyGrab(r.w.Context(), mapKey, hit)
}

func crossEnabled(w *watchgroup.Watch, kind string) bool {
	return w == nil || w.Ops.StrategyEnabled == nil || w.Ops.StrategyEnabled(kind)
}

func (r *Runner) crossPicks() []TriplePick {
	if r.w == nil || r.w.Store() == nil {
		return nil
	}
	view, at := r.w.StrategySnapshot()
	var fb []crossPolyLeg
	var spreads []crossSpread
	for i := 0; i < r.w.OutcomeCount(); i++ {
		oc := r.w.OutcomeAt(i)
		if oc == nil {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(oc.OutcomeType))
		if typ == "moneyline" && strings.EqualFold(strings.TrimSpace(oc.Platform), appcommon.PlatformFB) {
			team, draw := crossTeamName(oc)
			if team != "" || draw {
				fb = append(fb, crossPolyLeg{idx: i, team: team, draw: draw})
			}
		}
		if typ == "handicap" && strings.EqualFold(strings.TrimSpace(oc.Platform), appcommon.PlatformPolymarket) {
			if team, line, ok := parsePolySpread(oc); ok && math.Abs(math.Abs(line)-0.5) < 1e-6 {
				spreads = append(spreads, crossSpread{idx: i, team: team, line: line})
			}
		}
	}
	if len(fb) < 3 || len(spreads) == 0 {
		return nil
	}
	draw := crossPolyLeg{idx: -1}
	var teams []crossPolyLeg
	for _, p := range fb {
		if p.draw {
			draw = p
		} else {
			teams = append(teams, p)
		}
	}
	if draw.idx < 0 || len(teams) != 2 {
		return nil
	}
	var out []TriplePick
	for _, h := range spreads {
		minus, plus := h.team, ""
		if h.line > 0 {
			minus, plus = "", h.team
		}
		for _, p := range teams {
			if p.team != h.team {
				if minus == "" {
					minus = p.team
				}
				if plus == "" {
					plus = p.team
				}
			}
		}
		if minus == "" || plus == "" {
			continue
		}
		mi, oi, ok := matchCrossTeams(teams, minus, plus)
		if !ok {
			continue
		}
		spread, sok := yesno.QuoteExecSide(r.w, view, h.idx)
		if !sok {
			continue
		}
		// FB is always the first leg.  POLY is sent only after every FB leg is confirmed.
		if h.line < 0 {
			out = append(out, r.makeFBPolyCrossPick(view, at, []crossPolyLeg{teams[mi]}, []bool{false}, spread, true, "ONE_X2_VS_HALF_SPREAD_2LEG", 1))
			out = append(out, r.makeFBPolyCrossPick(view, at, []crossPolyLeg{draw, teams[oi]}, []bool{true, true}, spread, true, "ONE_X2_VS_HALF_SPREAD_3LEG", 1))
		} else {
			out = append(out, r.makeFBPolyCrossPick(view, at, []crossPolyLeg{teams[mi]}, []bool{true}, spread, false, "ONE_X2_VS_HALF_SPREAD_2LEG", 1))
			out = append(out, r.makeFBPolyCrossPick(view, at, []crossPolyLeg{draw, teams[oi]}, []bool{true, true}, spread, true, "ONE_X2_NO_VS_HALF_SPREAD_3LEG", 2))
		}
	}
	filtered := out[:0]
	for _, p := range out {
		if len(validCrossLegs(p)) == p.count() && crossFBOrdersExecutable(p) {
			filtered = append(filtered, p)
		}
	}
	return filtered
}

func crossFBOrdersExecutable(p TriplePick) bool {
	for i := 0; i < p.count(); i++ {
		if strings.EqualFold(p.Legs[i].Platform, appcommon.PlatformFB) && !p.buyYesAt(i) {
			return false
		}
	}
	return true
}

// TryCrossPicks returns the currently valid §5.3 combinations without firing
// orders. Backtest replay uses this read-only path after a complete snapshot.
func (r *Runner) TryCrossPicks() []TriplePick {
	if r == nil || r.w == nil {
		return nil
	}
	return r.crossPicks()
}

func (r *Runner) makeCrossPick(view book.Snapshot, at time.Time, sx yesno.ExecSide, sxBuy bool, polyBuyYes bool, polys []crossPolyLeg, kind string, payout float64) TriplePick {
	p := TriplePick{Kind: kind, LegCount: 1 + len(polys), BuyYes: payout < 1.5, At: at}
	p.BuyYesByLeg[0] = sxBuy
	p.Legs[0] = sx
	p.Prices[0], p.LegSizes[0], _ = sx.TopAskSz(sxBuy)
	p.Costs[0], _, _ = sx.PayoutQuote(sxBuy, at)
	for i, pl := range polys {
		j := i + 1
		side, ok := yesno.QuoteExecSide(r.w, view, pl.idx)
		if !ok {
			return TriplePick{}
		}
		p.BuyYesByLeg[j] = polyBuyYes
		p.Legs[j] = side
		p.Prices[j], p.LegSizes[j], _ = side.TopAskSz(polyBuyYes)
		p.Costs[j], _, _ = side.PayoutQuote(polyBuyYes, at)
	}
	var sum float64
	for i := 0; i < p.count(); i++ {
		sum += p.Costs[i]
	}
	p.Per = sum
	p.Qty = math.Inf(1)
	platforms := make([]string, p.count())
	asks := make([]float64, p.count())
	sizes := make([]float64, p.count())
	for i := 0; i < p.count(); i++ {
		platforms[i] = p.Legs[i].Platform
		asks[i] = p.Prices[i]
		sizes[i] = p.LegSizes[i]
		if p.LegSizes[i] < p.Qty {
			p.Qty = p.LegSizes[i]
		}
	}
	maxCost := r.limits().YesTripleMax
	if payout >= 1.5 {
		maxCost = r.limits().NoTripleMax
	}
	if maxCost <= 0 || p.Per >= maxCost {
		return TriplePick{}
	}
	legBuyYes := make([]bool, p.count())
	minQty := make([]float64, p.count())
	for i := range legBuyYes {
		legBuyYes[i] = p.buyYesAt(i)
		minQty[i] = p.Legs[i].MinPayoutQty(legBuyYes[i])
	}
	p.SizeCheck = yesno.CheckOrderSize(yesno.OrderSizeCheckInput{Platforms: platforms, BestAsks: asks, AskSizes: sizes, LegBuyYes: legBuyYes, LegMinQty: minQty, MaxOrderQty: r.limits().MaxOrderQty, AmountLimits: r.limits().AmountLimits,
		LegCosts: append([]float64(nil), p.Costs[:p.count()]...), PayoutMultiplier: payout, AllowUnequalQty: true})
	p.SizeCheckOK = p.SizeCheck.OK
	if len(p.SizeCheck.LegQty) > 0 {
		copy(p.QtyByLeg[:], p.SizeCheck.LegQty)
	}
	if p.SizeCheckOK {
		p.Qty = p.SizeCheck.Qty
	}
	return p
}

func (r *Runner) makeFBPolyCrossPick(view book.Snapshot, at time.Time, fbLegs []crossPolyLeg, fbBuyYes []bool, spread yesno.ExecSide, spreadBuyYes bool, kind string, payout float64) TriplePick {
	p := TriplePick{Kind: kind, LegCount: 1 + len(fbLegs), BuyYes: payout < 1.5, At: at}
	for i, leg := range fbLegs {
		side, ok := yesno.QuoteExecSide(r.w, view, leg.idx)
		if !ok {
			return TriplePick{}
		}
		buyYes := i >= len(fbBuyYes) || fbBuyYes[i]
		p.BuyYesByLeg[i] = buyYes
		p.Legs[i] = side
		p.Prices[i], p.LegSizes[i], _ = side.TopAskSz(buyYes)
		p.Costs[i], _, _ = side.PayoutQuote(buyYes, at)
	}
	j := len(fbLegs)
	p.BuyYesByLeg[j] = spreadBuyYes
	p.Legs[j] = spread
	p.Prices[j], p.LegSizes[j], _ = spread.TopAskSz(spreadBuyYes)
	p.Costs[j], _, _ = spread.PayoutQuote(spreadBuyYes, at)
	var sum float64
	p.Qty = math.Inf(1)
	platforms := make([]string, p.count())
	asks := make([]float64, p.count())
	sizes := make([]float64, p.count())
	for i := 0; i < p.count(); i++ {
		sum += p.Costs[i]
		platforms[i], asks[i], sizes[i] = p.Legs[i].Platform, p.Prices[i], p.LegSizes[i]
		if sizes[i] < p.Qty {
			p.Qty = sizes[i]
		}
	}
	p.Per = sum
	maxCost := r.limits().YesTripleMax
	if payout >= 1.5 {
		maxCost = r.limits().NoTripleMax
	}
	if maxCost <= 0 || p.Per >= maxCost {
		return TriplePick{}
	}
	legBuyYes := make([]bool, p.count())
	minQty := make([]float64, p.count())
	for i := range legBuyYes {
		legBuyYes[i], minQty[i] = p.buyYesAt(i), p.Legs[i].MinPayoutQty(p.buyYesAt(i))
	}
	p.SizeCheck = yesno.CheckOrderSize(yesno.OrderSizeCheckInput{Platforms: platforms, BestAsks: asks, AskSizes: sizes, LegBuyYes: legBuyYes, LegMinQty: minQty, MaxOrderQty: r.limits().MaxOrderQty, AmountLimits: r.limits().AmountLimits, LegCosts: append([]float64(nil), p.Costs[:p.count()]...), PayoutMultiplier: payout, AllowUnequalQty: true})
	p.SizeCheckOK = p.SizeCheck.OK
	if len(p.SizeCheck.LegQty) > 0 {
		copy(p.QtyByLeg[:], p.SizeCheck.LegQty)
	}
	if p.SizeCheckOK {
		p.Qty = p.SizeCheck.Qty
	}
	return p
}

func validCrossLegs(p TriplePick) []yesno.ExecSide {
	out := make([]yesno.ExecSide, 0, p.count())
	for i := 0; i < p.count(); i++ {
		if p.Legs[i].Index < 0 || p.Prices[i] <= 0 || p.Costs[i] <= 0 {
			return nil
		}
		out = append(out, p.Legs[i])
	}
	return out
}

func fireCross(send watchgroup.LegSender, p TriplePick) (fills [3]float64, errs [3]error, sends [3]watchgroup.SendResult) {
	return fireTriple(send, p)
}

func crossTeamName(oc *persistententity.MarketOutcome) (string, bool) {
	if oc == nil {
		return "", false
	}
	n := strings.TrimSpace(derefCross(oc.OutcomeName))
	low := strings.ToLower(n)
	if strings.Contains(low, "draw") || strings.Contains(low, "tie") {
		return "", true
	}
	if strings.HasPrefix(low, "will ") {
		n = strings.TrimSpace(n[5:])
	}
	for _, cut := range []string{" win on ", " win?", " win ", " beat "} {
		if i := strings.Index(strings.ToLower(n), cut); i > 0 {
			n = strings.TrimSpace(n[:i])
			break
		}
	}
	return strings.Trim(n, " ?."), false
}
func parseCrossHandicap(oc *persistententity.MarketOutcome) (crossHandicap, bool) {
	var b struct {
		YesLabel string `json:"yes_label"`
		NoLabel  string `json:"no_label"`
	}
	yes, no := "", ""
	if oc.Config != nil {
		_ = json.Unmarshal([]byte(*oc.Config), &b)
		yes, no = strings.TrimSpace(b.YesLabel), strings.TrimSpace(b.NoLabel)
	}
	if yes == "" || no == "" {
		parts := strings.Split(strings.TrimSpace(derefCross(oc.OutcomeName)), " vs ")
		if len(parts) == 2 {
			yes, no = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		}
	}
	y, yl, ok := splitCrossLine(yes)
	if !ok {
		return crossHandicap{}, false
	}
	n, nl, ok := splitCrossLine(no)
	return crossHandicap{yesTeam: y, yesLine: yl, noTeam: n, noLine: nl}, ok && math.Abs(yl+nl) < 1e-6
}

func parsePolySpread(oc *persistententity.MarketOutcome) (string, float64, bool) {
	if oc == nil || oc.OutcomeName == nil {
		return "", 0, false
	}
	s := strings.TrimSpace(*oc.OutcomeName)
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(s, "Spread:"), "spread:"))
	m := crossTrailingLine.FindStringSubmatchIndex(s)
	if m == nil {
		return "", 0, false
	}
	line, err := strconv.ParseFloat(s[m[2]:m[3]], 64)
	if err != nil {
		return "", 0, false
	}
	team := strings.TrimSpace(strings.TrimSuffix(s[:m[0]], "("))
	team = strings.TrimSpace(strings.TrimSuffix(team, ")"))
	return team, line, team != ""
}
func splitCrossLine(s string) (string, float64, bool) {
	m := crossTrailingLine.FindStringSubmatchIndex(strings.TrimSpace(s))
	if m == nil {
		return "", 0, false
	}
	v, e := strconv.ParseFloat(s[m[2]:m[3]], 64)
	return strings.TrimSpace(s[:m[0]]), v, e == nil
}
func matchCrossTeams(ts []crossPolyLeg, a, b string) (int, int, bool) {
	for i := range ts {
		for j := range ts {
			if i == j {
				continue
			}
			if teamScore(ts[i].team, a) > 0 && teamScore(ts[j].team, b) > 0 {
				return i, j, true
			}
		}
	}
	return 0, 0, false
}
func teamScore(a, b string) int {
	aa := strings.Fields(strings.ToLower(strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return ' '
	}, a)))
	bb := strings.Fields(strings.ToLower(strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return ' '
	}, b)))
	n := 0
	for _, x := range aa {
		for _, y := range bb {
			if len(x) > 2 && x == y {
				n++
			}
		}
	}
	return n
}
func derefCross(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
