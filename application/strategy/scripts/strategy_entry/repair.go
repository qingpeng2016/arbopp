package strategyentry

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/orderfillsync"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

// Only fresh, locally executed pairs enter here. Never replay historical exposure
// from the periodic fill sync: an operator may already have closed it.
const repairWindow = 25 * time.Second

// Data API sizes are rounded (observed 4 d.p.). Sell size is truncated to 0.01,
// so a 0.01 share tolerance still rejects unrelated inventory.
const repairPosTol = 0.01

type repairLimits struct {
	lossUSD, slip, notionalUSD float64
}

func (l repairLimits) enabled() bool {
	return l.lossUSD > 0 && l.lossUSD < l.notionalUSD && l.slip > 0 && l.slip < 1 && !math.IsInf(l.notionalUSD, 0)
}

type repairPlan struct {
	qty, price, signedPrice, loss float64
}

func number(s string) float64 {
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return -1
	}
	return n
}

// Sweep only to the marginal level required, never to the configured loss cap.
// Worst-case estimate assumes the requested size executes; an unfilled residual
// remains exposed and must not be reported as a guaranteed stop loss.
func planRepair(b *httpentity.OrderBookResponse, buy bool, shares, cost, reference, feeBPS float64, l repairLimits) (repairPlan, error) {
	if b == nil || !l.enabled() || !(shares > 0) || math.IsInf(shares, 0) {
		return repairPlan{}, fmt.Errorf("补救参数无效")
	}
	p := repairPlan{qty: decimal.NewFromFloat(shares).Truncate(2).InexactFloat64()}
	tick, minimum := number(b.TickSize), number(b.MinOrderSize)
	if !(p.qty > 0 && minimum > 0 && p.qty >= minimum && tick >= 0.0001 && tick < 1 &&
		cost > 0 && cost < shares && reference > 0 && reference < 1 && feeBPS >= 0 && feeBPS < 10000) {
		return p, fmt.Errorf("份额不足或价格、费率无效")
	}
	levels := b.Bids
	if buy {
		levels = b.Asks
	}
	type level struct{ px, size float64 }
	depth := make([]level, 0, len(levels))
	for _, row := range levels {
		px, size := number(row.Price), number(row.Size)
		if px > 0 && px < 1 && size > 0 && math.Abs(px/tick-math.Round(px/tick)) < 1e-7 {
			depth = append(depth, level{px, size})
		}
	}
	sort.Slice(depth, func(i, j int) bool {
		if buy {
			return depth[i].px < depth[j].px
		}
		return depth[i].px > depth[j].px
	})
	var available float64
	for _, row := range depth {
		available += row.size
		if available >= p.qty {
			p.price = row.px
			break
		}
	}
	if p.price == 0 {
		return p, fmt.Errorf("盘口深度不足")
	}
	// Both signer paths use these same integer amounts. Check the actual ratio,
	// including the rounding necessary to reach the last ask.
	_, micro, err := httpentity.ProtectedAmounts(strconv.FormatFloat(p.qty, 'f', 2, 64), strconv.FormatFloat(p.price, 'f', 4, 64), buy)
	if err != nil {
		return p, err
	}
	notional := decimal.NewFromBigInt(micro, -6).InexactFloat64()
	p.signedPrice = notional / p.qty
	rate := feeBPS / 10000
	slip := reference - p.signedPrice
	p.loss = cost*(1+rate) - notional*(1-rate) + 0.01
	if buy {
		slip = p.signedPrice - reference
		p.loss = cost + notional*(1+rate) - p.qty + 0.01
	}
	if notional > l.notionalUSD || (buy && notional < 1) || slip > l.slip+1e-10 ||
		p.loss > l.lossUSD || p.loss >= cost {
		return p, fmt.Errorf("超出金额、滑点或亏损限制：限价 %.4f，预计损失 %.4f USD", p.price, p.loss)
	}
	return p, nil
}

func repairLegs(rows []*entity.ArbBinaryOrder, now time.Time) (fb, poly *entity.ArbBinaryOrder) {
	if len(rows) != 2 {
		return nil, nil
	}
	for _, o := range rows {
		if o == nil || o.ID == 0 || o.IsSim != 0 || o.BacktestTaskID != 0 || o.OrderTrigger != entity.OrderTriggerLocal ||
			o.StrategyMode != entity.StrategyModeWSTaker || o.StrategyType != "BINARY_YES_NO" || o.Action != "BUY" ||
			o.ArbOppNo == "" || o.MapKey == "" || o.PlatformOrderID == "" || now.Before(o.SentAt) || now.Sub(o.SentAt) >= repairWindow {
			return nil, nil
		}
		switch o.Platform {
		case "FB":
			fb = o
		case "POLYMARKET":
			poly = o
		}
	}
	if fb == nil || poly == nil || fb.ArbOppNo != poly.ArbOppNo || fb.MapKey != poly.MapKey || fb.SideNo == poly.SideNo ||
		poly.TokenID == "" || (fb.TradeQty.IsPositive() && poly.TradeQty.IsPositive()) ||
		(fb.Status != "PENDING" && poly.Status != "PENDING" && fb.TradeQty.IsZero() && poly.TradeQty.IsZero()) {
		return nil, nil
	}
	return fb, poly
}

func (e *Entry) repairPair(rows []*entity.ArbBinaryOrder) {
	limits := e.Params().repair
	if !limits.enabled() || e.Params().SimOrdersEnabled || e.poly == nil || e.orderRepo == nil {
		return
	}
	fb, poly := repairLegs(rows, time.Now())
	if fb == nil {
		return
	}
	alert := func(msg string) {
		_ = notification.GetGlobalNotificationManager().SendErrorAlert(context.Background(), "单边补救："+msg, map[string]string{
			"map_key": fb.MapKey, "arb_opp_no": fb.ArbOppNo, "原单": fb.PlatformOrderID + " / " + poly.PlatformOrderID,
			"提示": "本场保持暂停；核对实际净仓，不自动追单",
		})
		_ = orderfillsync.SendRepairResultAlert(context.Background(), orderfillsync.RepairNotify{
			MapKey: fb.MapKey, ArbOppNo: fb.ArbOppNo, Status: "未完成", Reason: msg,
		})
	}
	session, c := e.FBUserSession(), e.credsNow()
	if !session.Ready() || !c.polyOK {
		trace := e.newRepairAudit(fb, poly)
		trace.step("failed", map[string]any{"reason": "凭据不可用"})
		trace.finish()
		alert("凭据不可用")
		return
	}
	cred := broker.PolyCreds{Account: c.poly, OK: true}
	e.runRepair(fb, poly, limits, session, cred, alert)
}

func (e *Entry) runRepair(fb, poly *entity.ArbBinaryOrder, limits repairLimits, session FBUserSession, cred broker.PolyCreds, alert func(string)) {
	audit := e.newRepairAudit(fb, poly)
	defer audit.finish()
	report := alert
	alert = func(reason string) {
		audit.step("failed", map[string]any{"reason": reason})
		report(reason)
	}
	audit.step("confirm_original_orders", nil)
	ctx, cancel := context.WithDeadline(context.Background(), fb.SentAt.Add(repairWindow))
	defer cancel()
	var b *httpentity.OrderBookResponse
	var trades *httpentity.GetTradesResp
	var fee string
	var version string
	var protocolErr error
	var bookErr, feeErr, tradeErr error
	loadSnapshot := func() {
		qctx, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		var wg sync.WaitGroup
		wg.Go(func() { b, bookErr = e.poly.GetOrderBook(qctx, httpentity.GetOrderBookRequest{TokenID: poly.TokenID}) })
		wg.Go(func() { fee, feeErr = e.poly.GetPolymarketFeeRate(qctx, poly.TokenID, cred.Account) })
		wg.Go(func() {
			trades, tradeErr = e.poly.GetTrades(qctx, httpentity.GetTradesReq{TokenID: poly.TokenID, Limit: 100}, cred.Account)
		})
		wg.Wait()
	}
	// Both acknowledgements terminal: overlap quote/trade reads with verification.
	// A pending leg instead needs a fresh snapshot AFTER the delay.
	prefetch := fb.Status != "PENDING" && poly.Status != "PENDING"
	// Re-read primary sources. A stale PENDING row alone never authorizes an
	// order. A late FB rejection should not wait for the next cron cycle.
	var hit broker.FBOrderHit
	var original *httpentity.GetOrderResp
	for {
		var wg sync.WaitGroup
		var found bool
		if prefetch {
			wg.Go(loadSnapshot)
		}
		wg.Go(func() {
			hit, found = broker.LookupFBOrder(ctx, session.APIBase, session.Token, fb.PlatformOrderID, false)
		})
		wg.Go(func() {
			var err error
			original, err = e.poly.GetOrderById(ctx, httpentity.GetOrderReq{OrderID: poly.PlatformOrderID}, cred.Account)
			if err != nil {
				original = nil
			} else if original != nil && original.Order.Market != "" && original.Order.AssetID == poly.TokenID && version == "" {
				version, protocolErr = e.poly.MarketProtocol(ctx, original.Order.Market)
			}
		})
		wg.Wait()
		if found && original != nil {
			matched, dead := broker.PolyOrderTerminal(string(original.Order.Status))
			if dead || (matched && number(original.Order.SizeMatched) > 0) {
				break
			}
		}
		prefetch = false
		select {
		case <-ctx.Done():
			alert("原单无法确认，未操作")
			return
		case <-time.After(400 * time.Millisecond):
		}
	}
	o := original.Order
	fill := number(o.SizeMatched)
	buy := hit.Status == 4 || hit.Status == 5
	audit.step("original_orders_confirmed", map[string]any{
		"fb_status": hit.Status, "fb_odds": hit.Odds, "fb_stake_cny": hit.Stake,
		"poly_status": string(o.Status), "poly_fill": fill,
	})
	if o.ID != poly.PlatformOrderID || o.AssetID != poly.TokenID || !strings.EqualFold(o.Side, "BUY") || fill < 0 ||
		(fill == 0 && (poly.TradeQty.IsPositive() || len(o.AssociateTrades) > 0)) || (!buy && fb.TradeQty.IsPositive()) {
		alert("原单回报冲突，未操作")
		return
	}
	if buy == (fill > 0) {
		audit.step("no_single_leg", nil)
		return
	}
	if protocolErr != nil || (version != "v1" && version != "v2") {
		alert("无法确认签名协议，未操作")
		return
	}
	shares, reference := fill, number(o.Price)
	cost := shares * reference
	filled, empty := poly, fb
	if buy {
		if hit.Status != 4 || hit.Odds <= 1 || hit.Stake <= 0 || !strings.EqualFold(string(o.Status), "canceled") && !strings.EqualFold(string(o.Status), "cancelled") {
			alert("非有效在场注单或 Poly 未明确撤单")
			return
		}
		filled, empty = fb, poly
		cost = broker.FBUSDSharesFromCNYPayout(hit.Stake)
		shares = broker.FBUSDSharesFromCNYPayout(hit.Stake * hit.Odds)
		reference = poly.Price.InexactFloat64()
	}
	if !prefetch {
		loadSnapshot()
	}
	// A matched order may not have delivered sellable tokens yet. Read again,
	// never retry a POST: an early sale can otherwise consume unrelated inventory.
	if !buy {
		audit.step("wait_delivery", nil)
		waited := false
		for tradeErr != nil || trades == nil || !deliveryKnown(trades.Trades, o.ID) {
			waited = true
			select {
			case <-ctx.Done():
				alert("未确认交割，未卖出")
				return
			case <-time.After(500 * time.Millisecond):
			}
			trades, tradeErr = e.poly.GetTrades(ctx, httpentity.GetTradesReq{TokenID: poly.TokenID, Limit: 100}, cred.Account)
			if tradeErr == nil && trades != nil && deliveryKnown(trades.Trades, o.ID) {
				b, bookErr = e.poly.GetOrderBook(ctx, httpentity.GetOrderBookRequest{TokenID: poly.TokenID})
			}
		}
		if waited {
			latest, ok := broker.LookupFBOrder(ctx, session.APIBase, session.Token, fb.PlatformOrderID, false)
			if !ok || (latest.Status != 2 && latest.Status != 3) {
				alert("等待交割后 FB 拒单状态无法确认")
				return
			}
		}
	}
	if bookErr != nil || feeErr != nil || b == nil || b.AssetID != poly.TokenID || b.Market == "" || b.Market != o.Market {
		alert("盘口或费率不可用")
		return
	}
	if tradeErr != nil || trades == nil {
		alert("无法核实原单成交明细")
		return
	}
	var traded, paid float64
	for _, tr := range trades.Trades {
		if !strings.EqualFold(tr.TakerOrderID, o.ID) {
			continue
		}
		q, px := number(tr.Size), number(tr.Price)
		if buy || tr.AssetID != poly.TokenID || q <= 0 || px <= 0 || px >= 1 ||
			(!strings.EqualFold(tr.Status, "MINED") && !strings.EqualFold(tr.Status, "CONFIRMED")) {
			alert("原单成交明细冲突，未操作")
			return
		}
		traded += q
		paid += q * px
	}
	if !buy {
		if math.Abs(traded-fill) > 1e-6 || traded <= 0 {
			alert("原单成交量尚未核准，未卖出")
			return
		}
		cost, reference = paid, paid/traded
	}
	// A fill is not a balance. A manual hedge or an earlier position in the
	// same token makes ownership ambiguous; do not add to or liquidate it.
	wallet := cred.Account.ProxyAddress
	if wallet == "" {
		wallet = cred.Account.EOAAddress
	}
	if wallet == "" {
		alert("账户地址为空，未操作")
		return
	}
	audit.step("wait_position", map[string]any{"expected_shares": fill})
	position, err := e.waitRepairPosition(ctx, wallet, poly.TokenID, o.Market, fill)
	audit.step("position_checked", map[string]any{
		"expected_shares": fill, "held_shares": position.held, "valid_snapshot": position.valid,
		"attempts": position.attempts, "elapsed_ms": position.elapsed.Milliseconds(),
	})
	if err != nil {
		alert(err.Error())
		return
	}
	// Position sync can take seconds; the earlier snapshot is no longer safe to price.
	b, bookErr = e.poly.GetOrderBook(ctx, httpentity.GetOrderBookRequest{TokenID: poly.TokenID})
	if bookErr != nil || b == nil || b.AssetID != poly.TokenID || b.Market == "" || b.Market != o.Market {
		alert("盘口或费率不可用")
		return
	}
	ts, _ := strconv.ParseInt(b.Timestamp, 10, 64)
	until := time.UnixMilli(ts).Add(1500 * time.Millisecond)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(until) {
		until = deadline
	}
	fresh := func() bool {
		age := time.Since(time.UnixMilli(ts))
		params := e.Params()
		return age >= -time.Second && age <= 1500*time.Millisecond && ctx.Err() == nil && !params.SimOrdersEnabled &&
			params.repair == limits && (params.MaxOrderQty <= 0 || shares <= params.MaxOrderQty)
	}
	feeBPS := number(fee)
	if feeBPS >= 0 {
		feeBPS = max(feeBPS, defaultPolySports*10000)
	}
	// Data API 可能将持仓四舍五入；SELL 数量以确认可卖量和原成交量中较小者为准。
	// 原始亏损成本仍完整计入，审计与通知仍保留初始目标及剩余敞口。
	repairQty := shares
	if !buy {
		repairQty = min(shares, position.held)
	}
	plan, err := planRepair(b, buy, repairQty, cost, reference, feeBPS, limits)
	audit.step("repair_plan", map[string]any{
		"buy": buy, "target_shares": shares, "qty": plan.qty, "reference": reference,
		"price": plan.price, "signed_price": plan.signedPrice, "estimated_loss_usd": plan.loss,
		"max_loss_usd": limits.lossUSD, "max_slip": limits.slip, "max_notional_usd": limits.notionalUSD,
	})
	if err != nil {
		alert(err.Error())
		return
	}
	if !fresh() {
		alert("盘口过期，未操作")
		return
	}
	action := "SELL"
	if buy {
		action = "BUY"
	}
	key := fmt.Sprintf("repair-%d", poly.ID)
	row := &entity.ArbBinaryOrder{
		StrategyType: "RISK_REPAIR", StrategyMode: entity.StrategyModeWSTaker, ArbOppNo: key, ClientOrderID: key,
		MapKey: poly.MapKey, SideNo: poly.SideNo, Platform: poly.Platform, PlatformMarketOutcomeID: poly.PlatformMarketOutcomeID,
		TokenID: poly.TokenID, Side: poly.Side, Action: action, Price: decimal.NewFromFloat(plan.signedPrice), Qty: decimal.NewFromFloat(plan.qty),
		Status: "PENDING", OrderTrigger: entity.OrderTriggerLocal, Node: poly.Node, SentAt: time.Now(),
		TimeList: fmt.Sprintf(`{"source_arb_opp_no":%q}`, fb.ArbOppNo),
	}
	claimed, err := e.orderRepo.ClaimRepair(ctx, fb.ArbOppNo, filled.ID, empty.ID, row)
	if err != nil {
		alert("占位失败，未发单")
		return
	}
	if !claimed || row.ID == 0 {
		alert("原单已被处理或状态变化，未再次发单")
		return
	}
	audit.step("repair_claimed", map[string]any{"repair_order_id": row.ID, "repair_arb_opp_no": key})
	var qty float64
	status, msg, oid := "ERROR", "盘口过期，未发单", ""
	if fresh() {
		audit.step("submit_repair", map[string]any{"action": action, "qty": plan.qty})
		res, sendErr := broker.SendProtectedPoly(e.poly, cred, poly.TokenID, plan.price, plan.qty, buy, b.NegRisk, version, until)
		qty, oid = res.Fill, res.PlatformOrderID
		if oid == "" {
			res.Pending = true
		}
		status, msg = yesno.OrderStatusFromSend(qty, plan.qty, sendErr, res)
	}
	save, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	tradePrice := 0.0
	if qty > 0 {
		tradePrice = plan.signedPrice
	}
	audit.step("repair_ack_received", map[string]any{
		"status": status, "reason": msg, "platform_order_id": oid, "fill": qty,
	})
	if err := e.orderRepo.UpdateFromHedgeAck(save, row.ID, qty, 0, tradePrice, status, msg, oid, key); err != nil {
		alert("回报写库失败，请人工核查 " + key + " " + oid)
		return
	}
	audit.step("repair_result", map[string]any{
		"status": status, "reason": msg, "platform_order_id": oid, "fill": qty,
		"target_shares": shares, "residual_shares": max(0, shares-qty),
	})
	pending := status == "PENDING"
	success := status == "FILLED" && qty > 0 && qty+1e-6 >= plan.qty
	note := orderfillsync.RepairNotify{
		MapKey: fb.MapKey, ArbOppNo: fb.ArbOppNo, Action: action, Status: status, Reason: msg,
		OrderID: oid, Qty: plan.qty, Fill: qty, Success: success, Pending: pending,
	}
	if qty > 0 {
		note.PnLFields = repairLivePnLFields(fb, poly, buy, shares, cost, qty, tradePrice)
	}
	_ = orderfillsync.SendRepairResultAlert(context.Background(), note)
	if !pending {
		_ = e.orderRepo.MarkNotifySentByArbOppNo(save, key)
	}
	if !success && !pending {
		_ = notification.GetGlobalNotificationManager().SendErrorAlert(context.Background(), "单边补救："+fmt.Sprintf("%s %s 签名价 %.8f 成交 %.6f / %.6f，目标差 %.6f，订单 %s", action, status, plan.signedPrice, qty, plan.qty, shares-qty, oid), map[string]string{
			"map_key": fb.MapKey, "arb_opp_no": fb.ArbOppNo, "原单": fb.PlatformOrderID + " / " + poly.PlatformOrderID,
			"提示": "本场保持暂停；核对实际净仓，不自动追单",
		})
	}
}

func repairLivePnLFields(fb, poly *entity.ArbBinaryOrder, buy bool, shares, cost, fill, price float64) []notification.FieldPair {
	if fill <= 0 || price <= 0 {
		return nil
	}
	repair := &entity.ArbBinaryOrder{
		Platform: "POLYMARKET", Side: poly.Side, Action: "BUY",
		TradeQty: decimal.NewFromFloat(fill), TradePrice: decimal.NewFromFloat(price),
		TradeAmount: decimal.NewFromFloat(fill * price),
	}
	pair := []*entity.ArbBinaryOrder{fb, poly}
	if buy {
		fbCopy := *fb
		fbCopy.Side = "YES"
		fbCopy.TradeQty = decimal.NewFromFloat(shares)
		fbCopy.TradeAmount = decimal.NewFromFloat(cost)
		polyCopy := *poly
		polyCopy.TradeQty = decimal.Zero
		polyCopy.TradeAmount = decimal.Zero
		pair = []*entity.ArbBinaryOrder{&fbCopy, &polyCopy}
	} else {
		repair.Action = "SELL"
		polyCopy := *poly
		if shares > 0 {
			polyCopy.TradeQty = decimal.NewFromFloat(shares)
		}
		if polyCopy.TradeAmount.IsZero() {
			polyCopy.TradeAmount = decimal.NewFromFloat(cost)
		}
		pair = []*entity.ArbBinaryOrder{fb, &polyCopy}
	}
	return orderfillsync.RepairPnLFields(pair, repair)
}

func deliveryKnown(trades []httpentity.Trade, id string) bool {
	found := false
	for _, tr := range trades {
		if !strings.EqualFold(tr.TakerOrderID, id) {
			continue
		}
		found = true
		switch strings.ToUpper(tr.Status) {
		case "FAILED":
			return true // rejected by the validation below
		case "MINED", "CONFIRMED":
		default:
			return false
		}
	}
	return found
}

type repairPositionCheck struct {
	held     float64
	valid    bool
	attempts int
	elapsed  time.Duration
}

// waitRepairPosition 等待 Data API 持仓同步。接口失败、缺少份额可重试；
// 明确存在多余仓位或标的不一致则立即退出，防止卖掉其它订单的持仓。
func (e *Entry) waitRepairPosition(ctx context.Context, wallet, token, market string, fill float64) (repairPositionCheck, error) {
	start := time.Now()
	result := repairPositionCheck{}
	for ctx.Err() == nil {
		result.attempts++
		qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		positions, err := e.poly.GetPositionsV2(qctx, wallet, market)
		cancel()
		result.elapsed = time.Since(start)
		if err == nil && positions != nil && positions.Success {
			result.held, result.valid = positionHeld(positions, token, market)
			if positionMatches(positions, token, market, fill) {
				return result, nil
			}
			if positionConflict(positions, token, market, fill) {
				return result, fmt.Errorf("实际持仓冲突，目标 %.6f，已查 %.6f，未操作", fill, result.held)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(400 * time.Millisecond):
		}
	}
	result.elapsed = time.Since(start)
	return result, fmt.Errorf("持仓同步超时，目标 %.6f，已查 %.6f，查询 %d 次，未操作", fill, result.held, result.attempts)
}

func positionHeld(resp *httpentity.GetMagicAccountPositionsResponse, token, market string) (held float64, ok bool) {
	if resp == nil || !resp.Success {
		return 0, false
	}
	for _, pos := range resp.Positions {
		if pos.TokenID != token {
			continue
		}
		if pos.ConditionID != market || pos.Redeemable || pos.BalanceFloat < 0 || math.IsNaN(pos.BalanceFloat) || math.IsInf(pos.BalanceFloat, 0) {
			return 0, false
		}
		held += pos.BalanceFloat
	}
	return held, true
}

func positionMatches(resp *httpentity.GetMagicAccountPositionsResponse, token, market string, fill float64) bool {
	held, ok := positionHeld(resp, token, market)
	return ok && math.Abs(held-fill) <= repairPosTol
}

// Extra or unrelated inventory must not be sold or added to. A short balance
// can still be Data API lag and is retried until the repair window ends.
func positionConflict(resp *httpentity.GetMagicAccountPositionsResponse, token, market string, fill float64) bool {
	held, ok := positionHeld(resp, token, market)
	if !ok {
		return true
	}
	return held > fill+repairPosTol
}
