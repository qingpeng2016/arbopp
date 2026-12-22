package distributed

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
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

// OpportunityStore links the initiator's placeholder and complete opportunity row.
type OpportunityStore struct {
	Repo persistentrepo.ArbBinaryOpportunityRepo
}

func (p OpportunityStore) Reserve(ctx context.Context, mapKey, arbOppNo, arbID, oppKind string) (uint, error) {
	if p.Repo == nil {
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
	ext := yesno.ExtDataJSON(nil, map[string]any{
		"arb_id":    arbID,
		"fire_stub": true,
		"node":      strings.ToUpper(strings.TrimSpace(conf.GetRunNode())),
	})
	row := &persistententity.ArbBinaryOpportunity{
		ArbOppNo: arbOppNo, OppKind: oppKind, MapKey: &mapKey,
		Leg1Info: emptyLegJSON, Leg1OrderBooks: emptyLegJSON,
		Leg2Info: emptyLegJSON, Leg2OrderBooks: emptyLegJSON,
		Leg3Info: emptyLegJSON, Leg3OrderBooks: emptyLegJSON,
		TotalCost:     decimal.Zero,
		ProfitSpace:   decimal.Zero,
		ThresholdKey:  thresholdKeyMaxCost,
		BookUpdatedAt: &now, SnapshotAt: now, SnapshotAtMs: now.UnixMilli(),
		ExtData: &ext,
	}
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := p.Repo.BatchCreate(runCtx, nil, []*persistententity.ArbBinaryOpportunity{row}); err != nil {
		return 0, err
	}
	return row.ID, nil
}

func (p OpportunityStore) waitArbOppIDByFireArbID(ctx context.Context, mapKey, arbID string, maxWait time.Duration) uint {
	if p.Repo == nil || maxWait <= 0 {
		return 0
	}
	arbID = strings.TrimSpace(arbID)
	mapKey = strings.TrimSpace(mapKey)
	if arbID == "" || mapKey == "" {
		return 0
	}
	deadline := time.Now().Add(maxWait)
	for {
		id, err := p.Repo.FindIDByFireArbID(ctx, mapKey, arbID)
		if err == nil && id > 0 {
			return id
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	id, _ := p.Repo.FindIDByFireArbID(ctx, mapKey, arbID)
	return id
}

func (p OpportunityStore) waitArbOppIDByNo(ctx context.Context, arbOppNo string, maxWait time.Duration) uint {
	if p.Repo == nil || maxWait <= 0 {
		return 0
	}
	arbOppNo = strings.TrimSpace(arbOppNo)
	if arbOppNo == "" {
		return 0
	}
	deadline := time.Now().Add(maxWait)
	for {
		id, err := p.Repo.FindIDByArbOppNo(ctx, arbOppNo)
		if err == nil && id > 0 {
			return id
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	id, _ := p.Repo.FindIDByArbOppNo(ctx, arbOppNo)
	return id
}

func (p OpportunityStore) Resolve(ctx context.Context, mapKey, arbOppNo, extData string, maxWait time.Duration) uint {
	if no := strings.TrimSpace(arbOppNo); no != "" {
		if id := p.waitArbOppIDByNo(ctx, no, maxWait); id > 0 {
			return id
		}
	}
	if aid := yesno.ArbOppNoFrom("", extData); aid != "" {
		return p.waitArbOppIDByFireArbID(ctx, mapKey, aid, maxWait)
	}
	return 0
}

type InboundOrders struct {
	OppRepo          persistentrepo.ArbBinaryOpportunityRepo
	OrderRepo        persistentrepo.ArbBinaryOrderRepo
	MonitorOrderRepo persistentrepo.MonitorOrderRepo
	OnOrdersWritten  func(mapKey string)
	SimOrders        bool
}

// SaveInboundHedgeAsync 对端 TCP HEDGE 在本机 broker 成交后异步落库（单腿 + 关联 arb_id）。
func SaveInboundHedgeAsync(d InboundOrders, mapKey string, cmd noderelay.HedgeCmd, send watchgroup.SendResult, sendErr error, timeListJSON string) {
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

func saveInboundHedge(ctx context.Context, d InboundOrders, mapKey string, cmd noderelay.HedgeCmd, send watchgroup.SendResult, sendErr error, timeListJSON string) error {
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
	status, errMsg := yesno.OrderStatusFromSend(send.Fill, cmd.Qty, sendErr, send)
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
	tp, ta, tq := yesno.OrderTradeFill(cmd.Px, send.Fill)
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
		StrategyType: strategyType, StrategyMode: persistententity.StrategyModeWSTaker, ArbOppNo: arbOppNo, TimeList: strings.TrimSpace(timeListJSON), MapKey: mapKey, SideNo: sideNo,
		Platform:                strings.ToUpper(strings.TrimSpace(cmd.Platform)),
		PlatformMarketOutcomeID: pmo,
		TokenID:                 tokenID,
		ClientOrderID:           legCID,
		PlatformOrderID:         strings.TrimSpace(send.PlatformOrderID),
		Side:                    side, Action: "BUY",
		Price: decimal.NewFromFloat(cmd.Px).Round(8), Qty: decimal.NewFromFloat(cmd.Qty).Round(8),
		TradePrice: tp, TradeQty: tq, TradeAmount: ta,
		Fee:          decimal.NewFromFloat(send.Fee).Round(8),
		Status:       status,
		OrderTrigger: persistententity.OrderTriggerRelayIn,
		IsSim:        yesno.OrderSimFlag(d.SimOrders, send),
		Node:         strings.ToUpper(strings.TrimSpace(conf.GetRunNode())),
		ErrMsg:       errMsg,
		SentAt:       now,
	}
	if d.SimOrders && d.MonitorOrderRepo != nil {
		monitor := persistententity.MonitorOrder(*ord)
		monitor.IsSim = 1
		if err := d.MonitorOrderRepo.BatchCreate(runCtx, nil, []*persistententity.MonitorOrder{&monitor}); err != nil {
			return err
		}
	} else if err := d.OrderRepo.BatchCreate(runCtx, nil, []*persistententity.ArbBinaryOrder{ord}); err != nil {
		return err
	}
	if d.OnOrdersWritten != nil {
		d.OnOrdersWritten(mapKey)
	}
	return nil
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
