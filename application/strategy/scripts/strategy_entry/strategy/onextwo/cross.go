package onextwo

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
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
	lockKey := mapKey
	if best != nil {
		lockKey = watchgroup.StrategyLockKey(mapKey, best.Kind)
	}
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
			if r.w.Ops.SimOrdersEnabled != nil && r.w.Ops.SimOrdersEnabled() && r.w.Ops.SendMockOnOutcome != nil {
				sender = r.w.Ops.SendMockOnOutcome
			}
			fire := func() {
				fills, errs, sends = fireCross(sender, *best)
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
	if best == nil {
		return
	}
	key := watchgroup.HitKey{Kind: best.Kind, Indices: [3]int{best.Legs[0].Index, best.Legs[1].Index, -1}, Prices: best.Prices, Cost: best.Per, Quantity: best.Qty}
	if best.count() > 2 {
		key.Indices[2] = best.Legs[2].Index
	}
	if r.recentSeen(key) {
		return
	}
	r.recentMark(key, best.At)
	hit := GrabHit{Pick: *best, Limits: lim, ArbOppNo: arbID, TimeListJSON: fireJSON, Fills: fills, FillErrs: errs, Sends: sends}
	hit.Legs = r.snapTripleLegs(*best)
	detail := map[string]any{"ordered": ordered, "trigger_platform": platform, "trigger_at_ms": start.UnixMilli(), "strategy_53": true, "route_strategy": best.Kind}
	hit.ExtData = yesno.ExtDataJSON(best.SizeCheck.Snapshot, detail)
	if ordered {
		SaveGrabHitAsync(r.persistDeps(), mapKey, hit)
	}
}

func crossEnabled(w *watchgroup.Watch, kind string) bool {
	return w == nil || w.Ops.StrategyEnabled == nil || w.Ops.StrategyEnabled(kind)
}

func (r *Runner) crossPicks() []TriplePick {
	if r.w == nil || r.w.Store() == nil {
		return nil
	}
	view, at := r.w.StrategySnapshot()
	var poly []crossPolyLeg
	var handicaps []crossHandicap
	for i := 0; i < r.w.OutcomeCount(); i++ {
		oc := r.w.OutcomeAt(i)
		if oc == nil {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(oc.OutcomeType))
		if typ == "moneyline" && strings.EqualFold(strings.TrimSpace(oc.Platform), appcommon.PlatformPolymarket) {
			team, draw := crossTeamName(oc)
			if team != "" || draw {
				poly = append(poly, crossPolyLeg{idx: i, team: team, draw: draw})
			}
		}
		if typ == "handicap" && strings.EqualFold(strings.TrimSpace(oc.Platform), appcommon.PlatformSxbet) {
			if h, ok := parseCrossHandicap(oc); ok && math.Abs(math.Abs(h.yesLine)-0.5) < 1e-6 {
				h.idx = i
				handicaps = append(handicaps, h)
			}
		}
	}
	if len(poly) < 3 || len(handicaps) == 0 {
		return nil
	}
	draw := crossPolyLeg{idx: -1}
	var teams []crossPolyLeg
	for _, p := range poly {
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
	for _, h := range handicaps {
		minus, plus := h.yesTeam, h.noTeam
		sxMinusYes := h.yesLine < 0
		if !sxMinusYes {
			minus, plus = h.noTeam, h.yesTeam
		}
		mi, oi, ok := matchCrossTeams(teams, minus, plus)
		if !ok {
			continue
		}
		sx, sok := yesno.QuoteExecSide(r.w, view, h.idx)
		if !sok {
			continue
		}
		// -0.5 side. SX YES means minus team wins. The opposite orientation uses SX NO.
		sxBuyMinus := sxMinusYes
		out = append(out, r.makeCrossPick(view, at, sx, sxBuyMinus, false, []crossPolyLeg{teams[mi]}, "ONE_X2_VS_HALF_SPREAD_2LEG", 1))
		out = append(out, r.makeCrossPick(view, at, sx, sxBuyMinus, true, []crossPolyLeg{draw, teams[oi]}, "ONE_X2_VS_HALF_SPREAD_3LEG", 1))
		// +0.5 side. SX NO means minus team does not win.
		sxBuyPlus := !sxBuyMinus
		out = append(out, r.makeCrossPick(view, at, sx, sxBuyPlus, true, []crossPolyLeg{teams[mi]}, "ONE_X2_VS_HALF_SPREAD_2LEG", 1))
		out = append(out, r.makeCrossPick(view, at, sx, sxBuyPlus, false, []crossPolyLeg{draw, teams[oi]}, "ONE_X2_NO_VS_HALF_SPREAD_3LEG", 2))
	}
	filtered := out[:0]
	for _, p := range out {
		if len(validCrossLegs(p)) == p.count() {
			filtered = append(filtered, p)
		}
	}
	return filtered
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
	for i := range legBuyYes {
		legBuyYes[i] = p.buyYesAt(i)
	}
	p.SizeCheck = yesno.CheckOrderSize(yesno.OrderSizeCheckInput{Platforms: platforms, BestAsks: asks, AskSizes: sizes, LegBuyYes: legBuyYes, MaxOrderQty: r.limits().MaxOrderQty, AmountLimits: r.limits().AmountLimits})
	p.SizeCheckOK = p.SizeCheck.OK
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
	if send == nil {
		return
	}
	fb := -1
	for i := 0; i < p.count(); i++ {
		if strings.EqualFold(p.Legs[i].Platform, appcommon.PlatformFB) {
			fb = i
			break
		}
	}
	sendOne := func(i int) {
		sends[i], errs[i] = send(p.Legs[i].Index, p.buyYesAt(i), p.Prices[i], p.Qty, uint8(i+1))
		fills[i] = sends[i].Fill
	}
	if fb >= 0 {
		sendOne(fb)
		if !fbLegSucceeded(sends[fb], errs[fb]) {
			return
		}
		// Poly legs are serial after FB succeeds.
		for i := 0; i < p.count(); i++ {
			if i == fb || !strings.EqualFold(p.Legs[i].Platform, appcommon.PlatformPolymarket) {
				continue
			}
			sendOne(i)
		}
		var wg sync.WaitGroup
		for i := 0; i < p.count(); i++ {
			if i == fb || strings.EqualFold(p.Legs[i].Platform, appcommon.PlatformPolymarket) {
				continue
			}
			wg.Add(1)
			go func(j int) { defer wg.Done(); sendOne(j) }(i)
		}
		wg.Wait()
		return
	}
	// Without FB, keep Poly submissions serial as well.
	for i := 0; i < p.count(); i++ {
		if strings.EqualFold(p.Legs[i].Platform, appcommon.PlatformPolymarket) {
			sendOne(i)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < p.count(); i++ {
		if strings.EqualFold(p.Legs[i].Platform, appcommon.PlatformPolymarket) {
			continue
		}
		wg.Add(1)
		go func(j int) { defer wg.Done(); sendOne(j) }(i)
	}
	wg.Wait()
	return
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
		YesLabel, NoLabel string `json:"yes_label"`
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
