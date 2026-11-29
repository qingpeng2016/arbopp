package yesno

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
)

const (
	thresholdKeyMaxCost = "binary_yes_no_max_cost"
	strategyTypeYesNo   = "BINARY_YES_NO"
	emptyLegJSON        = "{}\n"
)

// PersistGrab 抢单落库依赖。
type PersistGrab struct {
	ScopeForOutcomeIDs func(yesMoID, noMoID uint) watchgroup.FixtureScope
	OppRepo            persistentrepo.ArbBinaryOpportunityRepo
	OrderRepo          persistentrepo.ArbBinaryOrderRepo
	YesLegInfo         func(outcomeIndex int, buyYes bool) string
	NoLegInfo          func(outcomeIndex int, buyYes bool) string
	LegOrderBooks      func(outcomeIndex int, buyYes bool) string
	// OnOrdersWritten 实盘写 orders 成功后回调（刷新内存未终态集合）。
	OnOrdersWritten func(mapKey string)
	// SimOrders 写入 orders.is_sim=1（当前 strategy_sim_orders_enabled）。
	SimOrders bool

	BacktestTaskID    uint
	BacktestOppRepo   persistentrepo.BacktestArbBinaryOpportunityRepo
	BacktestOrderRepo persistentrepo.BacktestOrderRepo
	SnapshotAt        func() time.Time
	SnapshotAtMs      func() int64
}

func NotifyGrab(ctx context.Context, mapKey string, hit GrabHit) {
	a, b := hit.Pick.Yes, hit.Pick.No
	errA, errB := "", ""
	if hit.YesErr != nil {
		errA = hit.YesErr.Error()
	}
	if hit.NoErr != nil {
		errB = hit.NoErr.Error()
	}
	title := "strategy_entry 跨所下单"
	mode := "live"
	_ = notification.GetGlobalNotificationManager().SendInfoAlert(ctx, title, []notification.FieldPair{
		{Key: "mode", Value: mode},
		{Key: "map_key", Value: mapKey},
		{Key: "side_a", Value: sideLabel(a.Platform, hit.Pick.YesBuyYes)},
		{Key: "side_b", Value: sideLabel(b.Platform, hit.Pick.NoBuyYes)},
		{Key: "qty", Value: strconv.FormatFloat(hit.Pick.Qty, 'f', -1, 64)},
		{Key: "per_share", Value: strconv.FormatFloat(hit.Pick.Per, 'f', -1, 64)},
		{Key: "fill_a", Value: strconv.FormatFloat(hit.YesFill, 'f', -1, 64)},
		{Key: "fill_b", Value: strconv.FormatFloat(hit.NoFill, 'f', -1, 64)},
		{Key: "err_a", Value: errA},
		{Key: "err_b", Value: errB},
	})
}


// EstProfitMaxQtyMinusCost 预计利润 = max(trade_qty) - Σtrade_amount - Σfee。
func EstProfitMaxQtyMinusCost(tradeQtys, tradeAmounts, fees []float64) float64 {
	var maxQ, sumAmt, sumFee float64
	for i, q := range tradeQtys {
		if q < 0 {
			q = 0
		}
		if q > maxQ {
			maxQ = q
		}
		a := 0.0
		if i < len(tradeAmounts) {
			a = tradeAmounts[i]
		}
		if a < 0 {
			a = 0
		}
		sumAmt += a
		f := 0.0
		if i < len(fees) {
			f = fees[i]
		}
		if f < 0 {
			f = 0
		}
		sumFee += f
	}
	return maxQ - sumAmt - sumFee
}

// FillsAligned 各腿成交份额是否对齐：均 >0 且 (max-min)/max ≤ mismatchPct。
// mismatchPct≤0 时要求严格相等（eps）。返回匹配份额 = min(fills)。
func FillsAligned(fills []float64, mismatchPct float64) (matched float64, ok bool) {
	const eps = 1e-6
	if len(fills) == 0 {
		return 0, false
	}
	minF, maxF := fills[0], fills[0]
	for _, f := range fills {
		if f <= eps {
			return 0, false
		}
		if f < minF {
			minF = f
		}
		if f > maxF {
			maxF = f
		}
	}
	if mismatchPct <= 0 {
		if maxF-minF > eps {
			return 0, false
		}
		return minF, true
	}
	if (maxF-minF)/maxF > mismatchPct+1e-12 {
		return 0, false
	}
	return minF, true
}

// ReserveFireOpportunity 双节点 Fire 前占位（watch 在 !IsNodeAllMode 时异步调用）；共用 arb_opp_no，SaveGrabHit 更新同行。ALL 模式勿调。
func ReserveFireOpportunity(ctx context.Context, d PersistGrab, mapKey, arbOppNo, arbID, oppKind string) (uint, error) {
	if d.OppRepo == nil {
		return 0, nil
	}
	mapKey = strings.TrimSpace(mapKey)
	arbOppNo = strings.TrimSpace(arbOppNo)
	arbID = strings.TrimSpace(arbID)
	oppKind = strings.TrimSpace(oppKind)
	if arbOppNo == "" {
		arbOppNo = arbID
	}
	if mapKey == "" || arbOppNo == "" {
		return 0, nil
	}
	if arbID == "" {
		arbID = arbOppNo
	}
	if oppKind == "" {
		oppKind = strategyTypeYesNo
	}
	now := time.Now().UTC()
	ext := ExtDataJSON(nil, map[string]any{
		"arb_id":    arbID,
		"fire_stub": true,
		"node":      strings.ToUpper(strings.TrimSpace(conf.GetRunNode())),
	})
	row := &persistententity.ArbBinaryOpportunity{
		ArbOppNo: arbOppNo, OppKind: oppKind, MapKey: strPtr(mapKey),
		Leg1Info: emptyLegJSON, Leg1OrderBooks: emptyLegJSON,
		Leg2Info: emptyLegJSON, Leg2OrderBooks: emptyLegJSON,
		Leg3Info: emptyLegJSON, Leg3OrderBooks: emptyLegJSON,
		TotalCost:     decimal.Zero,
		ProfitSpace:   decimal.Zero,
		ThresholdKey:  thresholdKeyMaxCost,
		BookUpdatedAt: &now, SnapshotAt: now, SnapshotAtMs: now.UnixMilli(),
		ExtData:       extDataPtr(ext),
	}
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := d.OppRepo.BatchCreate(runCtx, nil, []*persistententity.ArbBinaryOpportunity{row}); err != nil {
		return 0, err
	}
	return row.ID, nil
}

// ArbOppNoFrom 实盘关联键：GrabHit.ArbOppNo 或 ext_data.arb_id（ALL / 双节点通用）。
func ArbOppNoFrom(arbOppNo, extData string) string {
	if no := strings.TrimSpace(arbOppNo); no != "" {
		return no
	}
	return fireArbIDFromExt(extData)
}

func arbOppNoForHit(hit GrabHit) string {
	return ArbOppNoFrom(hit.ArbOppNo, hit.ExtData)
}

func fireArbIDFromExt(ext string) string {
	ext = strings.TrimSpace(ext)
	if ext == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(ext), &m); err != nil {
		return ""
	}
	if s, _ := m["arb_id"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return ""
}

func waitArbOppIDByFireArbID(ctx context.Context, d PersistGrab, mapKey, arbID string, maxWait time.Duration) uint {
	if d.OppRepo == nil || maxWait <= 0 {
		return 0
	}
	arbID = strings.TrimSpace(arbID)
	mapKey = strings.TrimSpace(mapKey)
	if arbID == "" || mapKey == "" {
		return 0
	}
	deadline := time.Now().Add(maxWait)
	for {
		id, err := d.OppRepo.FindIDByFireArbID(ctx, mapKey, arbID)
		if err == nil && id > 0 {
			return id
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	id, _ := d.OppRepo.FindIDByFireArbID(ctx, mapKey, arbID)
	return id
}

func waitArbOppIDByNo(ctx context.Context, d PersistGrab, arbOppNo string, maxWait time.Duration) uint {
	if d.OppRepo == nil || maxWait <= 0 {
		return 0
	}
	arbOppNo = strings.TrimSpace(arbOppNo)
	if arbOppNo == "" {
		return 0
	}
	deadline := time.Now().Add(maxWait)
	for {
		id, err := d.OppRepo.FindIDByArbOppNo(ctx, arbOppNo)
		if err == nil && id > 0 {
			return id
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	id, _ := d.OppRepo.FindIDByArbOppNo(ctx, arbOppNo)
	return id
}

// ResolveFireOppID 双节点异步落库用：按 arb_opp_no / arb_id 等占位行 id；--node=ALL 通常直接 BatchCreate，不等待。
func ResolveFireOppID(ctx context.Context, d PersistGrab, mapKey string, reservedOppID uint, arbOppNo, extData string, maxWait time.Duration) uint {
	oppID := reservedOppID
	if oppID == 0 && !conf.IsNodeAllMode() {
		if no := strings.TrimSpace(arbOppNo); no != "" {
			oppID = waitArbOppIDByNo(ctx, d, no, maxWait)
		}
		if oppID == 0 {
			if aid := fireArbIDFromExt(extData); aid != "" {
				oppID = waitArbOppIDByFireArbID(ctx, d, mapKey, aid, maxWait)
			}
		}
	}
	return oppID
}

// SaveGrabHitAsync Fire 后异步落库，不占用 WS→下单热路径（未发单不写机会表）。
func SaveGrabHitAsync(d PersistGrab, mapKey string, hit GrabHit) {
	if hit.DryRun {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if !SaveGrabHit(ctx, d, mapKey, hit) {
			notification.SendErrorLog(ctx, "strategy_entry-SaveGrabHitAsyncFailed",
				zap.String("map_key", mapKey),
				zap.Bool("dry_run", hit.DryRun),
				zap.String("skip", hit.SkipOrderReason))
		}
	}()
}

// SaveInboundHedgeAsync 对端 TCP HEDGE 在本机 broker 成交后异步落库（单腿 + 关联 arb_id）。
func SaveInboundHedgeAsync(d PersistGrab, mapKey string, cmd noderelay.HedgeCmd, send watchgroup.SendResult, sendErr error, timeListJSON string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := saveInboundHedge(ctx, d, mapKey, cmd, send, sendErr, timeListJSON); err != nil {
			notification.SendErrorLog(ctx, "strategy_entry-SaveInboundHedgeFailed",
				zap.String("map_key", mapKey),
				zap.String("arb_id", cmd.ArbID),
				zap.Error(err))
		}
	}()
}

func saveInboundHedge(ctx context.Context, d PersistGrab, mapKey string, cmd noderelay.HedgeCmd, send watchgroup.SendResult, sendErr error, timeListJSON string) error {
	if d.OppRepo == nil || d.OrderRepo == nil {
		return nil
	}
	now := time.Now().UTC()
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	arbOppNo := strings.TrimSpace(cmd.ArbOppNo)
	if arbOppNo == "" {
		arbOppNo = strings.TrimSpace(cmd.ArbID)
	}
	if arbOppNo == "" {
		return fmt.Errorf("relay hedge: missing arb_opp_no map_key=%s", mapKey)
	}
	status, errMsg := orderStatus(send.Fill, cmd.Qty, sendErr, send)
	side := "NO"
	if cmd.BuyYes {
		side = "YES"
	}
	pmo := strings.TrimSpace(cmd.PlatformMarketOutcomeID)
	if pmo == "" {
		pmo = strings.TrimSpace(cmd.BookID)
	}
	tokenID := strings.TrimSpace(cmd.LegTokenID)
	if tokenID == "" {
		tokenID = strings.TrimSpace(cmd.BookID)
	}
	tp, ta, tq := orderTradeFill(cmd.Px, send.Fill)
	strategyType := strings.TrimSpace(cmd.StrategyType)
	if strategyType == "" {
		strategyType = strategyTypeYesNo
	}
	sideNo := cmd.SideNo
	if sideNo == 0 {
		sideNo = 1
	}
	legCID := relayOrderClientOrderID(cmd)
	ord := &persistententity.ArbBinaryOrder{
		StrategyType: strategyType, ArbOppNo: arbOppNo, TimeList: strings.TrimSpace(timeListJSON), MapKey: mapKey, SideNo: sideNo,
		Platform:                strings.ToUpper(strings.TrimSpace(cmd.Platform)),
		PlatformMarketOutcomeID: pmo,
		TokenID:                 tokenID,
		ClientOrderID:           legCID,
		PlatformOrderID:         strings.TrimSpace(send.PlatformOrderID),
		Side: side, Action: "BUY",
		Price: decimal.NewFromFloat(cmd.Px).Round(8), Qty: decimal.NewFromFloat(cmd.Qty).Round(8),
		TradePrice: tp, TradeQty: tq, TradeAmount: ta,
		Fee:          decimal.NewFromFloat(send.Fee).Round(8),
		Status:       status,
		OrderTrigger: persistententity.OrderTriggerRelayIn,
		IsSim:        boolToSimFlag(orderIsSim(d, send)),
		Node:         strings.ToUpper(strings.TrimSpace(conf.GetRunNode())),
		ErrMsg:       errMsg,
		SentAt:       now,
	}
	if err := d.OrderRepo.BatchCreate(runCtx, nil, []*persistententity.ArbBinaryOrder{ord}); err != nil {
		return err
	}
	if d.OnOrdersWritten != nil {
		d.OnOrdersWritten(mapKey)
	}
	return nil
}

func SaveGrabHit(ctx context.Context, d PersistGrab, mapKey string, hit GrabHit) bool {
	if !hit.Pick.At.IsZero() && (!hit.Leg1.OK || !hit.Leg2.OK) {
		return false
	}
	if d.BacktestTaskID > 0 && d.BacktestOppRepo != nil {
		return saveBacktestGrabHit(ctx, d, mapKey, hit)
	}
	if hit.DryRun {
		return false
	}
	if d.OppRepo == nil {
		return false
	}
	a, b := hit.Pick.Yes, hit.Pick.No
	aYes, bYes := hit.Pick.YesBuyYes, hit.Pick.NoBuyYes
	qty, maxCost := hit.Pick.Qty, hit.MaxCost
	aPx, bPx := SidePx(a.Side, aYes), SidePx(b.Side, bYes)
	yesPx, noPx := legAskPrices(hit, a, b, aYes, bYes, aPx, bPx)
	now := hit.Pick.At
	if now.IsZero() {
		now, _ = snapshotTimes(d)
	}
	now = now.UTC()
	snapMs := now.UnixMilli()
	yesMoID, noMoID := comboLegMarketOutcomeIDs(a, b, aYes)
	scope := fixtureScopeForGrab(d, yesMoID, noMoID)
	yesInfo, noInfo, yesBooks, noBooks := legPersistFields(d, a, b, aYes, bYes, hit.Leg1, hit.Leg2)
	perShare := hit.Pick.Per
	if !persistableBinarySnap(perShare, maxCost) {
		return false
	}
	profitSpace := 1 - perShare
	yesLeg, noLeg, yesBuy, noBuy := comboLegSides(a, b, aYes, bYes)
	arbQty, arbProfit := binaryPickProfit(hit.Pick, profitSpace, yesLeg.Side, noLeg.Side, yesBuy, noBuy)
	yes := decimal.NewFromFloat(yesPx).Round(8)
	no := decimal.NewFromFloat(noPx).Round(8)
	row := &persistententity.ArbBinaryOpportunity{
		ArbOppNo: arbOppNoForHit(hit), OppKind: "BINARY_YES_NO", MapKey: strPtr(mapKey),
		Category: scope.Category, SubCategory: scope.SubCategory,
		Competition: scope.Competition, CompetitionEn: scope.CompetitionEn,
		Leg1Platform: watchgroup.LegPlatform(yesLeg.Platform),
		Leg1Info:     yesInfo, Leg1OrderBooks: yesBooks, Leg1BestAsk: &yes,
		Leg2Platform: watchgroup.LegPlatform(noLeg.Platform),
		Leg2Info:     noInfo, Leg2OrderBooks: noBooks, Leg2BestAsk: &no,
		Leg3Info: emptyLegJSON, Leg3OrderBooks: emptyLegJSON,
		TotalCost: decimal.NewFromFloat(perShare).Round(8), ProfitSpace: decimal.NewFromFloat(profitSpace).Round(8),
		ArbQty: arbQty, ArbProfit: arbProfit,
		ThresholdKey: thresholdKeyMaxCost, ThresholdValue: decimal.NewFromFloat(maxCost).Round(8),
		BookUpdatedAt: &now, SnapshotAt: now, SnapshotAtMs: snapMs,
		ExtData: extDataPtr(hit.ExtData),
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	oppID := ResolveFireOppID(runCtx, d, mapKey, hit.ReservedOppID, hit.ArbOppNo, hit.ExtData, 2*time.Second)
	if oppID > 0 {
		row.ID = oppID
		if err := d.OppRepo.Save(runCtx, nil, row); err != nil {
			notification.SendErrorLog(runCtx, "strategy_entry-OppSaveFailed", zap.Error(err))
			return false
		}
	} else if err := d.OppRepo.BatchCreate(runCtx, nil, []*persistententity.ArbBinaryOpportunity{row}); err != nil {
		notification.SendErrorLog(runCtx, "strategy_entry-OppCreateFailed", zap.Error(err))
		return false
	} else {
		oppID = row.ID
	}
	arbNo := arbOppNoForHit(hit)
	if !hit.DryRun && d.OrderRepo != nil && arbNo != "" {
		orders := appendLocalGrabOrders(d, strategyTypeYesNo, mapKey, arbNo, hit.TimeListJSON, now,
			a, aYes, qty, aPx, hit.YesFill, hit.YesErr, hit.YesSend,
			b, bYes, bPx, hit.NoFill, hit.NoErr, hit.NoSend)
		if len(orders) == 0 {
			// 两腿均 relay：仅对端写 RELAY_IN
		} else if err := d.OrderRepo.BatchCreate(runCtx, nil, orders); err != nil {
			notification.SendErrorLog(runCtx, "strategy_entry-OrderCreateFailed", zap.Error(err))
		} else if d.OnOrdersWritten != nil {
			d.OnOrdersWritten(mapKey)
		}
	}
	return true
}

// BacktestOrderForSide 回测组合腿（写 backtest_orders）。
func BacktestOrderForSide(strategyType string, backtestTaskID uint, mapKey string, oppID uint, sentAt time.Time, sideNo uint8, s ExecSide, buyYes bool, qty, px, fill float64, sendErr error) *persistententity.BacktestOrder {
	return backtestOrderForSide(strategyType, backtestTaskID, mapKey, oppID, sentAt, sideNo, s, buyYes, qty, px, fill, sendErr)
}

func backtestOrderForSide(strategyType string, backtestTaskID uint, mapKey string, oppID uint, sentAt time.Time, sideNo uint8, s ExecSide, buyYes bool, qty, px, fill float64, sendErr error) *persistententity.BacktestOrder {
	side := "NO"
	if buyYes {
		side = "YES"
	}
	status, errMsg := orderStatus(fill, qty, sendErr, watchgroup.SendResult{})
	return &persistententity.BacktestOrder{
		BacktestTaskID: backtestTaskID, StrategyType: strategyType,
		ArbOppID: oppID, MapKey: mapKey, SideNo: sideNo,
		Platform: s.Platform, PlatformMarketOutcomeID: s.MarketID,
		TokenID: sideToken(s.Platform, s.YesToken, s.NoToken, buyYes),
		Side:    side, Action: "BUY",
		Price: decimal.NewFromFloat(px).Round(8), Qty: decimal.NewFromFloat(qty).Round(8),
		FillQty: decimal.NewFromFloat(fill).Round(8), Status: status, ErrMsg: errMsg, SentAt: sentAt,
	}
}

// OrderForSide 实盘组合腿（写 orders）。
func OrderForSide(d PersistGrab, strategyType string, backtestTaskID uint, mapKey, arbOppNo, timeListJSON string, sentAt time.Time, sideNo uint8, s ExecSide, buyYes bool, qty, px, fill float64, sendErr error, send watchgroup.SendResult) *persistententity.ArbBinaryOrder {
	return orderForSide(d, strategyType, backtestTaskID, mapKey, arbOppNo, timeListJSON, sentAt, sideNo, s, buyYes, qty, px, fill, sendErr, send)
}

func appendLocalGrabOrders(d PersistGrab, strategyType, mapKey, arbOppNo, timeListJSON string, sentAt time.Time,
	a ExecSide, aYes bool, qty, aPx, aFill float64, aErr error, aSend watchgroup.SendResult,
	b ExecSide, bYes bool, bPx, bFill float64, bErr error, bSend watchgroup.SendResult) []*persistententity.ArbBinaryOrder {
	var out []*persistententity.ArbBinaryOrder
	if o := orderForSide(d, strategyType, 0, mapKey, arbOppNo, timeListJSON, sentAt, 1, a, aYes, qty, aPx, aFill, aErr, aSend); o != nil {
		out = append(out, o)
	}
	if o := orderForSide(d, strategyType, 0, mapKey, arbOppNo, timeListJSON, sentAt, 2, b, bYes, qty, bPx, bFill, bErr, bSend); o != nil {
		out = append(out, o)
	}
	return out
}

func orderForSide(d PersistGrab, strategyType string, backtestTaskID uint, mapKey, arbOppNo, timeListJSON string, sentAt time.Time, sideNo uint8, s ExecSide, buyYes bool, qty, px, fill float64, sendErr error, send watchgroup.SendResult) *persistententity.ArbBinaryOrder {
	if send.RoutedPeer {
		return nil
	}
	side := "NO"
	if buyYes {
		side = "YES"
	}
	status, errMsg := orderStatus(fill, qty, sendErr, send)
	tp, ta, tq := orderTradeFill(px, fill)
	return &persistententity.ArbBinaryOrder{
		BacktestTaskID: backtestTaskID, StrategyType: strategyType,
		ArbOppNo: strings.TrimSpace(arbOppNo), TimeList: strings.TrimSpace(timeListJSON), MapKey: mapKey, SideNo: sideNo,
		Platform: s.Platform, PlatformMarketOutcomeID: s.MarketID,
		TokenID: sideToken(s.Platform, s.YesToken, s.NoToken, buyYes),
		ClientOrderID: send.ClientOrderID, PlatformOrderID: send.PlatformOrderID,
		Side: side, Action: "BUY",
		Price: decimal.NewFromFloat(px).Round(8), Qty: decimal.NewFromFloat(qty).Round(8),
		TradePrice: tp, TradeQty: tq, TradeAmount: ta,
		Fee:          decimal.NewFromFloat(send.Fee).Round(8),
		Status:       status,
		OrderTrigger: persistententity.OrderTriggerLocal,
		IsSim:        boolToSimFlag(orderIsSim(d, send)),
		Node:         strings.ToUpper(strings.TrimSpace(conf.GetRunNode())),
		ErrMsg:       errMsg,
		SentAt:       sentAt,
	}
}

// relayOrderClientOrderID RELAY_IN 关联键；禁止用对端 sim 单号当 client_order_id。
func relayOrderClientOrderID(cmd noderelay.HedgeCmd) string {
	if cid := strings.TrimSpace(cmd.ClientOrderID); cid != "" {
		return cid
	}
	if cid := noderelay.LegClientOrderID(cmd.ArbID, cmd); cid != "" {
		return cid
	}
	return strings.TrimSpace(cmd.ArbID)
}

func orderIsSim(d PersistGrab, send watchgroup.SendResult) bool {
	if d.SimOrders {
		return true
	}
	oid := strings.TrimSpace(send.PlatformOrderID)
	cid := strings.TrimSpace(send.ClientOrderID)
	return strings.HasPrefix(oid, "sim-") || strings.HasPrefix(cid, "sim-")
}

func boolToSimFlag(sim bool) int {
	if sim {
		return 1
	}
	return 0
}

func sideLabel(platform string, buyYes bool) string {
	s := "NO"
	if buyYes {
		s = "YES"
	}
	return strings.ToUpper(strings.TrimSpace(platform)) + " " + s
}

func sideToken(platform, yesToken, noToken string, buyYes bool) string {
	if !strings.EqualFold(platform, appcommon.PlatformPolymarket) {
		return ""
	}
	if buyYes {
		return strings.TrimSpace(yesToken)
	}
	return strings.TrimSpace(noToken)
}

// orderTradeFill 落库成交快照：无平台回补时（尤其 is_sim=1）用限价 px 作成交均价。
func orderTradeFill(px, fill float64) (tradePrice, tradeAmount, tradeQty decimal.Decimal) {
	tradeQty = decimal.NewFromFloat(fill).Round(8)
	if fill <= 0 {
		return decimal.Zero, decimal.Zero, tradeQty
	}
	tradePrice = decimal.NewFromFloat(px).Round(8)
	tradeAmount = tradePrice.Mul(tradeQty).Round(8)
	return tradePrice, tradeAmount, tradeQty
}

// OrderStatusFromSend 落库与 relay 日志共用口径。
func OrderStatusFromSend(fill, qty float64, sendErr error, send watchgroup.SendResult) (status, errMsg string) {
	return orderStatus(fill, qty, sendErr, send)
}

func orderStatus(fill, qty float64, sendErr error, send watchgroup.SendResult) (status, errMsg string) {
	if sendErr != nil {
		msg := sendErr.Error()
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
		return "ERROR", msg
	}
	if send.RoutedPeer {
		if send.Fill > 0 {
			return "FILLED", ""
		}
		return "ROUTED_PEER", ""
	}
	if fill <= 0 {
		return "NO_FILL", ""
	}
	if qty > 0 && fill+1e-8 < qty {
		return "PARTIAL", ""
	}
	return "FILLED", ""
}

func strPtr(s string) *string { return &s }

func extDataPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func fixtureScopeForGrab(d PersistGrab, yesMoID, noMoID uint) watchgroup.FixtureScope {
	if d.ScopeForOutcomeIDs == nil {
		return watchgroup.FixtureScope{}
	}
	return d.ScopeForOutcomeIDs(yesMoID, noMoID)
}

// comboLegMarketOutcomeIDs 组合语义：YES 价腿 / NO 价腿对应的 market_outcome.id。
func comboLegMarketOutcomeIDs(a, b ExecSide, aBuysYes bool) (yesLegID, noLegID uint) {
	if aBuysYes {
		return a.OutcomeID, b.OutcomeID
	}
	return b.OutcomeID, a.OutcomeID
}

func snapshotTimes(d PersistGrab) (time.Time, int64) {
	if d.SnapshotAtMs != nil {
		if ms := d.SnapshotAtMs(); ms > 0 {
			t := time.UnixMilli(ms).UTC()
			return t, ms
		}
	}
	now := time.Now()
	if d.SnapshotAt != nil {
		now = d.SnapshotAt()
	}
	return now, now.UnixMilli()
}

func comboLegSides(a, b ExecSide, aBuysYes, bBuysYes bool) (yesLeg, noLeg ExecSide, yesBuy, noBuy bool) {
	if aBuysYes {
		return a, b, true, bBuysYes
	}
	return b, a, true, aBuysYes
}

func legAskPrices(_ GrabHit, a, b ExecSide, aYes, bYes bool, aPx, bPx float64) (yesPx, noPx float64) {
	if aYes {
		return aPx, bPx
	}
	return bPx, aPx
}

func binaryPickProfit(pick FilledPick, profitSpace float64, _ Side, _ Side, _, _ bool) (decimal.Decimal, decimal.Decimal) {
	q := arbQtyFromPick(pick)
	if q <= 0 {
		return decimal.Zero, decimal.Zero
	}
	return decimal.NewFromFloat(q).Round(8), decimal.NewFromFloat(q * profitSpace).Round(8)
}

// arbQtyFromPick 各腿卖一原始挂单量的最小值（多腿对齐可下单上限）。
func arbQtyFromPick(pick FilledPick) float64 {
	if pick.TopSizes[0] > 0 && pick.TopSizes[1] > 0 {
		return math.Min(pick.TopSizes[0], pick.TopSizes[1])
	}
	_, yesSz := SideTopAskSz(pick.Yes.Side, pick.YesBuyYes)
	_, noSz := SideTopAskSz(pick.No.Side, pick.NoBuyYes)
	if yesSz <= 0 || noSz <= 0 {
		return 0
	}
	return math.Min(yesSz, noSz)
}

func legPersistFields(d PersistGrab, a, b ExecSide, aBuysYes, bBuysYes bool, snap1, snap2 watchgroup.LegPersistSnap) (yesInfo, noInfo, yesBooks, noBooks string) {
	yesLeg, noLeg, yesBuy, noBuy := comboLegSides(a, b, aBuysYes, bBuysYes)
	if !aBuysYes {
		snap1, snap2 = snap2, snap1
	}
	yesInfo, noInfo, yesBooks, noBooks = emptyLegJSON, emptyLegJSON, emptyLegJSON, emptyLegJSON
	if d.YesLegInfo != nil {
		yesInfo = d.YesLegInfo(yesLeg.Index, yesBuy)
	}
	if d.NoLegInfo != nil {
		noInfo = d.NoLegInfo(noLeg.Index, noBuy)
	}
	if strings.TrimSpace(snap1.OrderBooks) != "" {
		yesBooks = snap1.OrderBooks
	} else if d.LegOrderBooks != nil {
		yesBooks = d.LegOrderBooks(yesLeg.Index, yesBuy)
	}
	if strings.TrimSpace(snap2.OrderBooks) != "" {
		noBooks = snap2.OrderBooks
	} else if d.LegOrderBooks != nil {
		noBooks = d.LegOrderBooks(noLeg.Index, noBuy)
	}
	if strings.TrimSpace(yesInfo) == "" {
		yesInfo = emptyLegJSON
	}
	if strings.TrimSpace(noInfo) == "" {
		noInfo = emptyLegJSON
	}
	if strings.TrimSpace(yesBooks) == "" {
		yesBooks = emptyLegJSON
	}
	if strings.TrimSpace(noBooks) == "" {
		noBooks = emptyLegJSON
	}
	return yesInfo, noInfo, yesBooks, noBooks
}

func saveBacktestGrabHit(ctx context.Context, d PersistGrab, mapKey string, hit GrabHit) bool {
	a, b := hit.Pick.Yes, hit.Pick.No
	aYes, bYes := hit.Pick.YesBuyYes, hit.Pick.NoBuyYes
	qty, maxCost := hit.Pick.Qty, hit.MaxCost
	aPx, bPx := SidePx(a.Side, aYes), SidePx(b.Side, bYes)
	yesPx, noPx := legAskPrices(hit, a, b, aYes, bYes, aPx, bPx)
	now := hit.Pick.At
	if now.IsZero() {
		now, _ = snapshotTimes(d)
	}
	now = now.UTC()
	snapMs := now.UnixMilli()
	yesMoID, noMoID := comboLegMarketOutcomeIDs(a, b, aYes)
	scope := fixtureScopeForGrab(d, yesMoID, noMoID)
	yesInfo, noInfo, yesBooks, noBooks := legPersistFields(d, a, b, aYes, bYes, hit.Leg1, hit.Leg2)
	perShare := hit.Pick.Per
	if !persistableBinarySnap(perShare, maxCost) {
		return false
	}
	profitSpace := 1 - perShare
	yesLeg, noLeg, yesBuy, noBuy := comboLegSides(a, b, aYes, bYes)
	arbQty, arbProfit := binaryPickProfit(hit.Pick, profitSpace, yesLeg.Side, noLeg.Side, yesBuy, noBuy)
	yes := decimal.NewFromFloat(yesPx).Round(8)
	no := decimal.NewFromFloat(noPx).Round(8)
	row := &persistententity.BacktestArbBinaryOpportunity{
		BacktestTaskID: d.BacktestTaskID,
		OppKind:        "BINARY_YES_NO", MapKey: strPtr(mapKey),
		Category: scope.Category, SubCategory: scope.SubCategory,
		Competition: scope.Competition, CompetitionEn: scope.CompetitionEn,
		Leg1Platform: watchgroup.LegPlatform(yesLeg.Platform),
		Leg1Info:     yesInfo, Leg1OrderBooks: yesBooks, Leg1BestAsk: &yes,
		Leg2Platform: watchgroup.LegPlatform(noLeg.Platform),
		Leg2Info:     noInfo, Leg2OrderBooks: noBooks, Leg2BestAsk: &no,
		Leg3Info: emptyLegJSON, Leg3OrderBooks: emptyLegJSON,
		TotalCost: decimal.NewFromFloat(perShare).Round(8), ProfitSpace: decimal.NewFromFloat(profitSpace).Round(8),
		ArbQty: arbQty, ArbProfit: arbProfit,
		ThresholdKey: thresholdKeyMaxCost, ThresholdValue: decimal.NewFromFloat(maxCost).Round(8),
		BookUpdatedAt: &now, SnapshotAt: now, SnapshotAtMs: snapMs,
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := d.BacktestOppRepo.BatchCreate(runCtx, nil, []*persistententity.BacktestArbBinaryOpportunity{row}); err != nil {
		notification.SendErrorLog(runCtx, "backtest-OppCreateFailed", zap.Error(err))
		return false
	}
	if d.BacktestOrderRepo != nil && row.ID > 0 {
		yesFill, noFill := hit.YesFill, hit.NoFill
		if yesFill <= 0 {
			yesFill = qty
		}
		if noFill <= 0 {
			noFill = qty
		}
		orders := []*persistententity.BacktestOrder{
			backtestOrderForSide(strategyTypeYesNo, d.BacktestTaskID, mapKey, row.ID, now, 1, a, aYes, qty, aPx, yesFill, nil),
			backtestOrderForSide(strategyTypeYesNo, d.BacktestTaskID, mapKey, row.ID, now, 2, b, bYes, qty, bPx, noFill, nil),
		}
		if err := d.BacktestOrderRepo.BatchCreate(runCtx, nil, orders); err != nil {
			notification.SendErrorLog(runCtx, "backtest-OrderCreateFailed", zap.Error(err))
		}
	}
	return true
}

// persistableBinarySnap TopHit 的 pick.Per 仍满足阈值（与落库 total_cost 同源）。
func persistableBinarySnap(perShare, maxCost float64) bool {
	// TEST: 不强制 profit_space>0（原 1-perShare<=0 为兑付硬顶）
	if maxCost > 0 && perShare >= maxCost {
		return false
	}
	return true
}

// ArbQtyProfitFromSnaps 回填脚本：各腿快照 TopSz 最小值（与落库 arb_qty 口径一致）。
func ArbQtyProfitFromSnaps(profitSpace float64, legs ...watchgroup.LegPersistSnap) (decimal.Decimal, decimal.Decimal) {
	qty := watchgroup.MinLegTopAskQty(legs...)
	return decimal.NewFromFloat(qty).Round(8), decimal.NewFromFloat(qty * profitSpace).Round(8)
}
