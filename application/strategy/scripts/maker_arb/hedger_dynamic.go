package makerarb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"

	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

// isAmbiguousSendErr 判断 HTTP 发单失败是否属于“网络超时/断连/回包丢失”等无法确认交易所是否已受理的歧义错误。
// 对此类错误必须将意图标为 IntentUnknown 冻结覆盖份额，严禁盲目重发导致双倍买入。
func isAmbiguousSendErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, kw := range []string{"timeout", "deadline", "eof", "connection reset", "broken pipe", "502", "503", "504"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// simWalkBuyAsks 模拟盘按 Polymarket 多档卖盘逐档吃单（不超过 limitPrice），返回实际成交份数、总支出与逐档精确 Taker 费。
func simWalkBuyAsks(asks []dynamicsizing.PriceLevel, limitPrice, wantShares, feeCoef float64, maxLevels int) (filled, notional, fee float64) {
	if wantShares <= 0 || !(limitPrice > 0 && limitPrice < 1) {
		return 0, 0, 0
	}
	if maxLevels <= 0 || maxLevels > len(asks) {
		maxLevels = len(asks)
	}
	rem := wantShares
	for i := 0; i < maxLevels && rem > 1e-9; i++ {
		lv := asks[i]
		if lv.Price <= 0 || lv.Size <= 0 {
			continue
		}
		if lv.Price > limitPrice+1e-9 {
			break
		}
		take := lv.Size
		if take > rem {
			take = rem
		}
		filled += take
		notional += take * lv.Price
		fee += take * PolyTakerFeePerShare(lv.Price, feeCoef)
		rem -= take
	}
	return filled, notional, fee
}

func (h *Hedger) ensureDynamicTracker() *dynamicsizing.HedgeTracker {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tracker == nil {
		tr, _ := dynamicsizing.NewHedgeTracker("")
		h.tracker = tr
	}
	return h.tracker
}

// hedgeFillDynamic 动态份额子策略对冲执行（P0-1 / P0-2 / P0-3 / P0-5 完整闭环，同时支持模拟盘与实盘）。
func (h *Hedger) hedgeFillDynamic(
	ctx context.Context,
	pair QuotePair,
	fill SXFillEvent,
	out HedgeOutcome,
	hedgeToken, polySide string,
	polyAcc httpentity.PolymarketAccount,
	polyAccOK bool,
	getLatestPolyBook func(tokenID string) (PolyBookSnapshot, bool),
	snap PolyBookSnapshot,
	hasSnap bool,
	baseAsk float64,
	cfg Config,
	simMode bool,
	now time.Time,
) HedgeOutcome {
	dsCfg := cfg.EffectiveDynamicSizing()
	feeCoef := h.effectivePolyFeeCoef(hedgeToken, cfg.PolyTakerFeeCoef, now)
	dsCfg.PolyTakerFeeCoef = feeCoef
	tr := h.ensureDynamicTracker()

	accountKey := "sim"
	if !simMode {
		accountKey = strings.TrimSpace(polyAcc.ProxyAddress)
		if accountKey == "" {
			accountKey = strings.TrimSpace(polyAcc.EOAAddress)
		}
		if accountKey == "" {
			accountKey = "live"
		}
	}

	// 1. 幂等记录本笔 SX 确认成交到净持仓台账。
	if _, err := tr.RecordSXConfirmedFill(accountKey, pair.MapKey, hedgeToken, fill.FillID, fill.NetShares, fill.StakeUSDC); err != nil {
		out.Failed = true
		out.ErrMsg = fmt.Sprintf("record_sx_fill_err: %v", err)
		return out
	}

	// 模拟盘滚球按 PolyDelaySec 等待后再读最新多档盘口。
	simDelay := time.Duration(0)
	if simMode && pair.IsLive(now) && pair.PolyDelaySec > 0 {
		simDelay = time.Duration(pair.PolyDelaySec) * time.Second
		h.waitSimDelay(ctx, simDelay)
	}

	snap1, ok1 := snap, hasSnap
	if getLatestPolyBook != nil {
		if latest, ok := getLatestPolyBook(hedgeToken); ok {
			snap1, ok1 = latest, true
		}
	}
	asks1 := snap1.ToDynamicBook().EffectiveAsks(dsCfg.WalkLevels())
	if len(asks1) == 0 && baseAsk > 0 && baseAsk < 1 {
		asks1 = []dynamicsizing.PriceLevel{{Price: baseAsk, Size: fill.NetShares * 5}}
	}

	boundMaxSign := fill.BoundPolyMaxSignPrice
	if !(boundMaxSign > 0 && boundMaxSign < 1) {
		if meta, ok := tr.GetBoundOrderMeta(fill.OrderID); ok && meta.PolyMaxSignPrice > 0 && meta.PolyMaxSignPrice < 1 {
			boundMaxSign = meta.PolyMaxSignPrice
		}
	}

	h.mu.Lock()
	emergBufFn := h.emergencyBufFn
	consumeEmergFn := h.consumeEmergencyFn
	releaseEmergFn := h.releaseEmergencyFn
	h.mu.Unlock()

	emergAvail := math.MaxFloat64
	if emergBufFn != nil {
		emergAvail = emergBufFn()
	}

	// 2. 在锁内原子规划净缺口 + 三分支 <$1 碎单分流 + 发单前强持久化 PENDING 意图（写失败直接中止）。
	fp1 := fmt.Sprintf("h1_%s_%d_%d", fill.FillID, now.UnixNano(), h.seq.Add(1))
	plan1, intent1, planErr := tr.PlanAndReserveIntent(
		accountKey, pair.MapKey, fill.OrderID, hedgeToken, fp1,
		asks1, boundMaxSign, emergAvail, dsCfg, now,
	)
	if planErr != nil {
		out.Failed = true
		out.ErrMsg = planErr.Error()
		h.persistPairOrders(ctx, pair, fill, out, polySide, simMode, cfg, baseAsk, snap1.BestAskSz, now)
		return out
	}

	switch plan1.Action {
	case dynamicsizing.HedgeSkip:
		// 已被前笔超买库存或在途未决单覆盖，不重复发单，但仍落库审计该 SX 成交。
		out.FullyHedged = true
		out.ErrMsg = plan1.Reason
		h.persistPairOrders(ctx, pair, fill, out, polySide, simMode, cfg, baseAsk, snap1.BestAskSz, now)
		return out
	case dynamicsizing.HedgeDustPool:
		out.DustPooled = true
		out.PartiallyHedged = true
		out.ErrMsg = plan1.Reason
		h.persistPairOrders(ctx, pair, fill, out, polySide, simMode, cfg, baseAsk, snap1.BestAskSz, now)
		return out
	case dynamicsizing.HedgeHaltAndEscalate:
		out.HaltedDirection = true
		out.Failed = true
		out.ErrMsg = plan1.Reason
		h.persistPairOrders(ctx, pair, fill, out, polySide, simMode, cfg, baseAsk, snap1.BestAskSz, now)
		return out
	}

	var consumedEmerg float64
	if plan1.ExtraRoundupUSDC > 0 && consumeEmergFn != nil {
		if !consumeEmergFn(plan1.ExtraRoundupUSDC) {
			out.HaltedDirection = true
			out.Failed = true
			out.ErrMsg = "emergency_buffer_insufficient_for_roundup"
			_ = tr.UpdateIntentResult(intent1.Fingerprint, "", dynamicsizing.IntentTerminal, 0, 0, now)
			h.persistPairOrders(ctx, pair, fill, out, polySide, simMode, cfg, baseAsk, snap1.BestAskSz, now)
			return out
		}
		consumedEmerg += plan1.ExtraRoundupUSDC
	}
	defer func() {
		if consumedEmerg > 0 && releaseEmergFn != nil {
			releaseEmergFn(consumedEmerg)
		}
	}()

	var orderIDs []string
	var shots []PolyHedgeShot
	var totalPolyFilled float64
	var polyWeightedNotional float64
	var totalPolyFee float64
	var hedgeErr error
	var shot1Uncertain bool

	// 3. 执行第一枪（绑定限价 + 精确无截断份数）。
	if simMode {
		oid1 := "sim_poly_1_" + strconv.FormatInt(now.UnixNano(), 36)
		orderIDs = append(orderIDs, oid1)
		f1, notional1, fee1 := 0.0, 0.0, 0.0
		var shot1Err string
		if ok1 && len(asks1) > 0 {
			f1, notional1, fee1 = simWalkBuyAsks(asks1, plan1.TargetLimitPrice, plan1.SignedPoly.RequestShares, feeCoef, dsCfg.WalkLevels())
			if f1 <= 0 {
				hedgeErr = fmt.Errorf("sim_fak1_slipped_ask_%.4f_gt_limit_%.4f", asks1[0].Price, plan1.TargetLimitPrice)
				shot1Err = hedgeErr.Error()
			} else if f1+1e-6 < plan1.SignedPoly.RequestShares*0.99 {
				shot1Err = fmt.Sprintf("sim_fak1_partial_%.4f_of_%.4f", f1, plan1.SignedPoly.RequestShares)
			}
		} else {
			f1 = plan1.SignedPoly.RequestShares
			notional1 = f1 * baseAsk
			fee1 = f1 * PolyTakerFeePerShare(baseAsk, feeCoef)
		}
		avg1 := 0.0
		if f1 > 0 {
			avg1 = notional1 / f1
		}
		shots = append(shots, PolyHedgeShot{
			OrderID:       oid1,
			LimitPrice:    plan1.TargetLimitPrice,
			RequestShares: plan1.SignedPoly.RequestShares,
			FilledShares:  f1,
			AvgPrice:      avg1,
			FeeUSDC:       fee1,
			ErrMsg:        shot1Err,
		})
		totalPolyFilled += f1
		polyWeightedNotional += notional1
		totalPolyFee += fee1
		_ = tr.UpdateIntentResult(intent1.Fingerprint, oid1, dynamicsizing.IntentTerminal, f1, notional1, now)
	} else {
		if h.poly == nil || !polyAccOK {
			hedgeErr = fmt.Errorf("poly hedge credentials or client missing")
			_ = tr.UpdateIntentResult(intent1.Fingerprint, "", dynamicsizing.IntentTerminal, 0, 0, now)
		} else {
			oid1, f1, px1, err1 := h.poly.PlaceBuyFAK(ctx, polyAcc, hedgeToken, plan1.TargetLimitPrice, plan1.SignedPoly.RequestShares, pair.PolyNegRisk)
			if oid1 != "" {
				orderIDs = append(orderIDs, oid1)
			}
			fee1 := 0.0
			if f1 > 0 {
				fee1 = f1 * PolyTakerFeePerShare(px1, feeCoef)
				totalPolyFilled += f1
				polyWeightedNotional += f1 * px1
				totalPolyFee += fee1
			}
			shot1Err := errString(err1)
			if shot1Err == "" && f1 <= 0 {
				shot1Err = fmt.Sprintf("poly_fak1_zero_fill_limit_%.4f", plan1.TargetLimitPrice)
			}
			if oid1 != "" || f1 > 0 {
				shots = append(shots, PolyHedgeShot{
					OrderID:       oid1,
					LimitPrice:    plan1.TargetLimitPrice,
					RequestShares: plan1.SignedPoly.RequestShares,
					FilledShares:  f1,
					AvgPrice:      px1,
					FeeUSDC:       fee1,
					ErrMsg:        shot1Err,
				})
			}
			hedgeErr = err1
			st1 := dynamicsizing.IntentTerminal
			if errors.Is(err1, errPolyFAKUnconfirmed) {
				st1 = dynamicsizing.IntentDelayed
				shot1Uncertain = true
			} else if oid1 == "" && f1 == 0 && isAmbiguousSendErr(err1) {
				// HTTP 回包丢失/超时且无 orderID：冻结未确认覆盖，禁止自动发第二枪导致双买。
				st1 = dynamicsizing.IntentUnknown
				shot1Uncertain = true
			}
			_ = tr.UpdateIntentResult(intent1.Fingerprint, oid1, st1, f1, f1*px1, now)
		}
	}

	// 4. 若第一枪状态明确（非 delayed / unknown）且确认仍有真实净缺口，按 P0-2 第二枪止损补腿规则执行。
	if !shot1Uncertain {
		defAfter1 := tr.DeficitFor(accountKey, hedgeToken)
		if defAfter1.DispatchableDeficitShares > fill.NetShares*0.01 && defAfter1.DispatchableDeficitShares >= 0.5 {
			if simMode && simDelay > 0 {
				chaseDelay := simDelay
				if chaseDelay > time.Second {
					chaseDelay = time.Second
				}
				h.waitSimDelay(ctx, chaseDelay)
			}
			snap2, ok2 := snap1, ok1
			if getLatestPolyBook != nil {
				if latest, ok := getLatestPolyBook(hedgeToken); ok {
					snap2, ok2 = latest, true
				}
			}
			asks2 := snap2.ToDynamicBook().EffectiveAsks(dsCfg.WalkLevels())
			retryAsk := baseAsk
			if ok2 && len(asks2) > 0 {
				retryAsk = asks2[0].Price
			}
			limit2 := dynamicsizing.AlignPolyBuyPrice(math.Min(0.99, retryAsk+dsCfg.SecondLegMaxSlippage))
			req2Shares := dynamicsizing.AdjustSharesNoTruncation(limit2, defAfter1.DispatchableDeficitShares)
			signed2 := dynamicsizing.ComputePolySignedBuy(limit2, req2Shares)

			// 独立止损上限检验：计入 Poly 吃单费，确保二枪最坏亏损不超过 SecondLegMaxLossUSDC 且满足 $1 门槛。
			sxRefCost := defAfter1.DispatchableDeficitShares * fill.AvgPrice
			estFee2 := dynamicsizing.PolyWorstFixedBudgetFee(signed2.MakerAmountUSDC, retryAsk, feeCoef)
			estLoss2 := (sxRefCost + signed2.MakerAmountUSDC + estFee2) - defAfter1.DispatchableDeficitShares

			// 若二枪价格高于原绑定预留，增量超出部分须从 15% 应急缓冲申请
			reservedRefForRem := defAfter1.DispatchableDeficitShares * plan1.TargetLimitPrice
			extraChaseUSDC := math.Max(0, signed2.MakerAmountUSDC-reservedRefForRem)
			emergOK := true
			if extraChaseUSDC > 0 && emergBufFn != nil && extraChaseUSDC > emergBufFn()+1e-9 {
				emergOK = false
			}
			canChase := signed2.Valid &&
				signed2.MakerAmountUSDC >= 1.0-1e-9 &&
				emergOK &&
				(dsCfg.SecondLegMaxLossUSDC <= 0 || estLoss2 <= dsCfg.SecondLegMaxLossUSDC+1e-9)

			if canChase {
				if extraChaseUSDC > 0 && consumeEmergFn != nil {
					if consumeEmergFn(extraChaseUSDC) {
						consumedEmerg += extraChaseUSDC
					} else {
						canChase = false
					}
				}
			}

			if canChase {
				fp2 := fmt.Sprintf("h2_%s_%d_%d", fill.FillID, now.UnixNano(), h.seq.Add(1))
				intent2, _, _, err2Plan := tr.ReserveChaseIntent(
					accountKey, pair.MapKey, fill.OrderID, hedgeToken, fp2,
					limit2, now,
				)
				if err2Plan == nil && intent2 != nil {
					if simMode {
						oid2 := "sim_poly_2_" + strconv.FormatInt(now.UnixNano(), 36)
						orderIDs = append(orderIDs, oid2)
						f2, notional2, fee2 := simWalkBuyAsks(asks2, intent2.LimitPrice, intent2.RequestedShares, feeCoef, dsCfg.WalkLevels())
						avg2 := 0.0
						var shot2Err string
						if f2 > 0 {
							avg2 = notional2 / f2
							totalPolyFilled += f2
							polyWeightedNotional += notional2
							totalPolyFee += fee2
							if f2+1e-6 < intent2.RequestedShares*0.99 {
								shot2Err = fmt.Sprintf("sim_fak2_partial_%.4f_of_%.4f", f2, intent2.RequestedShares)
							}
						} else {
							shot2Err = fmt.Sprintf("sim_fak2_slipped_ask_%.4f_gt_limit_%.4f", retryAsk, intent2.LimitPrice)
						}
						shots = append(shots, PolyHedgeShot{
							OrderID:       oid2,
							LimitPrice:    intent2.LimitPrice,
							RequestShares: intent2.RequestedShares,
							FilledShares:  f2,
							AvgPrice:      avg2,
							FeeUSDC:       fee2,
							ErrMsg:        shot2Err,
						})
						_ = tr.UpdateIntentResult(intent2.Fingerprint, oid2, dynamicsizing.IntentTerminal, f2, notional2, now)
						if totalPolyFilled >= fill.NetShares*0.99 {
							hedgeErr = nil
						}
					} else if h.poly != nil && polyAccOK {
						oid2, f2, px2, err2 := h.poly.PlaceBuyFAK(ctx, polyAcc, hedgeToken, intent2.LimitPrice, intent2.RequestedShares, pair.PolyNegRisk)
						if oid2 != "" {
							orderIDs = append(orderIDs, oid2)
						}
						fee2 := 0.0
						if f2 > 0 {
							fee2 = f2 * PolyTakerFeePerShare(px2, feeCoef)
							totalPolyFilled += f2
							polyWeightedNotional += f2 * px2
							totalPolyFee += fee2
						}
						shot2Err := errString(err2)
						if shot2Err == "" && f2 <= 0 {
							shot2Err = fmt.Sprintf("poly_fak2_zero_fill_limit_%.4f", intent2.LimitPrice)
						}
						if oid2 != "" || f2 > 0 {
							shots = append(shots, PolyHedgeShot{
								OrderID:       oid2,
								LimitPrice:    intent2.LimitPrice,
								RequestShares: intent2.RequestedShares,
								FilledShares:  f2,
								AvgPrice:      px2,
								FeeUSDC:       fee2,
								ErrMsg:        shot2Err,
							})
						}
						st2 := dynamicsizing.IntentTerminal
						if errors.Is(err2, errPolyFAKUnconfirmed) {
							st2 = dynamicsizing.IntentDelayed
						} else if oid2 == "" && f2 == 0 && isAmbiguousSendErr(err2) {
							st2 = dynamicsizing.IntentUnknown
						}
						_ = tr.UpdateIntentResult(intent2.Fingerprint, oid2, st2, f2, f2*px2, now)
						if err2 != nil {
							hedgeErr = err2
						} else if totalPolyFilled >= fill.NetShares*0.99 {
							hedgeErr = nil
						}
					}
				} else if err2Plan != nil && hedgeErr == nil {
					hedgeErr = err2Plan
				}
			} else if hedgeErr == nil {
				if !emergOK {
					hedgeErr = fmt.Errorf("second_leg_emergency_buffer_insufficient_need_%.2f", extraChaseUSDC)
				} else {
					hedgeErr = fmt.Errorf("second_leg_stop_loss_capped_est_loss_%.2f_gt_%.2f", estLoss2, dsCfg.SecondLegMaxLossUSDC)
				}
			}
		}
	}

	if totalPolyFilled > 0 {
		out.PolyShares = totalPolyFilled
		out.PolyAvgPrice = polyWeightedNotional / totalPolyFilled
		out.PolyFeeUSDC = totalPolyFee
	}
	out.PolyOrderIDs = orderIDs
	out.PolyShots = shots
	if len(orderIDs) > 0 {
		out.PolyOrderID = orderIDs[len(orderIDs)-1]
	}

	matchedShares := math.Min(fill.NetShares, totalPolyFilled)
	out.TotalCostUSDC = fill.StakeUSDC + polyWeightedNotional + out.PolyFeeUSDC
	if totalPolyFilled >= fill.NetShares*0.99 {
		out.FullyHedged = true
		out.LockedPnLUSDC = matchedShares - out.TotalCostUSDC
	} else if totalPolyFilled > 0 {
		out.PartiallyHedged = true
		out.LockedPnLUSDC = matchedShares - out.TotalCostUSDC
		if hedgeErr != nil {
			out.ErrMsg = hedgeErr.Error()
		} else {
			out.ErrMsg = fmt.Sprintf("partial_hedge_%.4f_of_%.4f", totalPolyFilled, fill.NetShares)
		}
	} else {
		out.Failed = true
		if hedgeErr != nil {
			out.ErrMsg = hedgeErr.Error()
		} else {
			out.ErrMsg = "poly_hedge_zero_fill"
		}
	}

	bookAsk, bookAskSz := fill.SnapPolyAsk, fill.SnapPolyAskSz
	if hasSnap && snap.BestAsk > 0 {
		bookAsk, bookAskSz = snap.BestAsk, snap.BestAskSz
	}
	h.persistPairOrders(ctx, pair, fill, out, polySide, simMode, cfg, bookAsk, bookAskSz, now)
	return out
}
