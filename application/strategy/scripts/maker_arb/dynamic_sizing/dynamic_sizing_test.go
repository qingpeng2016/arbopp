package dynamicsizing

import (
	"encoding/json"
	"math"
	"path/filepath"
	"testing"
	"time"
)

// E2E-1: 小数份额跨档签单（验证向下截分修复、薄卖一不盲目压低限价、固定预算更低价费用上界复算）
func TestE2E1_FractionalShareCrossLevelSigning(t *testing.T) {
	// 1. 验证原始截断现象：5.99 * 0.19 = 1.1381 -> $1.13 -> 隐含价 0.188648 < 0.19
	raw := ComputePolySignedBuy(0.19, 5.99)
	if !raw.Valid || raw.MakerAmountUSDC != 1.13 || raw.ImpliedPrice >= 0.19 {
		t.Fatalf("expected raw truncation below 0.19, got %+v", raw)
	}

	// 2. 验证 AdjustSharesNoTruncation 消除截分：5.99 @ 0.19 -> 6.00 份 -> $1.14 -> 隐含价严格 == 0.19
	adj := AdjustSharesNoTruncation(0.19, 5.99)
	if math.Abs(adj-6.0) > 1e-9 {
		t.Fatalf("expected 6.00 shares to eliminate truncation at 0.19, got %.4f", adj)
	}
	fixed := ComputePolySignedBuy(0.19, adj)
	if !fixed.Valid || math.Abs(fixed.MakerAmountUSDC-1.14) > 1e-9 || math.Abs(fixed.ImpliedPrice-0.19) > 1e-9 {
		t.Fatalf("expected exact 0.19 implied price after adjustment, got %+v", fixed)
	}

	// 3. 当盘口短暂冒出极薄 0.17 (1份) + 大档 0.19 (500份) 时，发第一枪不得盲目把限价压低到 0.18 漏吃 0.19
	asks := []PriceLevel{
		{Price: 0.17, Size: 1.0},
		{Price: 0.19, Size: 500.0},
	}
	limPx, signed := SelectFirstShotPolySign(asks, 0.19, 5.99, 0.01, 5)
	if math.Abs(limPx-0.19) > 1e-9 || signed.ImpliedPrice+1e-12 < 0.19 {
		t.Fatalf("must keep bound 0.19 when lowered 0.18 lacks depth; got lim=%.4f signed=%+v", limPx, signed)
	}

	// 4. 若 0.18 档内深度已足够覆盖 6 份，才允许安全压低到 0.18
	deepCheapAsks := []PriceLevel{
		{Price: 0.17, Size: 10.0},
		{Price: 0.19, Size: 500.0},
	}
	limPx2, signed2 := SelectFirstShotPolySign(deepCheapAsks, 0.19, 5.99, 0.01, 5)
	if math.Abs(limPx2-0.18) > 1e-9 || signed2.ImpliedPrice+1e-12 < 0.18 {
		t.Fatalf("expected safe price improvement to 0.18 when depth sufficient; got lim=%.4f signed=%+v", limPx2, signed2)
	}

	// 5. 固定预算更低价成交费用上界复算（0.50 附近 40 份情景）：确保最坏情形每份保底仍 >= targetMargin
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.PreMaxQuoteShares = 60
	cfg.PreMaxSXStakeUSDC = 60
	cfg.PreMaxPolyHedgeUSDC = 60
	cfg.PreTargetMargin = 0.04
	snap := BookSnapshot{
		TokenID:   "tok-50",
		BestBid:   0.48,
		BestAsk:   0.49,
		BestAskSz: 500,
		Asks:      []PriceLevel{{Price: 0.49, Size: 500}},
		UpdatedAt: time.Now(),
	}
	in := HardCapInput{
		IsLive:              false,
		RemainingBudgetUSDC: 500,
		SXWalletUSDC:        500,
		PolyWalletUSDC:      500,
	}
	q := EvaluateBucketQuote(snap, 40, in, cfg, false)
	if !q.Valid {
		t.Fatalf("expected valid 40-share quote, got %+v", q)
	}
	// 用固定预算在 ask1=0.49 花完时的总费用反向验算保底每份净利必须 >= 0.04
	feeAtAsk1 := PolyWorstFixedBudgetFee(q.SignedPoly.MakerAmountUSDC, 0.49, cfg.PolyTakerFeeCoef)
	minPnLAtAsk1 := math.Min(q.SXShares, q.SignedPoly.RequestShares) - (q.SXStakeUSDC + q.SignedPoly.MakerAmountUSDC + feeAtAsk1)
	if minPnLAtAsk1/q.SXShares+1e-9 < cfg.PreTargetMargin {
		t.Fatalf("fixed budget fee bound violated: unit=%.6f < target=%.6f (quote=%+v)", minPnLAtAsk1/q.SXShares, cfg.PreTargetMargin, q)
	}
}

// E2E-2: 60/20 部分成交 + 丢回包重启恢复 + 写入失败 fail-closed + confirmedDeficit 与 dispatchableDeficit 分离
func TestE2E2_PartialFillAndRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "hedge_tracker.json")
	now := time.Now().UTC()

	cfg := DefaultConfig()
	cfg.Enabled = true

	// 阶段 1：写入失败必须中止发单（fail-closed）
	tr, err := NewHedgeTracker(storePath)
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	if _, err := tr.RecordSXConfirmedFill("acc1", "map1", "tok1", "fill-1", 60, 45.6); err != nil {
		t.Fatalf("record sx fill: %v", err)
	}
	if err := tr.SaveBoundOrderMeta(BoundOrderJournal{
		SXOrderID:        "sx-ord-1",
		MapKey:           "map1",
		PolyTokenID:      "tok1",
		SXPrice:          0.76,
		PolyMaxSignPrice: 0.19,
	}); err != nil {
		t.Fatalf("save bound meta: %v", err)
	}

	asks := []PriceLevel{{Price: 0.18, Size: 500}}
	tr.SetFailWriteForTest(true)
	if _, intent, err := tr.PlanAndReserveIntent("acc1", "map1", "sx-ord-1", "tok1", "fp-shot1", asks, 0.19, 15.0, cfg, now); err == nil || intent != nil {
		t.Fatalf("expected fail-closed error on persist failure, got intent=%+v err=%v", intent, err)
	}
	tr.SetFailWriteForTest(false)

	// 阶段 2：第一枪请求 60 份，但实查仅确认成交 20 份（部分成交绝不报满）
	plan1, intent1, err := tr.PlanAndReserveIntent("acc1", "map1", "sx-ord-1", "tok1", "fp-shot1", asks, 0.19, 15.0, cfg, now)
	if err != nil || plan1.Action != HedgeNormal || intent1 == nil {
		t.Fatalf("plan1 failed: plan=%+v err=%v", plan1, err)
	}
	// 在未决期间：报表显示 confirmedDeficit=60，但 dispatchableDeficit=0（严禁重复发单）
	midDef := tr.DeficitFor("acc1", "tok1")
	if math.Abs(midDef.ConfirmedDeficitShares-60) > 1e-6 || midDef.DispatchableDeficitShares > 1e-6 {
		t.Fatalf("during inflight shot1: expected confirmed=60 dispatchable=0, got %+v", midDef)
	}
	if err := tr.UpdateIntentResult("fp-shot1", "poly-ord-1", IntentTerminal, 20, 3.60, now.Add(time.Second)); err != nil {
		t.Fatalf("update shot1: %v", err)
	}

	// 模拟子情景 A：在补腿前宕机重启 -> 从磁盘重建 HedgeTracker 并恢复
	trRestartA, err := NewHedgeTracker(storePath)
	if err != nil {
		t.Fatalf("reload tracker A: %v", err)
	}
	meta, ok := trRestartA.GetBoundOrderMeta("sx-ord-1")
	if !ok || math.Abs(meta.PolyMaxSignPrice-0.19) > 1e-9 {
		t.Fatalf("expected persisted bound meta 0.19 after restart, got %+v ok=%v", meta, ok)
	}
	recsA, err := trRestartA.ReconcileOnRestart(nil, now.Add(2*time.Second))
	if err != nil || len(recsA) != 1 || math.Abs(recsA[0].ConfirmedDeficitShares-40) > 1e-6 || math.Abs(recsA[0].DispatchableDeficitShares-40) > 1e-6 {
		t.Fatalf("restart A expected 40 confirmed & 40 dispatchable deficit, got %+v err=%v", recsA, err)
	}

	// 模拟子情景 B：发第二枪（补 40 份）落盘 PENDING 后 HTTP 丢回包、本地无 orderID 即宕机重启
	plan2, intent2, err := trRestartA.PlanAndReserveIntent("acc1", "map1", "sx-ord-1", "tok1", "fp-shot2-lost-resp", asks, 0.19, 15.0, cfg, now.Add(3*time.Second))
	if err != nil || plan2.Action != HedgeNormal || intent2 == nil || math.Abs(intent2.RequestedShares-40) > 1e-6 {
		t.Fatalf("plan2 failed: plan=%+v intent=%+v err=%v", plan2, intent2, err)
	}

	// 进程再次重启，查交易所无法唯一核实 fp-shot2-lost-resp -> 必须置 UNKNOWN 且 dispatchable=0（绝不自动重发！）
	trRestartB, err := NewHedgeTracker(storePath)
	if err != nil {
		t.Fatalf("reload tracker B: %v", err)
	}
	recsB, err := trRestartB.ReconcileOnRestart(func(it HedgeIntent) (string, float64, float64, bool, bool) {
		return "", 0, 0, false, false // 无法唯一核实
	}, now.Add(4*time.Second))
	if err != nil || len(recsB) != 1 {
		t.Fatalf("restart B unexpected: %+v err=%v", recsB, err)
	}
	if math.Abs(recsB[0].ConfirmedDeficitShares-40) > 1e-6 || recsB[0].DispatchableDeficitShares > 1e-6 || recsB[0].UnknownIntentsCount != 1 {
		t.Fatalf("restart B must report confirmed=40, dispatchable=0, unknown=1; got %+v", recsB[0])
	}
}

// E2E-3: 同一订单连续两次 30 份碎单抵扣 + 分支 3（凑单超损且 SX 裸露 > $3 -> 停挂+保留风险+告警）
func TestE2E3_ConsecutiveDustFillsAndHighExposureBranch(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.PolyFirstHedgeSlippage = 0.0 // 按 0.02 测试低价碎单场景
	cfg.DustRoundupMaxExtraUSDC = 0.50
	cfg.DustRoundupMaxLossUSDC = 0.20
	cfg.DustMaxUnhedgedLossUSDC = 3.0

	tr, err := NewHedgeTracker("")
	if err != nil {
		t.Fatalf("new memory tracker: %v", err)
	}
	asks := []PriceLevel{{Price: 0.02, Size: 5000}}

	// 第一笔部分成交 30 份 @ SX 0.94 (本金 $28.20)，Poly 0.02 理论需 $0.60 < $1 -> 分支 1 凑 $1.01 买 50.5 份（额外 $0.42 <= $0.50）
	_, _ = tr.RecordSXConfirmedFill("acc1", "map-low", "tok-02", "fill-a", 30, 28.20)
	planA, intentA, err := tr.PlanAndReserveIntent("acc1", "map-low", "sx-low", "tok-02", "fp-a", asks, 0.02, 15.0, cfg, now)
	if err != nil || planA.Action != HedgeRoundup || intentA == nil {
		t.Fatalf("expected ROUNDUP for first 30-share dust fill, got plan=%+v err=%v", planA, err)
	}
	if intentA.MakerAmountUSDC < 1.01-1e-9 || math.Abs(intentA.RequestedShares-50.5) > 1e-6 {
		t.Fatalf("expected 50.5 shares ($1.01), got %+v", intentA)
	}
	// 第一笔确认全成 50.5 份，此时手头多出 20.5 份 Poly 库存
	_ = tr.UpdateIntentResult("fp-a", "poly-a", IntentTerminal, 50.5, 1.01, now.Add(time.Second))

	// 第二笔继续成交 30 份 -> 累计 SX=60，Poly=50.5 -> 净缺口仅 9.5 份（Poly $0.19），凑 $1.01 额外需 $0.82 > $0.50 且 SX 裸露 9.5*0.94=$8.93 > $3
	// -> 绝不再次凑 $1.01 重复超买，而是触发分支 3：HALT_AND_ESCALATE！
	_, _ = tr.RecordSXConfirmedFill("acc1", "map-low", "tok-02", "fill-b", 30, 28.20)
	defB := tr.DeficitFor("acc1", "tok-02")
	if math.Abs(defB.ConfirmedDeficitShares-9.5) > 1e-6 {
		t.Fatalf("expected net deficit 9.5 after 20.5 carryover, got %+v", defB)
	}
	planB, intentB, err := tr.PlanAndReserveIntent("acc1", "map-low", "sx-low", "tok-02", "fp-b", asks, 0.02, 15.0, cfg, now.Add(2*time.Second))
	if err != nil || intentB != nil || planB.Action != HedgeHaltAndEscalate || !planB.ShouldHaltDirection {
		t.Fatalf("expected Branch 3 HALT_AND_ESCALATE (no duplicate $1.01 roundup), got plan=%+v intent=%+v err=%v", planB, intentB, err)
	}
	if !tr.DeficitFor("acc1", "tok-02").HaltedForEscalation {
		t.Fatalf("expected direction marked halted for escalation")
	}

	// 验证分支 2（小本金 <= $3）：2 份 @ SX 0.80 ($1.60)、Poly 0.05 ($0.10)，凑 $1.01 额外需 $0.91 > $0.50 -> 进受控碎单池且不计全局熔断
	_, _ = tr.RecordSXConfirmedFill("acc1", "map-small", "tok-05", "fill-s", 2, 1.60)
	planS, intentS, err := tr.PlanAndReserveIntent("acc1", "map-small", "sx-s", "tok-05", "fp-s", []PriceLevel{{Price: 0.05, Size: 500}}, 0.05, 15.0, cfg, now)
	if err != nil || intentS != nil || planS.Action != HedgeDustPool || planS.ShouldCountHedgeFail {
		t.Fatalf("expected Branch 2 DUST_POOL with ShouldCountHedgeFail=false, got plan=%+v err=%v", planS, err)
	}
}

// E2E-4: 订单流先到/成交流丢失 + 旧快照不倒灌 + 撤销终态重启重放不重冻 + 并发预留 wallet*0.85 - reserved
func TestE2E4_OrderConservationReplayAndAtomicLedger(t *testing.T) {
	// 子用例 A：四项守恒状态机 + 乱序快照 + 撤销确认 + 重启重放
	osm := NewOrderStateMachine("sx-1", 0.50, 0, 30.0) // 60 份 * $0.50 = $30.00
	ledger := NewReservationLedger(500, 100, 0.85, 1.0, 200, 200)

	if ok, reason := ledger.TryReservePlace("slot1", "map1", 30.0, 24.0); !ok {
		t.Fatalf("reserve slot1 failed: %s", reason)
	}
	ledger.PromotePlaceToResting("slot1", "sx-1")

	// 1. orders_v3 先报告剩余 $20（40 份），fills_v3 丢包未到 -> resting=$20, vanished=$10（严禁释放！）
	c1 := osm.OnOrderUpdate(20.0)
	if math.Abs(c1.RestingStakeUSDC-20.0) > 1e-6 || math.Abs(c1.VanishedStakeUSDC-10.0) > 1e-6 {
		t.Fatalf("expected resting=20 vanished=10, got %+v", c1)
	}
	// 2. 乱序旧快照 rem=$29（58 份）到达 -> 必须忽略，不倒灌！
	c2 := osm.OnOrderUpdate(29.0)
	if math.Abs(c2.RestingStakeUSDC-20.0) > 1e-6 || math.Abs(c2.VanishedStakeUSDC-10.0) > 1e-6 {
		t.Fatalf("stale snapshot corrupted state: %+v", c2)
	}
	ledger.SyncOrderConservation("sx-1", c2, 0)
	ls1 := ledger.Snapshot()
	if math.Abs(ls1.RestingSX-20.0) > 1e-6 || math.Abs(ls1.VanishedOrCancelSX-10.0) > 1e-6 || math.Abs(ls1.TotalSXReservedUSDC-30.0) > 1e-6 {
		t.Fatalf("vanished stake must stay frozen in ledger: %+v", ls1)
	}

	// 3. 定时对账补回 $10（20 份）成交 -> vanished 归 0，转入 confirmedFilled -> pendingHedge，零双扣
	applied, c3 := osm.OnFill("reconcile-fill-1", 10.0, 20.0)
	if !applied || math.Abs(c3.RestingStakeUSDC-20.0) > 1e-6 || math.Abs(c3.ConfirmedFilledStakeUSDC-10.0) > 1e-6 || c3.VanishedStakeUSDC > 1e-6 {
		t.Fatalf("expected resting=20 confirmed=10 vanished=0, got %+v", c3)
	}
	// 重复推送同 fillID 必须幂等
	if dup, _ := osm.OnFill("reconcile-fill-1", 10.0, 20.0); dup {
		t.Fatalf("duplicate fillID must be ignored")
	}
	ledger.SyncOrderConservation("sx-1", c3, 10.0)
	ledger.RecordSettledHedge("sx-1", "map1", 10.0, 18.0)

	// 4. 余量 $20（40 份）撤销确认（交易所核实总成交为 $10）-> confirmedCancelled=$20, vanished=0
	c4 := osm.OnCancelConfirmed(10.0)
	if math.Abs(c4.ConfirmedCancelledStakeUSDC-20.0) > 1e-6 || c4.RestingStakeUSDC > 1e-6 || c4.VanishedStakeUSDC > 1e-6 {
		t.Fatalf("expected confirmedCancelled=20 resting=0 vanished=0, got %+v", c4)
	}
	ledger.SyncOrderConservation("sx-1", c4, 0)
	lsAfterCancel := ledger.Snapshot()
	if lsAfterCancel.TotalSXReservedUSDC > 1e-6 || lsAfterCancel.RawPolyReservedUSDC > 1e-6 {
		t.Fatalf("expected all reservation released once after cancel+settle, got %+v", lsAfterCancel)
	}

	// 5. 模拟重启 JSON 序列化重放 -> vanished 仍为 0，绝不重冻
	rawJSON, err := json.Marshal(osm)
	if err != nil {
		t.Fatalf("marshal osm: %v", err)
	}
	var replayed OrderStateMachine
	if err := json.Unmarshal(rawJSON, &replayed); err != nil {
		t.Fatalf("unmarshal osm: %v", err)
	}
	cReplay := replayed.Snapshot()
	if math.Abs(cReplay.ConfirmedCancelledStakeUSDC-20.0) > 1e-6 || cReplay.VanishedStakeUSDC > 1e-6 || cReplay.RestingStakeUSDC > 1e-6 {
		t.Fatalf("replayed state must keep vanished=0 confirmedCancelled=20, got %+v", cReplay)
	}

	// 子用例 B：三槽位并发预留 + wallet*0.85 - reserved 精确验算（$100 * 0.85 = $85，两笔 $40 后仅剩 $5，应急缓冲 $15 不可被普通挂单占用）
	l2 := NewReservationLedger(500, 100, 0.85, 1.0, 500, 500)
	if ok, _ := l2.TryReservePlace("s1", "m1", 50, 40); !ok {
		t.Fatalf("slot1 reserve $40 should succeed")
	}
	if ok, _ := l2.TryReservePlace("s2", "m2", 50, 40); !ok {
		t.Fatalf("slot2 reserve $40 should succeed")
	}
	s2 := l2.Snapshot()
	if math.Abs(s2.NormalFreePolyUSDC-5.0) > 1e-6 {
		t.Fatalf("expected normal free poly = 100*0.85 - 80 = $5.00, got %.4f", s2.NormalFreePolyUSDC)
	}
	if math.Abs(s2.EmergencyBufferPoly-20.0) > 1e-6 {
		t.Fatalf("expected raw remaining poly (incl $15 emergency buffer) = $20.00, got %.4f", s2.EmergencyBufferPoly)
	}
	if ok, _ := l2.TryReservePlace("s3", "m3", 50, 40); ok {
		t.Fatalf("slot3 reserve $40 must fail when only $5 normal poly free")
	}
	if ok, _ := l2.TryReservePlace("s3", "m3", 10, 5); !ok {
		t.Fatalf("slot3 reserve $5 within remaining normal free should succeed")
	}
}

// Phase 1: 双链独立现金约束、多档遍历正反例、分离迟滞防抖（纯份额迟滞 vs $35 金额底线 vs 滚球急撤/急缩）
func TestPhase1_MultiLevelAndHysteresis(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.PreMaxQuoteShares = 80
	cfg.PreMaxSXStakeUSDC = 80
	cfg.PreMaxPolyHedgeUSDC = 80
	cfg.LiveMaxQuoteShares = 60
	cfg.LiveMaxSXStakeUSDC = 60
	cfg.LiveMaxPolyHedgeUSDC = 60
	cfg.MinPolyDepthUSDC = 50
	cfg.PolyBookMaxWalkPrice = 0.015

	// 1. 双链独立现金约束：SX $500, Poly $15, polyAsk=0.65 -> polyFree = 15*0.85 = $12.75 -> 最多 ~19 份
	snapHigh := BookSnapshot{
		TokenID:   "tok-65",
		BestBid:   0.63,
		BestAsk:   0.65,
		BestAskSz: 500,
		Asks:      []PriceLevel{{Price: 0.65, Size: 500}},
		UpdatedAt: now,
	}
	qCash, _ := SelectDesiredQuote(snapHigh, HardCapInput{
		IsLive:              false,
		RemainingBudgetUSDC: 500,
		SXWalletUSDC:        500,
		PolyWalletUSDC:      15,
	}, cfg)
	if !qCash.Valid || qCash.BucketShares > 15 || qCash.SignedPoly.MakerAmountUSDC > 15*0.85+1e-9 {
		t.Fatalf("expected poly cash cap <= $12.75 (bucket <= 15), got %+v", qCash)
	}

	// 2. 多档反例：Ask1=0.18(200份=$36<$50) + Ask2=0.20(超出 0.18+0.015) -> 必须拒挂
	snapReject := BookSnapshot{
		TokenID:   "tok-rej",
		BestBid:   0.16,
		BestAsk:   0.18,
		BestAskSz: 200,
		Asks: []PriceLevel{
			{Price: 0.18, Size: 200},
			{Price: 0.20, Size: 1000},
		},
		UpdatedAt: now,
	}
	qRej, _ := SelectDesiredQuote(snapReject, HardCapInput{
		RemainingBudgetUSDC: 500, SXWalletUSDC: 500, PolyWalletUSDC: 500,
	}, cfg)
	if qRej.Valid {
		t.Fatalf("Ask1=$36<$50 and Ask2 out of walk range MUST reject, got %+v", qRej)
	}

	// 3. 多档正例 A：Ask1=0.18(300份=$54) + Ask2=0.20(1000份) -> 25/60 份单靠 Ask1，绑定 0.19 不被 Ask2 拖累
	snapTop1 := BookSnapshot{
		TokenID:   "tok-top1",
		BestBid:   0.16,
		BestAsk:   0.18,
		BestAskSz: 300,
		Asks: []PriceLevel{
			{Price: 0.18, Size: 300},
			{Price: 0.20, Size: 1000},
		},
		UpdatedAt: now,
	}
	qTop1, _ := SelectDesiredQuote(snapTop1, HardCapInput{
		RemainingBudgetUSDC: 500, SXWalletUSDC: 500, PolyWalletUSDC: 500,
	}, cfg)
	if !qTop1.Valid || qTop1.UsedMultiLevel || math.Abs(qTop1.PolyMaxSignPrice-0.19) > 1e-9 {
		t.Fatalf("expected top1-only quote bound at 0.19, got %+v", qTop1)
	}

	// 4. 多档正例 B：Ask1=0.18(20份) + Ask2=0.19(500份=$95) -> 跨档绑定 polyMaxSignPrice=0.19
	snapMulti := BookSnapshot{
		TokenID:   "tok-multi",
		BestBid:   0.16,
		BestAsk:   0.18,
		BestAskSz: 20,
		Asks: []PriceLevel{
			{Price: 0.18, Size: 20},
			{Price: 0.19, Size: 500},
		},
		UpdatedAt: now,
	}
	qMulti, _ := SelectDesiredQuote(snapMulti, HardCapInput{
		RemainingBudgetUSDC: 500, SXWalletUSDC: 500, PolyWalletUSDC: 500,
	}, cfg)
	if !qMulti.Valid || !qMulti.UsedMultiLevel || math.Abs(qMulti.PolyMaxSignPrice-0.19) > 1e-9 || qMulti.BucketShares < 25 {
		t.Fatalf("expected multi-level bound at 0.19, got %+v", qMulti)
	}

	// 5. 迟滞子用例 A：关闭美元门槛，赛前最小桶 6 份，深度 15 份（2.5x，新单 desired 无效）-> 必须 Noop；11 份（<2.0x）-> Urgent Cancel
	cfgNoUSDC := cfg
	cfgNoUSDC.MinPolyDepthUSDC = 0
	holdIn := HardCapInput{IsLive: false, RemainingBudgetUSDC: 500, SXWalletUSDC: 500, PolyWalletUSDC: 500}
	active6 := &ActiveQuoteView{Price: 0.44, Shares: 6, StakeUSDC: 2.64, PolyMaxSignPrice: 0.51, PlacedAt: now.Add(-time.Minute)}
	snap15 := BookSnapshot{TokenID: "t", BestBid: 0.48, BestAsk: 0.50, BestAskSz: 15, Asks: []PriceLevel{{Price: 0.50, Size: 15}}, UpdatedAt: now}
	des15, _ := SelectDesiredQuote(snap15, holdIn, cfgNoUSDC)
	if des15.Valid {
		t.Fatalf("expected no new entry at 15 shares (2.5x < 3x)")
	}
	dHold := DecideQuoteAction(active6, des15, snap15, holdIn, true, "", now, cfgNoUSDC)
	if dHold.Action != ActionNoop {
		t.Fatalf("hysteresis hold zone (2.5x) MUST return ActionNoop even when desired invalid; got %+v", dHold)
	}
	snap11 := BookSnapshot{TokenID: "t", BestBid: 0.48, BestAsk: 0.50, BestAskSz: 11, Asks: []PriceLevel{{Price: 0.50, Size: 11}}, UpdatedAt: now}
	des11, _ := SelectDesiredQuote(snap11, holdIn, cfgNoUSDC)
	dUrg := DecideQuoteAction(active6, des11, snap11, holdIn, true, "", now, cfgNoUSDC)
	if dUrg.Action != ActionCancel || !dUrg.Urgent {
		t.Fatalf("below 2.0x urgent floor must return Urgent Cancel; got %+v", dUrg)
	}

	// 6. 迟滞子用例 B：启用默认 $50 美元门槛（持有底线 $35）：
	//    6 份 @ 0.50，深度 15 份（$7.5 < $35）-> Urgent Cancel；
	//    60 份 @ 0.50，深度 150 份（2.5x 且 $75 >= $35）-> Noop。
	des15USD, _ := SelectDesiredQuote(snap15, holdIn, cfg)
	dUSDUrg := DecideQuoteAction(active6, des15USD, snap15, holdIn, true, "", now, cfg)
	if dUSDUrg.Action != ActionCancel || !dUSDUrg.Urgent {
		t.Fatalf("default $50 threshold ($35 hold floor) with $7.5 depth must Urgent Cancel; got %+v", dUSDUrg)
	}
	active60 := &ActiveQuoteView{Price: 0.44, Shares: 60, StakeUSDC: 26.4, PolyMaxSignPrice: 0.51, PlacedAt: now.Add(-time.Minute)}
	snap150 := BookSnapshot{TokenID: "t", BestBid: 0.48, BestAsk: 0.50, BestAskSz: 150, Asks: []PriceLevel{{Price: 0.50, Size: 150}}, UpdatedAt: now}
	des150, _ := SelectDesiredQuote(snap150, holdIn, cfg)
	d60Hold := DecideQuoteAction(active60, des150, snap150, holdIn, true, "", now, cfg)
	if d60Hold.Action != ActionNoop {
		t.Fatalf("60 shares at 150 depth (2.5x, $75 >= $35) must stay ActionNoop; got %+v", d60Hold)
	}

	// 7. 迟滞子用例 C（滚球 [2.0x, 4.0x) + 区分急撤与急缩）：
	//    25 份 @ 0.50，深度 75（3.0x, $37.5 >= $35）-> Noop；深度 48（$24 < $35 且无合法新桶）-> Urgent Cancel；
	//    60 份 @ 0.50，深度 110（1.83x < 2.0x，但 $55 >= $50 且 25 份*4=100 可行）-> Urgent Replace 缩到 25 份。
	liveIn := HardCapInput{IsLive: true, RemainingBudgetUSDC: 500, SXWalletUSDC: 500, PolyWalletUSDC: 500}
	activeLive25 := &ActiveQuoteView{Price: 0.42, Shares: 25, StakeUSDC: 10.5, PolyMaxSignPrice: 0.51, PlacedAt: now.Add(-time.Minute)}
	snap75 := BookSnapshot{TokenID: "t", BestBid: 0.48, BestAsk: 0.50, BestAskSz: 75, Asks: []PriceLevel{{Price: 0.50, Size: 75}}, UpdatedAt: now}
	des75, _ := SelectDesiredQuote(snap75, liveIn, cfg)
	if d := DecideQuoteAction(activeLive25, des75, snap75, liveIn, true, "", now, cfg); d.Action != ActionNoop {
		t.Fatalf("live 25 shares at 75 depth (3.0x in [2,4), $37.5 >= $35) must Noop; got %+v", d)
	}
	snap48 := BookSnapshot{TokenID: "t", BestBid: 0.48, BestAsk: 0.50, BestAskSz: 48, Asks: []PriceLevel{{Price: 0.50, Size: 48}}, UpdatedAt: now}
	des48, _ := SelectDesiredQuote(snap48, liveIn, cfg)
	if d := DecideQuoteAction(activeLive25, des48, snap48, liveIn, true, "", now, cfg); d.Action != ActionCancel || !d.Urgent {
		t.Fatalf("live 25 shares at 48 depth ($24 < $35, no valid new bucket) must Urgent Cancel; got %+v", d)
	}
	activeLive60 := &ActiveQuoteView{Price: 0.42, Shares: 60, StakeUSDC: 25.2, PolyMaxSignPrice: 0.51, PlacedAt: now.Add(-time.Minute)}
	snap110 := BookSnapshot{TokenID: "t", BestBid: 0.48, BestAsk: 0.50, BestAskSz: 110, Asks: []PriceLevel{{Price: 0.50, Size: 110}}, UpdatedAt: now}
	des110, _ := SelectDesiredQuote(snap110, liveIn, cfg)
	if !des110.Valid || des110.BucketShares != 25 {
		t.Fatalf("expected live desired shrink bucket=25 at 110 depth ($55), got %+v", des110)
	}
	if d := DecideQuoteAction(activeLive60, des110, snap110, liveIn, true, "", now, cfg); d.Action != ActionReplace || !d.Urgent {
		t.Fatalf("live 60 shares at 110 depth (1.83x < 2x) with valid 25-share bucket must Urgent Replace; got %+v", d)
	}
}

func TestPostOnlyClampingAndBottleneckReasons(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.PreMaxQuoteShares = 60
	cfg.PreMaxSXStakeUSDC = 60
	cfg.PreMaxPolyHedgeUSDC = 60
	cfg.PreTargetMargin = 0.03
	cfg.SxOddsStep = 0.0025

	// 1. ClampBelowAsk 边界校验
	if got := ClampBelowAsk(0.6800, 0.0025); math.Abs(got-0.6775) > 1e-9 {
		t.Fatalf("exact grid 0.6800 should clamp to 0.6775, got %.6f", got)
	}
	if got := ClampBelowAsk(0.6810, 0.0025); math.Abs(got-0.6800) > 1e-9 {
		t.Fatalf("off-grid 0.6810 should clamp to 0.6800, got %.6f", got)
	}
	if got := ClampBelowAsk(0.6930, 0.0025); math.Abs(got-0.6925) > 1e-9 {
		t.Fatalf("off-grid 0.6930 should clamp to 0.6925, got %.6f", got)
	}

	// 2. PolyAsk=0.25 -> 未钳位安全价约 0.70；SXBestAsk=0.68 -> 贴卖一钳位到 0.6775（不再拒挂）且毛利更高
	snap := BookSnapshot{
		TokenID:   "tok-25",
		BestBid:   0.24,
		BestAsk:   0.25,
		BestAskSz: 500,
		Asks:      []PriceLevel{{Price: 0.25, Size: 500}},
		UpdatedAt: now,
	}
	in := HardCapInput{
		IsLive:              false,
		RemainingBudgetUSDC: 500,
		SXWalletUSDC:        500,
		PolyWalletUSDC:      500,
		SXBestAsk:           0.68,
	}
	q, _ := SelectDesiredQuote(snap, in, cfg)
	if !q.Valid || !q.PostOnlyClamped {
		t.Fatalf("expected valid PostOnlyClamped quote, got %+v", q)
	}
	if math.Abs(q.SXPrice-0.6775) > 1e-9 {
		t.Fatalf("expected clamped SXPrice=0.6775, got %.6f", q.SXPrice)
	}
	if q.WorstUnitProfit <= cfg.PreTargetMargin {
		t.Fatalf("clamped lower bid must yield strictly higher worst profit than target: %.6f vs %.6f", q.WorstUnitProfit, cfg.PreTargetMargin)
	}

	// 3. 活跃挂单价 >= SXBestAsk 且有合法钳位新单 -> Urgent Replace (active_post_only_reprice)
	active := &ActiveQuoteView{Price: 0.685, Shares: q.SXShares, StakeUSDC: q.SXStakeUSDC, PolyMaxSignPrice: q.PolyMaxSignPrice, PlacedAt: now.Add(-time.Minute)}
	dRep := DecideQuoteAction(active, q, snap, in, true, "", now, cfg)
	if dRep.Action != ActionReplace || !dRep.Urgent || dRep.Reason != "active_post_only_reprice" {
		t.Fatalf("expected urgent active_post_only_reprice, got %+v", dRep)
	}

	// 4. SXBestAsk=0.02 无法继续下移 -> 拒挂 post_only_would_cross，已有挂单 Urgent Cancel
	inLow := in
	inLow.SXBestAsk = 0.02
	qLow, _ := SelectDesiredQuote(snap, inLow, cfg)
	if qLow.Valid || qLow.Reason != "post_only_would_cross" {
		t.Fatalf("expected post_only_would_cross at SXBestAsk=0.02, got %+v", qLow)
	}
	dCan := DecideQuoteAction(active, qLow, snap, inLow, true, "", now, cfg)
	if dCan.Action != ActionCancel || !dCan.Urgent || dCan.Reason != "active_post_only_would_cross" {
		t.Fatalf("expected urgent cancel when cannot clamp below 0.02, got %+v", dCan)
	}

	// 5. 资金耗尽时返回明确瓶颈原因 sx_cash_low / poly_cash_low
	inNoSX := in
	inNoSX.SXReservedUSDC = 500 * 0.85
	qNoSX, _ := SelectDesiredQuote(snap, inNoSX, cfg)
	if qNoSX.Valid || qNoSX.Reason != "sx_cash_low" {
		t.Fatalf("expected sx_cash_low when SX cash exhausted, got %+v", qNoSX)
	}
	inNoPoly := in
	inNoPoly.PolyReservedUSDC = 500 * 0.85
	qNoPoly, _ := SelectDesiredQuote(snap, inNoPoly, cfg)
	if qNoPoly.Valid || qNoPoly.Reason != "poly_cash_low" {
		t.Fatalf("expected poly_cash_low when Poly cash exhausted, got %+v", qNoPoly)
	}
}
