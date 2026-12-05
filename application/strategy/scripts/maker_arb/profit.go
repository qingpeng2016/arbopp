package makerarb

import (
	"encoding/json"
	"math"
	"time"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

// ProfitInput 一笔套利落利润表所需的成交与当时盘口。
type ProfitInput struct {
	ArbOppNo       string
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
}

// BuildMakerArbProfit 汇总实际盈亏（可为负）并按盘口深度估算不受 min/max 份额约束的理论最大。
func BuildMakerArbProfit(in ProfitInput) *persistententity.MakerArbProfit {
	matched := in.SXShares
	if in.PolyShares < matched {
		matched = in.PolyShares
	}
	if matched < 0 {
		matched = 0
	}
	cost := in.SXStake + in.PolyShares*in.PolyPrice + in.PolyFee + in.SXFee
	payout := matched
	profit := payout - cost

	status := "FAILED"
	switch {
	case in.FullyHedged:
		status = "FULL"
	case in.Partial || (in.PolyShares > 0 && in.SXShares > 0 && math.Abs(in.SXShares-in.PolyShares) > 0.05):
		status = "PARTIAL"
	case in.Failed || in.PolyShares <= 0:
		status = "FAILED"
	}

	unit := 0.0
	if matched > 1e-9 {
		unit = profit / matched
	} else if in.SXPrice > 0 && in.PolyAsk > 0 && in.PolyAsk < 1 {
		feePer := 0.0
		if in.PolyShares > 1e-9 {
			feePer = in.PolyFee / in.PolyShares
		}
		unit = 1 - in.SXPrice - in.PolyAsk - feePer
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
	capped := in.MaxQuoteShares > 0 && in.SXShares+1e-6 < theoShares && in.SXShares <= in.MaxQuoteShares+1e-6
	theoProfit := theoShares * unit

	snap := map[string]any{
		"sx_price":          round6(in.SXPrice),
		"sx_shares":         round6(in.SXShares),
		"sx_stake":          round6(in.SXStake),
		"sx_ask":            round6(in.SXAsk),
		"sx_ask_sz":         round6(in.SXAskSz),
		"poly_price":        round6(in.PolyPrice),
		"poly_shares":       round6(in.PolyShares),
		"poly_fee":          round6(in.PolyFee),
		"poly_ask":          round6(in.PolyAsk),
		"poly_ask_sz":       round6(in.PolyAskSz),
		"poly_bid":          round6(in.PolyBid),
		"poly_bid_sz":       round6(in.PolyBidSz),
		"min_quote_shares":  round6(in.MinQuoteShares),
		"max_quote_shares":  round6(in.MaxQuoteShares),
		"matched_shares":    round6(matched),
		"unit_profit":       round6(unit),
		"theo_max_shares":   round6(theoShares),
		"theo_max_profit":   round6(theoProfit),
		"limit_reason":      limit,
		"capped_by_max_quote": capped,
		"hedge_status":      status,
		"note":              "theo ignores min/max quote shares; limited by the thinner of SX ask residual and Poly ask size at fill",
	}
	raw, _ := json.Marshal(snap)

	isSim := 0
	if in.IsSim {
		isSim = 1
	}
	filledAt := in.FilledAt
	if filledAt.IsZero() {
		filledAt = time.Now().UTC()
	}
	return &persistententity.MakerArbProfit{
		ArbOppNo:          in.ArbOppNo,
		StrategyType:      TaskName,
		MapKey:            in.MapKey,
		IsSim:             isSim,
		Node:              in.Node,
		HedgeStatus:       status,
		SXShares:          dec(in.SXShares),
		PolyShares:        dec(in.PolyShares),
		MatchedShares:     dec(matched),
		SXPrice:           dec(in.SXPrice),
		PolyPrice:         dec(in.PolyPrice),
		CostUSDC:          dec(cost),
		FeeUSDC:           dec(in.SXFee + in.PolyFee),
		PayoutUSDC:        dec(payout),
		ProfitUSDC:        dec(profit),
		MinQuoteShares:    dec(in.MinQuoteShares),
		MaxQuoteShares:    dec(in.MaxQuoteShares),
		QuoteShares:       dec(in.SXShares),
		TheoMaxShares:     dec(theoShares),
		TheoMaxProfitUSDC: dec(theoProfit),
		LimitReason:       limit,
		SnapshotJSON:      string(raw),
		ErrMsg:            in.ErrMsg,
		FilledAt:          filledAt,
	}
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
