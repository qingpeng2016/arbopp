package makerarb

import (
	"fmt"
	"math"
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
	dynSnap := snap.ToDynamicBook()
	feedOK, feedReason := e.polyFeedAliveLocked(hedgeToken, snap, now, cfg)

	// 计算新单/替换单上下文（若当前已有旧单，替换会先撤旧单再挂新单，因此排除自身旧单占用）
	entryCtx := e.dynLedger.HardCapContextForSlot(slotID, pair.MapKey, isLive, sxBestAsk, active != nil)
	boundDesired, _ := dynamicsizing.SelectDesiredQuote(dynSnap, entryCtx, dsCfg)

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
	dec := dynamicsizing.DecideQuoteAction(activeView, boundDesired, dynSnap, entryCtx, feedOK, feedReason, now, dsCfg)

	desired := DesiredQuote{
		Valid:                 boundDesired.Valid,
		Price:                 boundDesired.SXPrice,
		Shares:                boundDesired.SXShares,
		StakeUSDC:             boundDesired.SXStakeUSDC,
		PolyAsk:               boundDesired.PolyRefAsk,
		PolyEffCost:           boundDesired.PolyMaxSignPrice + PolyTakerFeePerShare(boundDesired.PolyMaxSignPrice, cfg.PolyTakerFeeCoef),
		ExpectedEdge:          boundDesired.WorstUnitProfit,
		Reason:                boundDesired.Reason,
		PolyMaxSignPrice:      boundDesired.PolyMaxSignPrice,
		BoundWalkWorstAsk:     boundDesired.PolyWalkWorstAsk,
		BoundWorstMakerAmount: boundDesired.SignedPoly.MakerAmountUSDC,
		BucketShares:          boundDesired.BucketShares,
		UsedMultiLevel:        boundDesired.UsedMultiLevel,
	}
	return desired, QuoteDecision{
		Action: QuoteAction(dec.Action),
		Urgent: dec.Urgent,
		Reason: dec.Reason,
	}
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
