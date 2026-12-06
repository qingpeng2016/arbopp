package makerarb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

type singlePolyLegExec struct {
	leg          PolyHedgeLeg
	orderID      string
	limitPrice   float64
	filledShares float64
	notionalUSDC float64
	avgPrice     float64
	feeUSDC      float64
	bookAsk      float64
	bookAskSz    float64
	err          error
}

// hedgeFillMultiLeg 执行 3 腿必然事件合成套利的并发双 Poly 腿 FAK 对冲（§5.1 / §5.3 / 对偶）。
// 两条 Poly 腿并发执行，尽可能压缩双腿时差；每条腿各自记录真实成交、真实费率与订单号，
// 最终以 3 行写入 orders（SideNo=1 SX, SideNo=2 PolyA, SideNo=3 PolyB）并以精确 3 赛果写入 maker_arb_profit。
func (h *Hedger) hedgeFillMultiLeg(
	ctx context.Context,
	pair QuotePair,
	fill SXFillEvent,
	out HedgeOutcome,
	route HedgeRoute,
	polyAcc httpentity.PolymarketAccount,
	polyAccOK bool,
	getLatestPolyBook func(tokenID string) (PolyBookSnapshot, bool),
	cfg Config,
	simMode bool,
	now time.Time,
) HedgeOutcome {
	stratType := persistententity.NormalizeMakerArbStrategyType(route.StrategyType)
	out.StrategyType = stratType
	out.PolyTokenID = route.PrimaryTokenID()

	if len(route.Legs) != 2 {
		out.Failed = true
		out.ErrMsg = "invalid_multi_leg_route"
		return out
	}

	// 模拟盘滚球按路径最大 Poly 延迟等待后再并发吃两条腿
	if simMode && pair.IsLive(now) && route.MaxDelaySec() > 0 {
		h.waitSimDelay(ctx, time.Duration(route.MaxDelaySec())*time.Second)
	}

	results := make([]singlePolyLegExec, 2)
	var wg sync.WaitGroup
	for idx := 0; idx < 2; idx++ {
		idx := idx
		leg := route.Legs[idx]
		boundLimit := 0.0
		if idx < len(fill.BoundPolyMaxSignPrices) {
			boundLimit = fill.BoundPolyMaxSignPrices[idx]
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx] = h.execSinglePolyLeg(
				ctx, leg, fill.NetShares, boundLimit,
				polyAcc, polyAccOK, getLatestPolyBook, cfg, simMode, now, idx+1,
			)
		}()
	}
	wg.Wait()

	var totalNotional, totalFee float64
	legShares := make([]float64, 2)
	shots := make([]PolyHedgeShot, 0, 2)
	orderIDs := make([]string, 0, 2)
	var errs []string
	minPolyAskSz := math.MaxFloat64
	sumPolyAsk := 0.0

	for i, res := range results {
		legShares[i] = res.filledShares
		totalNotional += res.notionalUSDC
		totalFee += res.feeUSDC
		sumPolyAsk += res.bookAsk
		if res.bookAskSz > 0 && res.bookAskSz < minPolyAskSz {
			minPolyAskSz = res.bookAskSz
		}
		if res.orderID != "" {
			orderIDs = append(orderIDs, res.orderID)
		}
		if res.err != nil {
			errs = append(errs, fmt.Sprintf("leg%d:%v", i+1, res.err))
		}
		shots = append(shots, PolyHedgeShot{
			OrderID:       res.orderID,
			ConditionID:   res.leg.ConditionID,
			TokenID:       res.leg.TokenID,
			Side:          res.leg.Side,
			LimitPrice:    res.limitPrice,
			RequestShares: fill.NetShares,
			FilledShares:  res.filledShares,
			AvgPrice:      res.avgPrice,
			FeeUSDC:       res.feeUSDC,
			ErrMsg:        errString(res.err),
		})
	}
	if minPolyAskSz == math.MaxFloat64 {
		minPolyAskSz = 0
	}

	minPolyFilled := math.Min(legShares[0], legShares[1])
	out.PolyShares = minPolyFilled
	if minPolyFilled > 0 && totalNotional > 0 {
		out.PolyAvgPrice = totalNotional / minPolyFilled
	} else if (legShares[0]+legShares[1]) > 0 && totalNotional > 0 {
		out.PolyAvgPrice = totalNotional / (legShares[0] + legShares[1])
	}
	out.PolyFeeUSDC = totalFee
	out.PolyOrderIDs = orderIDs
	out.PolyShots = shots
	out.PolyLegShares = legShares
	if len(orderIDs) > 0 {
		out.PolyOrderID = orderIDs[0]
	}

	st := ComputeSettlementMulti(stratType, fill.NetShares, legShares, fill.StakeUSDC, totalNotional, fill.CeRefundFeeUSDC, totalFee, now, pair.EventEndTime)
	out.TotalCostUSDC = st.Cost
	out.LockedPnLUSDC = st.MinProfit
	switch st.Status {
	case "FULL":
		out.FullyHedged = true
	case "PARTIAL":
		out.PartiallyHedged = true
		if len(errs) > 0 {
			out.ErrMsg = strings.Join(errs, "; ")
		} else {
			out.ErrMsg = fmt.Sprintf("partial_3leg_hedge_%.4f_%.4f_of_%.4f", legShares[0], legShares[1], fill.NetShares)
		}
	default:
		out.Failed = true
		if len(errs) > 0 {
			out.ErrMsg = strings.Join(errs, "; ")
		} else {
			out.ErrMsg = "multi_leg_poly_hedge_zero_fill"
		}
	}

	h.persistPairOrders(ctx, pair, fill, out, route.Legs[0].Side, simMode, cfg, sumPolyAsk, minPolyAskSz, now)
	return out
}

func (h *Hedger) execSinglePolyLeg(
	ctx context.Context,
	leg PolyHedgeLeg,
	wantShares float64,
	boundLimit float64,
	polyAcc httpentity.PolymarketAccount,
	polyAccOK bool,
	getLatestPolyBook func(tokenID string) (PolyBookSnapshot, bool),
	cfg Config,
	simMode bool,
	now time.Time,
	legIdx int,
) singlePolyLegExec {
	out := singlePolyLegExec{leg: leg}
	snap, hasSnap := PolyBookSnapshot{}, false
	if getLatestPolyBook != nil {
		snap, hasSnap = getLatestPolyBook(leg.TokenID)
	}
	if hasSnap {
		out.bookAsk = snap.BestAsk
		out.bookAskSz = snap.BestAskSz
	}
	feeCoef := h.effectivePolyFeeCoef(leg.TokenID, cfg.PolyTakerFeeCoef, now)

	baseAsk := snap.BestAsk
	if !hasSnap || !(baseAsk > 0 && baseAsk < 1) {
		baseAsk = 0.5
	}
	limit1 := boundLimit
	if !(limit1 > 0 && limit1 < 1) {
		limit1 = math.Min(0.99, baseAsk+cfg.HedgeMaxSlippage)
	}
	out.limitPrice = limit1

	if simMode {
		out.orderID = fmt.Sprintf("sim_poly_%s_l%d", strconv.FormatInt(now.UnixNano(), 36), legIdx)
		if hasSnap && len(snap.Asks) > 0 {
			filled, notional, fee := simWalkBuyAsks(snap.Asks, limit1, wantShares, feeCoef, 5)
			out.filledShares = filled
			out.notionalUSDC = notional
			out.feeUSDC = fee
			if filled > 0 {
				out.avgPrice = notional / filled
			} else {
				out.err = fmt.Errorf("sim_ask_%.4f_gt_limit_%.4f", snap.Asks[0].Price, limit1)
			}
		} else if hasSnap && snap.BestAsk > 0 && snap.BestAsk < 1 {
			if snap.BestAsk <= limit1+1e-9 {
				f := wantShares
				if snap.BestAskSz > 0 && snap.BestAskSz < f {
					f = snap.BestAskSz
				}
				out.filledShares = f
				out.notionalUSDC = f * snap.BestAsk
				out.avgPrice = snap.BestAsk
				out.feeUSDC = f * PolyTakerFeePerShare(snap.BestAsk, feeCoef)
			} else {
				out.err = fmt.Errorf("sim_ask_%.4f_gt_limit_%.4f", snap.BestAsk, limit1)
			}
		} else {
			out.err = fmt.Errorf("sim_poly_book_missing")
		}
		return out
	}

	if h.poly == nil || !polyAccOK {
		out.err = fmt.Errorf("poly hedge credentials or client missing")
		return out
	}
	oid1, f1, px1, err1 := h.poly.PlaceBuyFAK(ctx, polyAcc, leg.TokenID, limit1, wantShares, leg.NegRisk)
	out.orderID = oid1
	if f1 > 0 {
		out.filledShares += f1
		out.notionalUSDC += f1 * px1
		out.feeUSDC += f1 * PolyTakerFeePerShare(px1, feeCoef)
	}
	out.err = err1

	// 若仍有明显残余且非 delayed 歧义状态，补发一次带滑点保护的二次追单
	remain := wantShares - out.filledShares
	if !errors.Is(err1, errPolyFAKUnconfirmed) && !isAmbiguousSendErr(err1) && remain > wantShares*0.01 && remain >= 0.5 {
		retryAsk := baseAsk
		if getLatestPolyBook != nil {
			if s2, ok2 := getLatestPolyBook(leg.TokenID); ok2 && s2.BestAsk > 0 && s2.BestAsk < 1 {
				retryAsk = s2.BestAsk
			}
		}
		limit2 := math.Min(0.99, retryAsk+cfg.HedgeMaxSlippage*1.5)
		oid2, f2, px2, err2 := h.poly.PlaceBuyFAK(ctx, polyAcc, leg.TokenID, limit2, remain, leg.NegRisk)
		if out.orderID == "" {
			out.orderID = oid2
		}
		if f2 > 0 {
			out.filledShares += f2
			out.notionalUSDC += f2 * px2
			out.feeUSDC += f2 * PolyTakerFeePerShare(px2, feeCoef)
		}
		if err2 != nil {
			out.err = err2
		} else if out.filledShares >= wantShares*0.99 {
			out.err = nil
		}
	}
	if out.filledShares > 0 {
		out.avgPrice = out.notionalUSDC / out.filledShares
	}
	return out
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
