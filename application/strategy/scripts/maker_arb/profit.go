package makerarb

import (
	"encoding/json"
	"math"
	"strings"
	"time"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

// ProfitInput 一笔套利落利润表所需的成交与当时盘口。
type ProfitInput struct {
	ArbOppNo       string
	StrategyType   string
	MapKey         string
	IsSim          bool
	Node           string
	SXShares       float64
	SXPrice        float64
	SXStake        float64
	SXFee          float64
	PolyShares     float64
	PolyPrice      float64
	PolyFee        float64
	PolyLegShares  []float64 // 3 腿套利时为两条 Poly 腿各自成交份额；为空时按单腿 PolyShares 计算
	FullyHedged    bool
	Partial        bool
	Failed         bool
	ErrMsg         string
	PolyAsk        float64
	PolyAskSz      float64
	PolyBid        float64
	PolyBidSz      float64
	SXAsk          float64
	SXAskSz        float64
	MinQuoteShares float64
	MaxQuoteShares float64
	FilledAt       time.Time
	SettleAt       time.Time
}

// Settlement 两种赛果下的利润。份额可以不同：Poly 按限价锁定金额，成交更便宜时会换成更多份额。
type Settlement struct {
	Status      string
	SXShares    float64
	PolyShares  float64
	Matched     float64
	Cost        float64
	Fee         float64
	Payout      float64
	Profit      float64
	MinProfit   float64
	MaxProfit   float64
	AvgProfit   float64
	MinAnn      float64
	MaxAnn      float64
	AvgAnn      float64
	HasAnn      bool
	HoldSeconds int64
}

// ComputeSettlement 用双边实际成交算最差、最好和平均利润（2 腿互补套利便捷入口）。
// 一边赢时兑付该边的份额，另一边兑付 0。成本是两边成交额加手续费。
// 年化 = 利润 / 成本 / 持有时间 × 365 天。没有结束时间、或持有不足 1 分钟时不算年化。
func ComputeSettlement(sxShares, polyShares, sxNotional, polyNotional, sxFee, polyFee float64, filled, settle time.Time) Settlement {
	return ComputeSettlementMulti(
		persistententity.StrategyTypeBinaryYesNo,
		sxShares, []float64{polyShares},
		sxNotional, polyNotional, sxFee, polyFee, filled, settle,
	)
}

// ComputeSettlementMulti 支持 2 腿（赔付 1x）与 3 腿（YES 三路赔付 1x，NO 三路赔付 2x）的精确赛果结算。
func ComputeSettlementMulti(strategyType string, sxShares float64, polyLegShares []float64, sxNotional, polyNotional, sxFee, polyFee float64, filled, settle time.Time) Settlement {
	sxShares = nonNeg(sxShares)
	sxNotional = nonNeg(sxNotional)
	polyNotional = nonNeg(polyNotional)
	sxFee = nonNeg(sxFee)
	polyFee = nonNeg(polyFee)
	fee := sxFee + polyFee
	cost := sxNotional + polyNotional + fee

	payoutMult := persistententity.StrategyPayoutMultiplier(strategyType)
	var outcomes []float64
	var polySummary float64
	var matched float64
	status := "FAILED"

	if len(polyLegShares) >= 2 {
		p0 := nonNeg(polyLegShares[0])
		p1 := nonNeg(polyLegShares[1])
		polySummary = math.Min(p0, p1)
		matched = math.Min(sxShares, polySummary)
		if payoutMult >= 1.5 {
			// 三路 NO：任意赛果必有且仅有两条腿赔付 1
			outcomes = []float64{
				sxShares + p0 - cost,
				sxShares + p1 - cost,
				p0 + p1 - cost,
			}
		} else {
			// 三路 YES：任意赛果必有且仅有一条腿赔付 1
			outcomes = []float64{
				sxShares - cost,
				p0 - cost,
				p1 - cost,
			}
		}
		if sxShares > 1e-8 && (p0 > 1e-8 || p1 > 1e-8) {
			if p0+1e-9 >= sxShares*0.99 && p1+1e-9 >= sxShares*0.99 {
				status = "FULL"
			} else {
				status = "PARTIAL"
			}
		}
	} else {
		p0 := 0.0
		if len(polyLegShares) == 1 {
			p0 = nonNeg(polyLegShares[0])
		}
		polySummary = p0
		matched = math.Min(sxShares, p0)
		outcomes = []float64{
			sxShares - cost,
			p0 - cost,
		}
		if sxShares > 1e-8 && p0 > 1e-8 {
			if p0+1e-9 >= sxShares*0.99 {
				status = "FULL"
			} else {
				status = "PARTIAL"
			}
		}
	}

	minP, maxP := outcomes[0], outcomes[0]
	sumP := 0.0
	for _, v := range outcomes {
		if v < minP {
			minP = v
		}
		if v > maxP {
			maxP = v
		}
		sumP += v
	}
	avgP := sumP / float64(len(outcomes))

	out := Settlement{
		Status: status, SXShares: sxShares, PolyShares: polySummary,
		Matched: matched, Cost: cost, Fee: fee, Payout: matched * payoutMult,
		Profit: minP, MinProfit: minP, MaxProfit: maxP, AvgProfit: avgP,
	}
	if !filled.IsZero() && !settle.IsZero() && settle.After(filled) && cost > 1e-9 {
		hold := settle.Sub(filled)
		if hold >= time.Minute {
			scale := float64(365*24*time.Hour) / float64(hold)
			out.HasAnn = true
			out.HoldSeconds = int64(hold / time.Second)
			out.MinAnn = minP / cost * scale
			out.MaxAnn = maxP / cost * scale
			out.AvgAnn = out.AvgProfit / cost * scale
		}
	}
	return out
}

// ParseEventTimeUTC 解析场次结束时间。
func ParseEventTimeUTC(raw string) (time.Time, bool) {
	return parseEventTimeUTC(&raw)
}

// LatestEventEnd 取最晚的一场结束时间，作为年化的结算时点。
func LatestEventEnd(raws []string) (time.Time, bool) {
	var best time.Time
	ok := false
	for _, raw := range raws {
		t, good := ParseEventTimeUTC(raw)
		if !good {
			continue
		}
		if !ok || t.After(best) {
			best, ok = t, true
		}
	}
	return best, ok
}

// BuildMakerArbProfit 汇总实际盈亏（可为负）并按盘口深度估算不受 min/max 份额约束的理论最大。
func BuildMakerArbProfit(in ProfitInput) *persistententity.MakerArbProfit {
	polyNotional := 0.0
	if in.PolyShares > 0 && in.PolyPrice > 0 {
		polyNotional = in.PolyShares * in.PolyPrice
	}
	filledAt := in.FilledAt
	if filledAt.IsZero() {
		filledAt = time.Now().UTC()
	}
	stratType := persistententity.NormalizeMakerArbStrategyType(in.StrategyType)
	polyLegs := in.PolyLegShares
	if len(polyLegs) == 0 {
		polyLegs = []float64{in.PolyShares}
	}
	st := ComputeSettlementMulti(stratType, in.SXShares, polyLegs, in.SXStake, polyNotional, in.SXFee, in.PolyFee, filledAt, in.SettleAt)
	matched := st.Matched
	profit := st.Profit
	status := st.Status

	unit := 0.0
	if matched > 1e-9 {
		unit = profit / matched
	}

	theoShares := matched
	limit := "no_book_snapshot"
	switch {
	case in.PolyAskSz > 0 && in.SXAskSz > 0:
		if in.PolyAskSz <= in.SXAskSz {
			theoShares = in.PolyAskSz
			limit = "poly_ask_depth"
		} else {
			theoShares = in.SXAskSz
			limit = "sx_ask_depth"
		}
	case in.PolyAskSz > 0:
		theoShares = in.PolyAskSz
		limit = "poly_ask_depth"
	case in.SXAskSz > 0:
		theoShares = in.SXAskSz
		limit = "sx_ask_depth"
	}
	if theoShares < 0 {
		theoShares = 0
	}
	if status != "FULL" {
		unit = 0
		theoShares = 0
	}
	capped := in.MaxQuoteShares > 0 && in.SXShares+1e-6 < theoShares && in.SXShares <= in.MaxQuoteShares+1e-6
	theoProfit := theoShares * unit
	errMsg := in.ErrMsg
	if status == "FULL" {
		errMsg = ""
	}

	snap := map[string]any{
		"sx_price":            round6(in.SXPrice),
		"sx_shares":           round6(in.SXShares),
		"sx_stake":            round6(in.SXStake),
		"sx_ask":              round6(in.SXAsk),
		"sx_ask_sz":           round6(in.SXAskSz),
		"poly_price":          round6(in.PolyPrice),
		"poly_shares":         round6(in.PolyShares),
		"poly_fee":            round6(in.PolyFee),
		"poly_ask":            round6(in.PolyAsk),
		"poly_ask_sz":         round6(in.PolyAskSz),
		"poly_bid":            round6(in.PolyBid),
		"poly_bid_sz":         round6(in.PolyBidSz),
		"min_quote_shares":    round6(in.MinQuoteShares),
		"max_quote_shares":    round6(in.MaxQuoteShares),
		"matched_shares":      round6(matched),
		"unit_profit":         round6(unit),
		"theo_max_shares":     round6(theoShares),
		"theo_max_profit":     round6(theoProfit),
		"limit_reason":        limit,
		"capped_by_max_quote": capped,
		"hedge_status":        status,
		"min_profit":          round6(st.MinProfit),
		"max_profit":          round6(st.MaxProfit),
		"avg_profit":          round6(st.AvgProfit),
		"cost":                round6(st.Cost),
		"fee":                 round6(st.Fee),
		"note":                "min/max/avg are the two settlement outcomes. Unequal shares: Poly locks the limit notional and converts a better fill into more shares.",
	}
	raw, _ := json.Marshal(snap)

	isSim := 0
	if in.IsSim {
		isSim = 1
	}
	row := &persistententity.MakerArbProfit{
		ArbOppNo:          in.ArbOppNo,
		StrategyMode:      persistententity.StrategyModeMakerArb,
		StrategyType:      stratType,
		MapKey:            in.MapKey,
		IsSim:             isSim,
		Node:              in.Node,
		MinQuoteShares:    dec(in.MinQuoteShares),
		MaxQuoteShares:    dec(in.MaxQuoteShares),
		QuoteShares:       dec(in.SXShares),
		TheoMaxShares:     dec(theoShares),
		TheoMaxProfitUSDC: dec(theoProfit),
		LimitReason:       limit,
		SnapshotJSON:      string(raw),
		ErrMsg:            errMsg,
		FilledAt:          filledAt,
	}
	applySettlement(row, st, in.SXPrice, in.PolyPrice, in.SettleAt)
	return row
}

// RebuildProfitFromOrders 用 orders 里回查后的真实成交覆盖结算字段，保留原盘口快照里的深度。
func RebuildProfitFromOrders(existing *persistententity.MakerArbProfit, orders []*persistententity.ArbBinaryOrder, settle time.Time) *persistententity.MakerArbProfit {
	var sxShares, polySharesSum, sxNotional, polyNotional, sxFee, polyFee float64
	var polyLegShares []float64
	var opp, mapKey, node, errMsg, stratType string
	isSim := 0
	var filled time.Time
	for _, o := range orders {
		if o == nil {
			continue
		}
		if opp == "" {
			opp = strings.TrimSpace(o.ArbOppNo)
		}
		if stratType == "" {
			stratType = persistententity.NormalizeMakerArbStrategyType(o.StrategyType)
		}
		if mapKey == "" {
			mapKey = o.MapKey
		}
		if node == "" {
			node = o.Node
		}
		if o.IsSim != 0 {
			isSim = 1
		}
		fill := nonNeg(o.TradeQty.InexactFloat64())
		amt := nonNeg(o.TradeAmount.InexactFloat64())
		px := nonNeg(o.TradePrice.InexactFloat64())
		fee := nonNeg(o.Fee.InexactFloat64())
		if amt <= 0 && px > 0 && fill > 0 {
			amt = px * fill
		}
		switch strings.ToUpper(strings.TrimSpace(o.Platform)) {
		case "SXBET":
			sxShares += fill
			sxNotional += amt
			sxFee += fee
		case "POLYMARKET":
			polyLegShares = append(polyLegShares, fill)
			polySharesSum += fill
			polyNotional += amt
			polyFee += fee
			if fill <= 1e-8 && strings.TrimSpace(o.ErrMsg) != "" {
				errMsg = o.ErrMsg
			}
		}
		if !o.SentAt.IsZero() && (filled.IsZero() || o.SentAt.Before(filled)) {
			filled = o.SentAt.UTC()
		}
	}
	if stratType == "" {
		stratType = persistententity.StrategyTypeBinaryYesNo
	}
	row := &persistententity.MakerArbProfit{
		StrategyMode: persistententity.StrategyModeMakerArb,
		StrategyType: stratType,
		ArbOppNo:     opp, MapKey: mapKey, Node: node, IsSim: isSim,
	}
	if existing != nil {
		cp := *existing
		row = &cp
		row.ArbOppNo = opp
		row.StrategyMode = persistententity.StrategyModeMakerArb
		row.StrategyType = stratType
		if mapKey != "" {
			row.MapKey = mapKey
		}
		if node != "" {
			row.Node = node
		}
		row.IsSim = isSim
		if !existing.FilledAt.IsZero() {
			filled = existing.FilledAt
		}
		if settle.IsZero() && existing.SettleAt != nil {
			settle = existing.SettleAt.UTC()
		}
	}
	if filled.IsZero() {
		filled = time.Now().UTC()
	}
	sxPx := 0.0
	if sxShares > 0 && sxNotional > 0 {
		sxPx = sxNotional / sxShares
	}
	polyPx := 0.0
	if len(polyLegShares) >= 2 {
		minPoly := math.Min(polyLegShares[0], polyLegShares[1])
		if minPoly > 0 && polyNotional > 0 {
			polyPx = polyNotional / minPoly
		}
	} else if polySharesSum > 0 && polyNotional > 0 {
		polyPx = polyNotional / polySharesSum
	}
	st := ComputeSettlementMulti(stratType, sxShares, polyLegShares, sxNotional, polyNotional, sxFee, polyFee, filled, settle)
	if st.Status != "FULL" && errMsg != "" {
		row.ErrMsg = errMsg
	}
	row.FilledAt = filled
	if row.QuoteShares.IsZero() {
		row.QuoteShares = dec(sxShares)
	}
	theoShares, _ := row.TheoMaxShares.Float64()
	unit := 0.0
	if st.Matched > 1e-9 && st.Status == "FULL" {
		unit = st.MinProfit / st.Matched
	}
	if st.Status != "FULL" {
		theoShares = 0
		unit = 0
	}
	row.TheoMaxShares = dec(theoShares)
	row.TheoMaxProfitUSDC = dec(theoShares * unit)
	applySettlement(row, st, sxPx, polyPx, settle)
	row.SnapshotJSON = overlaySnapshot(row.SnapshotJSON, st, sxPx, polyPx, sxNotional, polyFee, unit, theoShares)
	return row
}

func applySettlement(row *persistententity.MakerArbProfit, st Settlement, sxPx, polyPx float64, settle time.Time) {
	row.HedgeStatus = st.Status
	row.SXShares = dec(st.SXShares)
	row.PolyShares = dec(st.PolyShares)
	row.MatchedShares = dec(st.Matched)
	row.SXPrice = dec(sxPx)
	row.PolyPrice = dec(polyPx)
	row.CostUSDC = dec(st.Cost)
	row.FeeUSDC = dec(st.Fee)
	row.PayoutUSDC = dec(st.Payout)
	row.ProfitUSDC = dec(st.Profit)
	row.MinProfitUSDC = dec(st.MinProfit)
	row.MaxProfitUSDC = dec(st.MaxProfit)
	row.AvgProfitUSDC = dec(st.AvgProfit)
	row.MinAnnualized = dec(st.MinAnn)
	row.MaxAnnualized = dec(st.MaxAnn)
	row.AvgAnnualized = dec(st.AvgAnn)
	row.HoldSeconds = int(st.HoldSeconds)
	if !settle.IsZero() {
		t := settle.UTC()
		row.SettleAt = &t
	}
	if st.Status == "FULL" {
		row.ErrMsg = ""
	}
}

func overlaySnapshot(raw string, st Settlement, sxPx, polyPx, sxStake, polyFee, unit, theoShares float64) string {
	snap := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &snap)
	}
	if snap == nil {
		snap = map[string]any{}
	}
	snap["sx_price"] = round6(sxPx)
	snap["sx_shares"] = round6(st.SXShares)
	snap["sx_stake"] = round6(sxStake)
	snap["poly_price"] = round6(polyPx)
	snap["poly_shares"] = round6(st.PolyShares)
	snap["poly_fee"] = round6(polyFee)
	snap["matched_shares"] = round6(st.Matched)
	snap["unit_profit"] = round6(unit)
	snap["theo_max_shares"] = round6(theoShares)
	snap["theo_max_profit"] = round6(theoShares * unit)
	snap["hedge_status"] = st.Status
	snap["min_profit"] = round6(st.MinProfit)
	snap["max_profit"] = round6(st.MaxProfit)
	snap["avg_profit"] = round6(st.AvgProfit)
	snap["cost"] = round6(st.Cost)
	snap["fee"] = round6(st.Fee)
	if st.HasAnn {
		snap["min_annualized"] = round6(st.MinAnn)
		snap["max_annualized"] = round6(st.MaxAnn)
		snap["avg_annualized"] = round6(st.AvgAnn)
		snap["hold_seconds"] = st.HoldSeconds
	}
	out, err := json.Marshal(snap)
	if err != nil {
		return raw
	}
	return string(out)
}

func nonNeg(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func dec(v float64) decimal.Decimal {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		v = 0
	}
	return decimal.NewFromFloat(v)
}

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}
