package makerarb

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	dynamicsizing "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb/dynamic_sizing"
)

func slotKeyStr(slot quoteSlotKey) string {
	side := "NO"
	if slot.BuyYes {
		side = "YES"
	}
	return slot.MarketHash + ":" + side
}

func (e *Engine) initDynamicLocked(cfg Config) {
	ds := cfg.EffectiveDynamicSizing()
	sxW, polyW := e.effectiveWalletsLocked(cfg)
	maxMkt, maxTot := cfg.MaxMarketExposureUSDC, cfg.MaxTotalExposureUSDC
	if cfg.SimOrdersEnabled {
		// 与 config_strategy_marker 注释保持一致：max_market/total_exposure_usdc 仅实盘生效，
		// 模拟盘不限制累计已成交敞口，仅通过 sim_sx_wallet_usdc / sim_poly_wallet_usdc 实时验证多场并发原子预留。
		maxMkt, maxTot = 0, 0
	}
	e.dynLedger = dynamicsizing.NewReservationLedger(sxW, polyW, ds.SafetyRatio(), ds.RestingLeverage(), maxMkt, maxTot)
	if e.dynTracker == nil {
		tr, _ := dynamicsizing.NewHedgeTracker("")
		e.dynTracker = tr
	}
}

func (e *Engine) bindHedgerDynamic(h *Hedger) {
	if h == nil || e == nil {
		return
	}
	h.SetDynamicTracker(
		e.dynTracker,
		func() float64 {
			e.mu.Lock()
			l := e.dynLedger
			e.mu.Unlock()
			if l == nil {
				return math.MaxFloat64
			}
			return l.Snapshot().EmergencyBufferPoly
		},
		func(extra float64) bool {
			e.mu.Lock()
			l := e.dynLedger
			e.mu.Unlock()
			if l == nil {
				return true
			}
			return l.TryConsumeEmergencyPolyBuffer(extra)
		},
		func(extra float64) {
			e.mu.Lock()
			l := e.dynLedger
			e.mu.Unlock()
			if l != nil {
				l.ReleaseEmergencyPolyBuffer(extra)
			}
		},
	)
}

// SetDynamicTracker 注入持久化 HedgeTracker（实盘模式由 Runner 传入磁盘路径，模拟盘默认内存）。
func (e *Engine) SetDynamicTracker(tr *dynamicsizing.HedgeTracker) {
	if e == nil || tr == nil {
		return
	}
	e.mu.Lock()
	e.dynTracker = tr
	h := e.hedger
	e.mu.Unlock()
	e.bindHedgerDynamic(h)
}

// UpdateWalletBalances 刷新实盘双链可用钱包余额（模拟盘继续使用 SimSXWalletUSDC / SimPolyWalletUSDC）。
func (e *Engine) UpdateWalletBalances(sxWalletUSDC, polyWalletUSDC float64) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if sxWalletUSDC >= 0 {
		e.sxWalletUSDC = sxWalletUSDC
	}
	if polyWalletUSDC >= 0 {
		e.polyWalletUSD = polyWalletUSDC
	}
	e.syncDynamicLedgerConfigLocked(e.cfg)
	e.mu.Unlock()
}

// DynamicLedgerSnapshot 返回当前四态原子预留台账快照（供监控日志与单测审计）。
func (e *Engine) DynamicLedgerSnapshot() dynamicsizing.LedgerSnapshot {
	if e == nil {
		return dynamicsizing.LedgerSnapshot{}
	}
	e.mu.Lock()
	l := e.dynLedger
	e.mu.Unlock()
	if l == nil {
		return dynamicsizing.LedgerSnapshot{}
	}
	return l.Snapshot()
}

// DynamicOrderConservation 返回指定 orderID 的四项守恒状态快照（供单测审计）。
func (e *Engine) DynamicOrderConservation(orderID string) (dynamicsizing.OrderConservation, bool) {
	if e == nil {
		return dynamicsizing.OrderConservation{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	osm := e.dynOrders[strings.TrimSpace(orderID)]
	if osm == nil {
		return dynamicsizing.OrderConservation{}, false
	}
	return osm.Snapshot(), true
}

func (e *Engine) effectiveWalletsLocked(cfg Config) (sxWallet, polyWallet float64) {
	if cfg.SimOrdersEnabled {
		sxWallet = cfg.DynamicSizing.SimSXWalletUSDC
		if sxWallet <= 0 {
			sxWallet = 500
		}
		polyWallet = cfg.DynamicSizing.SimPolyWalletUSDC
		if polyWallet <= 0 {
			polyWallet = 500
		}
		return sxWallet, polyWallet
	}
	return e.sxWalletUSDC, e.polyWalletUSD
}

func (e *Engine) syncDynamicLedgerConfigLocked(cfg Config) {
	if e.dynLedger == nil {
		e.initDynamicLocked(cfg)
		return
	}
	ds := cfg.EffectiveDynamicSizing()
	sxW, polyW := e.effectiveWalletsLocked(cfg)
	maxMkt, maxTot := cfg.MaxMarketExposureUSDC, cfg.MaxTotalExposureUSDC
	if cfg.SimOrdersEnabled {
		maxMkt, maxTot = 0, 0
	}
	e.dynLedger.UpdateConfigAndWallets(sxW, polyW, ds.SafetyRatio(), ds.RestingLeverage(), maxMkt, maxTot)
}

func (e *Engine) polyFeedAliveLocked(token string, snap PolyBookSnapshot, now time.Time, cfg Config) (bool, string) {
	alive := e.polyFeedAlive[token]
	if alive.IsZero() {
		alive = snap.UpdatedAt
	}
	if alive.IsZero() {
		return false, "poly_book_not_ready"
	}
	if gap := now.Sub(alive); gap > cfg.PolyFeedDownAfter() {
		return false, fmt.Sprintf("poly_feed_down_%dms", gap.Milliseconds())
	}
	return true, "ok"
}

func (e *Engine) evalLegacySlotLocked(
	slot quoteSlotKey,
	pair QuotePair,
	active *ActiveQuote,
	isLive bool,
	now time.Time,
	cfg Config,
) (DesiredQuote, QuoteDecision) {
	routes := pair.RoutesForSide(slot.BuyYes)
	if len(routes) == 0 {
		dec := DecideQuoteAction(active, DesiredQuote{Valid: false, Reason: "no_hedge_route"}, HealthCheckResult{Healthy: false, Reason: "no_hedge_route"}, now, cfg)
		return DesiredQuote{Valid: false, Reason: "no_hedge_route"}, dec
	}
	remBudget := e.remainingBudgetLocked(pair.MapKey, cfg)
	sxBestAsk := e.sxBestAskLocked(slot.MarketHash, slot.BuyYes)
	dsCfg := cfg.EffectiveDynamicSizing()
	dsCfg.Enabled = false

	var bestDesired DesiredQuote
	var bestHealth HealthCheckResult
	hasBest := false
	firstReason := ""

	for _, route := range routes {
		if isLive && cfg.LiveMaxPolyDelaySec >= 0 && route.MaxDelaySec() > cfg.LiveMaxPolyDelaySec {
			if firstReason == "" {
				firstReason = fmt.Sprintf("live_poly_delay_%ds>%ds", route.MaxDelaySec(), cfg.LiveMaxPolyDelaySec)
			}
			continue
		}
		if len(route.Legs) == 1 {
			leg := route.Legs[0]
			snap := e.polyBooks[leg.TokenID]
			legCfg := cfg
			legCfg.PolyTakerFeeCoef = e.effectivePolyFeeCoefLocked(leg.TokenID, cfg, now)
			d := ComputeDesiredQuote(snap, isLive, remBudget, legCfg)
			d = ApplyPostOnlyGuard(d, sxBestAsk)
			if ext := CheckLiveExtremePrice(isLive, snap.BestAsk, d.Price, cfg); ext != "" {
				d.Valid = false
				d.Reason = ext
			}
			h := e.quoteHealthLocked(leg.TokenID, snap, d.Shares, now, legCfg)
			d.BoundRoute = route
			if firstReason == "" {
				if !h.Healthy {
					firstReason = h.Reason
				} else if !d.Valid {
					firstReason = d.Reason
				}
			}
			if h.Healthy && d.Valid && (!hasBest || betterDesiredQuote(d, bestDesired)) {
				bestDesired, bestHealth, hasBest = d, h, true
			}
		} else if len(route.Legs) == 2 {
			snap0 := e.polyBooks[route.Legs[0].TokenID]
			snap1 := e.polyBooks[route.Legs[1].TokenID]
			ok0, r0 := e.polyFeedAliveLocked(route.Legs[0].TokenID, snap0, now, cfg)
			ok1, r1 := e.polyFeedAliveLocked(route.Legs[1].TokenID, snap1, now, cfg)
			if !ok0 || !ok1 {
				if firstReason == "" {
					if !ok0 {
						firstReason = r0
					} else {
						firstReason = r1
					}
				}
				continue
			}
			fees := [2]float64{
				e.effectivePolyFeeCoefLocked(route.Legs[0].TokenID, cfg, now),
				e.effectivePolyFeeCoefLocked(route.Legs[1].TokenID, cfg, now),
			}
			d, h := EvaluateTwoLegPolyRoute(route, [2]PolyBookSnapshot{snap0, snap1}, fees, isLive, sxBestAsk, math.MaxFloat64, math.MaxFloat64, remBudget, remBudget, now, cfg, dsCfg)
			if h.Healthy && d.Valid && (!hasBest || betterDesiredQuote(d, bestDesired)) {
				bestDesired, bestHealth, hasBest = d, h, true
			} else if firstReason == "" {
				if !h.Healthy {
					firstReason = h.Reason
				} else {
					firstReason = d.Reason
				}
			}
		}
	}

	if !hasBest {
		if firstReason == "" {
			firstReason = "no_valid_route"
		}
		bestDesired = DesiredQuote{Valid: false, Reason: firstReason}
		bestHealth = HealthCheckResult{Healthy: false, Reason: firstReason}
	}
	decision := DecideQuoteAction(active, bestDesired, bestHealth, now, cfg)
	return bestDesired, decision
}

func betterDesiredQuote(a, b DesiredQuote) bool {
	if a.Valid != b.Valid {
		return a.Valid
	}
	if !a.Valid {
		return false
	}
	if math.Abs(a.Price-b.Price) > 1e-6 {
		return a.Price > b.Price
	}
	// 同挂价时优先单 Poly 腿路线（更低执行滑点与对冲风险）
	if len(a.BoundRoute.Legs) != len(b.BoundRoute.Legs) {
		return len(a.BoundRoute.Legs) < len(b.BoundRoute.Legs)
	}
	return a.ExpectedEdge > b.ExpectedEdge
}

func (e *Engine) evalDynamicSlotLocked(
	slot quoteSlotKey,
	pair QuotePair,
	active *ActiveQuote,
	hedgeToken string,
	snap PolyBookSnapshot,
	isLive bool,
	now time.Time,
	cfg Config,
) (DesiredQuote, QuoteDecision) {
	dsCfg := cfg.EffectiveDynamicSizing()
	e.syncDynamicLedgerConfigLocked(cfg)

	slotID := slotKeyStr(slot)
	sxBestAsk := e.sxBestAskLocked(slot.MarketHash, slot.BuyYes)
	entryCtx := e.dynLedger.HardCapContextForSlot(slotID, pair.MapKey, isLive, sxBestAsk, active != nil)

	routes := pair.RoutesForSide(slot.BuyYes)
	if len(routes) == 0 {
		dec := QuoteDecision{Action: ActionNoop, Reason: "no_hedge_route"}
		if active != nil {
			dec = QuoteDecision{Action: ActionCancel, Urgent: true, Reason: "no_hedge_route"}
		}
		return DesiredQuote{Valid: false, Reason: "no_hedge_route"}, dec
	}

	var activeView *dynamicsizing.ActiveQuoteView
	if active != nil {
		activeView = &dynamicsizing.ActiveQuoteView{
			Price:            active.Price,
			Shares:           active.Shares,
			StakeUSDC:        active.StakeUSDC,
			PolyMaxSignPrice: active.PolyMaxSignPrice,
			PlacedAt:         active.PlacedAt,
			LastRepricedAt:   active.LastRepricedAt,
		}
	}

	evalOneLeg := func(route HedgeRoute) (DesiredQuote, QuoteDecision, bool) {
		leg := route.Legs[0]
		if e.haltedTokens[leg.TokenID] {
			dec := QuoteDecision{Action: ActionNoop, Reason: "direction_halted_for_escalation"}
			if active != nil {
				dec = QuoteDecision{Action: ActionCancel, Urgent: true, Reason: "direction_halted_for_escalation"}
			}
			return DesiredQuote{Valid: false, Reason: "direction_halted_for_escalation"}, dec, false
		}
		if isLive && cfg.LiveMaxPolyDelaySec >= 0 && leg.DelaySec > cfg.LiveMaxPolyDelaySec {
			reason := fmt.Sprintf("live_poly_delay_%ds>%ds", leg.DelaySec, cfg.LiveMaxPolyDelaySec)
			dec := QuoteDecision{Action: ActionNoop, Reason: reason}
			if active != nil {
				dec = QuoteDecision{Action: ActionCancel, Urgent: true, Reason: reason}
			}
			return DesiredQuote{Valid: false, Reason: reason}, dec, false
		}
		legSnap := e.polyBooks[leg.TokenID]
		dynSnap := legSnap.ToDynamicBook()
		feedOK, feedReason := e.polyFeedAliveLocked(leg.TokenID, legSnap, now, cfg)
		feeCoef := e.effectivePolyFeeCoefLocked(leg.TokenID, cfg, now)
		legDsCfg := dsCfg
		legDsCfg.PolyTakerFeeCoef = feeCoef

		boundDesired, _ := dynamicsizing.SelectDesiredQuote(dynSnap, entryCtx, legDsCfg)
		if ext := CheckLiveExtremePrice(isLive, legSnap.BestAsk, boundDesired.SXPrice, cfg); ext != "" {
			boundDesired.Valid = false
			boundDesired.Reason = ext
		}
		dec := dynamicsizing.DecideQuoteAction(activeView, boundDesired, dynSnap, entryCtx, feedOK, feedReason, now, legDsCfg)

		desired := DesiredQuote{
			Valid:                 boundDesired.Valid,
			Price:                 boundDesired.SXPrice,
			Shares:                boundDesired.SXShares,
			StakeUSDC:             boundDesired.SXStakeUSDC,
			PolyAsk:               boundDesired.PolyRefAsk,
			PolyEffCost:           boundDesired.PolyMaxSignPrice + PolyTakerFeePerShare(boundDesired.PolyMaxSignPrice, feeCoef),
			ExpectedEdge:          boundDesired.WorstUnitProfit,
			Reason:                boundDesired.Reason,
			PolyMaxSignPrice:      boundDesired.PolyMaxSignPrice,
			PolyMaxSignPrices:     []float64{boundDesired.PolyMaxSignPrice},
			BoundWalkWorstAsk:     boundDesired.PolyWalkWorstAsk,
			BoundWorstMakerAmount: boundDesired.SignedPoly.MakerAmountUSDC,
			BucketShares:          boundDesired.BucketShares,
			UsedMultiLevel:        boundDesired.UsedMultiLevel,
			PostOnlyClamped:       boundDesired.PostOnlyClamped,
			BoundRoute:            route,
		}
		qDec := QuoteDecision{
			Action: QuoteAction(dec.Action),
			Urgent: dec.Urgent,
			Reason: dec.Reason,
		}
		return desired, qDec, desired.Valid && feedOK
	}

	// 单路径快路径：完全保留原 dynamic_sizing 8 级优先级迟滞状态机行为
	if len(routes) == 1 && len(routes[0].Legs) == 1 {
		d, qDec, _ := evalOneLeg(routes[0])
		return d, qDec
	}

	// 多路径择优（如足球 1X2 2 腿 vs 3 腿合成、或 1X2↔±0.5 让分 2 腿 vs 3 腿合成）
	var bestDesired DesiredQuote
	var bestDecision QuoteDecision
	hasBest := false
	var fallbackDesired DesiredQuote
	var fallbackDecision QuoteDecision
	hasFallback := false

	for _, route := range routes {
		if len(route.Legs) == 1 {
			d, qDec, usable := evalOneLeg(route)
			if !hasFallback {
				fallbackDesired, fallbackDecision, hasFallback = d, qDec, true
			}
			if usable && (!hasBest || betterDesiredQuote(d, bestDesired)) {
				bestDesired, bestDecision, hasBest = d, qDec, true
			}
		} else if len(route.Legs) == 2 {
			if e.haltedTokens[route.Legs[0].TokenID] || e.haltedTokens[route.Legs[1].TokenID] {
				continue
			}
			if isLive && cfg.LiveMaxPolyDelaySec >= 0 && route.MaxDelaySec() > cfg.LiveMaxPolyDelaySec {
				continue
			}
			snap0 := e.polyBooks[route.Legs[0].TokenID]
			snap1 := e.polyBooks[route.Legs[1].TokenID]
			ok0, r0 := e.polyFeedAliveLocked(route.Legs[0].TokenID, snap0, now, cfg)
			ok1, r1 := e.polyFeedAliveLocked(route.Legs[1].TokenID, snap1, now, cfg)
			if !ok0 || !ok1 {
				if !hasFallback {
					reason := r0
					if ok0 {
						reason = r1
					}
					dec := QuoteDecision{Action: ActionNoop, Reason: reason}
					if active != nil {
						dec = QuoteDecision{Action: ActionCancel, Urgent: true, Reason: reason}
					}
					fallbackDesired, fallbackDecision, hasFallback = DesiredQuote{Valid: false, Reason: reason}, dec, true
				}
				continue
			}
			fees := [2]float64{
				e.effectivePolyFeeCoefLocked(route.Legs[0].TokenID, cfg, now),
				e.effectivePolyFeeCoefLocked(route.Legs[1].TokenID, cfg, now),
			}
			sxAvail := dynamicsizing.ComputeFreeCash(entryCtx.SXWalletUSDC, entryCtx.SXReservedUSDC, dsCfg.SafetyRatio())
			polyAvail := dynamicsizing.ComputeFreeCash(entryCtx.PolyWalletUSDC, entryCtx.PolyReservedUSDC, dsCfg.SafetyRatio())
			d, h := EvaluateTwoLegPolyRoute(
				route,
				[2]PolyBookSnapshot{snap0, snap1},
				fees,
				isLive,
				sxBestAsk,
				sxAvail,
				polyAvail,
				entryCtx.RemainingBudgetUSDC,
				entryCtx.RemainingBudgetUSDC,
				now,
				cfg,
				dsCfg,
			)
			qDec := DecideQuoteAction(active, d, h, now, cfg)
			if !hasFallback {
				fallbackDesired, fallbackDecision, hasFallback = d, qDec, true
			}
			if h.Healthy && d.Valid && (!hasBest || betterDesiredQuote(d, bestDesired)) {
				bestDesired, bestDecision, hasBest = d, qDec, true
			}
		}
	}

	if hasBest {
		// 若当前活跃单绑定的是不同路线，且新路线挂价优势明显（或原路线已失效），允许安全切换
		if active != nil && active.BoundRoute.StrategyType != "" && active.BoundRoute.StrategyType != bestDesired.BoundRoute.StrategyType {
			if bestDecision.Action == ActionNoop && bestDesired.Price > active.Price+math.Max(cfg.MinRepriceTick, cfg.SxOddsStep)-1e-9 {
				lastTouch := active.LastRepricedAt
				if lastTouch.IsZero() {
					lastTouch = active.PlacedAt
				}
				if now.Sub(lastTouch) >= cfg.SafeRepriceCooldown() {
					bestDecision = QuoteDecision{Action: ActionReplace, Urgent: false, Reason: "switch_better_arb_route"}
				}
			}
		}
		return bestDesired, bestDecision
	}
	if hasFallback {
		return fallbackDesired, fallbackDecision
	}
	dec := QuoteDecision{Action: ActionNoop, Reason: "no_valid_route"}
	if active != nil {
		dec = QuoteDecision{Action: ActionCancel, Urgent: true, Reason: "no_valid_route"}
	}
	return DesiredQuote{Valid: false, Reason: "no_valid_route"}, dec
}

func (e *Engine) dynOnOrderPlacedLocked(slotID string, q *ActiveQuote, pair QuotePair) {
	if q == nil || q.OrderID == "" {
		return
	}
	if e.dynLedger != nil {
		e.dynLedger.PromotePlaceToResting(slotID, q.OrderID)
	}
	initStake := q.InitialStakeUSDC
	if initStake <= 0 {
		initStake = q.StakeUSDC
	}
	e.dynOrders[q.OrderID] = dynamicsizing.NewOrderStateMachine(q.OrderID, q.Price, e.cfg.SxMakerFeeRate, initStake)
	if e.dynTracker != nil && q.PolyMaxSignPrice > 0 {
		tok, _ := pair.HedgeTokenForSide(q.BuyYes)
		_ = e.dynTracker.SaveBoundOrderMeta(dynamicsizing.BoundOrderJournal{
			SXOrderID:             q.OrderID,
			MapKey:                pair.MapKey,
			PolyTokenID:           tok,
			SXPrice:               q.Price,
			PolyMaxSignPrice:      q.PolyMaxSignPrice,
			BoundWalkWorstAsk:     q.BoundWalkWorstAsk,
			BoundWorstMakerAmount: q.BoundWorstMakerAmount,
			UpdatedAt:             q.PlacedAt,
		})
	}
}

func (e *Engine) dynMarkCancelInFlightLocked(orderID string) {
	if e.dynLedger != nil && orderID != "" {
		e.dynLedger.MarkCancelInFlight(orderID)
	}
}

// dynRestoreQuoteLocked 实盘撤单失败将挂单放回本地时，把台账状态按守恒机恢复为 Resting（避免撤单失败后被自锁）。
func (e *Engine) dynRestoreQuoteLocked(orderID string) {
	if orderID == "" || e.dynLedger == nil {
		return
	}
	if osm := e.dynOrders[orderID]; osm != nil {
		e.dynLedger.SyncOrderConservation(orderID, osm.Snapshot(), 0)
	}
}

func (e *Engine) dynOnCancelConfirmedLocked(orderID string, simMode bool) {
	if orderID == "" {
		return
	}
	osm := e.dynOrders[orderID]
	if osm == nil {
		return
	}
	// 模拟盘撤单确认时，所有模拟成交均已同步登记，故可直接确认余量已撤；
	// 实盘撤单确认时若无未核实成交（或后续由对账补齐），先将当前已确认成交之外余量归入 confirmedCancelled（sim）或 vanished（live 待核）。
	var c dynamicsizing.OrderConservation
	if simMode {
		c = osm.OnCancelConfirmed(osm.ConfirmedFilledStake)
	} else {
		// 实盘撤单回执确认后，若订单从未收到过 drop-without-fill（vanished==0），直接释放；否则保留 vanished 待对账！
		prev := osm.Snapshot()
		if prev.VanishedStakeUSDC <= 1e-6 {
			c = osm.OnCancelConfirmed(prev.ConfirmedFilledStakeUSDC)
		} else {
			c = osm.OnCancelConfirmed(-1)
		}
	}
	if e.dynLedger != nil {
		e.dynLedger.SyncOrderConservation(orderID, c, 0)
	}
}

func (e *Engine) dynOnOrderUpdateLocked(orderID string, remainingUSDC float64) {
	osm := e.dynOrders[orderID]
	if osm == nil {
		// 回退兼容
		if slot, ok := e.orderIDToSlot[orderID]; ok {
			if cur := e.activeQuotes[slot]; cur != nil && cur.OrderID == orderID {
				cur.StakeUSDC = remainingUSDC
				if cur.Price > 0 && cur.Price < 1 {
					cur.Shares = stakeToExpectedNetShares(remainingUSDC, cur.Price, e.cfg.SxMakerFeeRate)
				}
			}
		}
		return
	}
	c := osm.OnOrderUpdate(remainingUSDC)
	if slot, ok := e.orderIDToSlot[orderID]; ok {
		if cur := e.activeQuotes[slot]; cur != nil && cur.OrderID == orderID {
			cur.StakeUSDC = c.RestingStakeUSDC
			cur.Shares = c.RestingShares()
		}
	}
	if e.dynLedger != nil {
		e.dynLedger.SyncOrderConservation(orderID, c, 0)
	}
}

func (e *Engine) dynOnFillStartLocked(ev SXFillEvent) {
	osm := e.dynOrders[ev.OrderID]
	if osm == nil {
		return
	}
	applied, c := osm.OnFill(ev.FillID, ev.StakeUSDC, ev.NetShares)
	if !applied {
		return
	}
	if slot, ok := e.orderIDToSlot[ev.OrderID]; ok {
		if cur := e.activeQuotes[slot]; cur != nil && cur.OrderID == ev.OrderID {
			cur.StakeUSDC = c.RestingStakeUSDC
			cur.Shares = c.RestingShares()
		}
	}
	if e.dynLedger != nil {
		e.dynLedger.SyncOrderConservation(ev.OrderID, c, ev.StakeUSDC)
	}
}

func (e *Engine) dynOnHedgeSettledLocked(orderID, mapKey string, sxStakeUSDC, combinedCostUSDC float64, out HedgeOutcome) {
	if e.dynLedger == nil {
		return
	}
	// 模拟盘不累计已成交敞口（仅释放 PendingHedge 回到虚拟钱包），避免长时间跑模拟盘被累计敞口卡死。
	settledExp := combinedCostUSDC
	if out.SimOrder {
		settledExp = 0
	}
	// 若对冲成功（或已确认终态），释放本笔对应的 PendingHedge 并转入已成交敞口；
	// 若为受控碎单池或高裸露停挂分支，保留风险占用不提前释放。
	if out.FullyHedged {
		e.dynLedger.RecordSettledHedge(orderID, mapKey, sxStakeUSDC, settledExp)
	} else if out.PartiallyHedged && !out.DustPooled && out.SXShares > 0 {
		hedgedRatio := math.Min(1.0, out.PolyShares/out.SXShares)
		e.dynLedger.RecordSettledHedge(orderID, mapKey, sxStakeUSDC*hedgedRatio, settledExp)
	}
}

// EngineDiagnostics 周期性对账诊断快照（仅在 reconcileOnce 定时读取，零热路径开销）。
type EngineDiagnostics struct {
	TotalSlots       int
	LivePairs        int
	ActivePre        int
	ActiveLive       int
	ClampedQuotes    int
	MultiLevelQuotes int
	KnownSXAskQuotes int
	MinSXAskGap      float64 // 活跃挂单距离 SX 卖一的最小价差（无已知 SX 卖一时为 -1）
	BucketDist       string  // 如 "6:10,15:8,25:5"
	StrategyDist     string  // 如 "BINARY_YES_NO=12,HANDICAP_HALF_YES_NO=6"
	UnquotedReasons  string  // 如 "sx_cash_low=45,poly_spread_wide=12"
}

// DiagnosticSnapshot 汇总当前所有监控槽位的挂单分布、距 SX 卖一最小差距与未挂单原因分布。
func (e *Engine) DiagnosticSnapshot(now time.Time) EngineDiagnostics {
	diag := EngineDiagnostics{MinSXAskGap: -1}
	if e == nil {
		return diag
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	diag.TotalSlots = len(e.pairsByHash) * 2
	bucketCounts := make(map[int]int)
	stratCounts := make(map[string]int)
	reasonCounts := make(map[string]int)

	for h, pair := range e.pairsByHash {
		isLive := pair.IsLive(now)
		if isLive {
			diag.LivePairs++
		}
		for _, buyYes := range []bool{true, false} {
			slot := quoteSlotKey{MarketHash: h, BuyYes: buyYes}
			if q := e.activeQuotes[slot]; q != nil {
				if isLive {
					diag.ActiveLive++
				} else {
					diag.ActivePre++
				}
				if q.PostOnlyClamped {
					diag.ClampedQuotes++
				}
				if q.UsedMultiLevel {
					diag.MultiLevelQuotes++
				}
				stName := q.BoundRoute.StrategyType
				if stName == "" {
					stName = pair.EffectiveStrategyType()
				}
				stratCounts[stName]++
				bKey := int(math.Round(q.BucketShares))
				if bKey <= 0 {
					bKey = int(math.Round(q.Shares))
				}
				bucketCounts[bKey]++
				if sxAsk := e.sxBestAskLocked(h, buyYes); sxAsk > 0 && sxAsk < 1 {
					diag.KnownSXAskQuotes++
					gap := sxAsk - q.Price
					if diag.MinSXAskGap < 0 || gap < diag.MinSXAskGap {
						diag.MinSXAskGap = gap
					}
				}
			} else {
				reason := strings.TrimSpace(e.lastSlotReason[slot])
				if reason == "" {
					reason = "no_poly_tick"
				}
				reasonCounts[reason]++
			}
		}
	}

	if diag.MinSXAskGap >= 0 {
		diag.MinSXAskGap = math.Round(diag.MinSXAskGap*1e4) / 1e4
	}
	if len(bucketCounts) > 0 {
		keys := make([]int, 0, len(bucketCounts))
		for k := range bucketCounts {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, strconv.Itoa(k)+":"+strconv.Itoa(bucketCounts[k]))
		}
		diag.BucketDist = strings.Join(parts, ",")
	}
	if len(stratCounts) > 0 {
		keys := make([]string, 0, len(stratCounts))
		for k := range stratCounts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+strconv.Itoa(stratCounts[k]))
		}
		diag.StrategyDist = strings.Join(parts, ",")
	}
	if len(reasonCounts) > 0 {
		type rc struct {
			reason string
			count  int
		}
		items := make([]rc, 0, len(reasonCounts))
		for r, c := range reasonCounts {
			items = append(items, rc{reason: r, count: c})
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].count != items[j].count {
				return items[i].count > items[j].count
			}
			return items[i].reason < items[j].reason
		})
		if len(items) > 6 {
			items = items[:6]
		}
		parts := make([]string, 0, len(items))
		for _, it := range items {
			parts = append(parts, it.reason+"="+strconv.Itoa(it.count))
		}
		diag.UnquotedReasons = strings.Join(parts, ",")
	}
	return diag
}
