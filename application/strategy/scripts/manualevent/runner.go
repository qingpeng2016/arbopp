package manualevent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"go.uber.org/zap"
)

const TaskName = "manual_event_replay"

const (
	statusSuccess = "success"
	statusFailure = "failure"
	statusPending = "pending"
)

// Runner consumes manually inserted events and executes the production order
// decision function with deterministic simulated exchange responses.
type Runner struct {
	repo repository.BacktestManualEventRepo
}

func NewRunner(repo repository.BacktestManualEventRepo) *Runner { return &Runner{repo: repo} }

type eventPayload struct {
	Qty             float64 `json:"qty"`
	MaxCost         float64 `json:"max_cost"`
	FBPrice         float64 `json:"fb_price"`
	PolyAsk         float64 `json:"poly_ask"`
	FBResult        string  `json:"fb_result"`
	PolyResult      string  `json:"poly_result"`
	FBBuyYes        *bool   `json:"fb_buy_yes"`
	PolyBuyYes      *bool   `json:"poly_buy_yes"`
	PolyAskError    string  `json:"poly_ask_error"`
	Threshold       float64 `json:"threshold"`
	FilledPrice     float64 `json:"filled_price"`
	RepairPlatform  string  `json:"repair_platform"`
	RepairThreshold float64 `json:"repair_threshold"`
	RiskReason      string  `json:"risk_reason"`
}

type eventResult struct {
	Branch       string       `json:"branch"`
	FBResult     legResult    `json:"fb_result,omitempty"`
	PolyResult   legResult    `json:"poly_result,omitempty"`
	Calls        []callResult `json:"calls"`
	FBError      string       `json:"fb_error,omitempty"`
	PolyError    string       `json:"poly_error,omitempty"`
	RepairPrice  float64      `json:"repair_price,omitempty"`
	RepairTarget string       `json:"repair_target,omitempty"`
	RepairAction string       `json:"repair_action,omitempty"`
	RiskReason   string       `json:"risk_reason,omitempty"`
}

type legResult struct {
	Pending         bool    `json:"pending"`
	Fill            float64 `json:"fill"`
	OrderedQty      float64 `json:"ordered_qty"`
	PlatformOrderID string  `json:"platform_order_id,omitempty"`
	ClientOrderID   string  `json:"client_order_id,omitempty"`
}

type callResult struct {
	Platform string  `json:"platform"`
	Side     string  `json:"side"`
	Price    float64 `json:"price"`
	Qty      float64 `json:"qty"`
}

type simulatedSender struct {
	payload eventPayload
	calls   []callResult
}

func (s *simulatedSender) Send(side yesno.Side, buyYes bool, px, qty float64) (watchgroup.SendResult, error) {
	platform := appcommon.PlatformPolymarket
	result := s.payload.PolyResult
	if side.Index == 1 {
		platform = appcommon.PlatformFB
		result = s.payload.FBResult
	}
	call := callResult{Platform: platform, Side: "NO", Price: px, Qty: qty}
	if buyYes {
		call.Side = "YES"
	}
	s.calls = append(s.calls, call)
	switch strings.ToLower(strings.TrimSpace(result)) {
	case "", statusSuccess:
		return watchgroup.SendResult{Fill: qty, OrderedQty: qty}, nil
	case statusPending:
		return watchgroup.SendResult{Pending: true, OrderedQty: qty}, nil
	case statusFailure:
		return watchgroup.SendResult{OrderedQty: qty}, errors.New(platform + " simulated order failure")
	default:
		return watchgroup.SendResult{OrderedQty: qty}, fmt.Errorf("unsupported simulated result %q for %s", result, platform)
	}
}

func (s *simulatedSender) Flatten(yesno.Side, bool, float64, float64) {}

func (s *simulatedSender) LatestPolyAsk(string) (float64, float64, error) {
	if strings.TrimSpace(s.payload.PolyAskError) != "" {
		return 0, 0, errors.New(s.payload.PolyAskError)
	}
	return s.payload.PolyAsk, 0, nil
}

func (r *Runner) Run(ctx context.Context) {
	if r == nil || r.repo == nil {
		return
	}
	if err := r.repo.RequeueStale(ctx, time.Now().UTC().Add(-10*time.Minute)); err != nil {
		notification.SendErrorLog(ctx, "manual_event_replay-requeue-failed", zap.Error(err))
	}
	events, err := r.repo.ListPending(ctx, 20)
	if err != nil {
		notification.SendErrorLog(ctx, "manual_event_replay-list-failed", zap.Error(err))
		return
	}
	for _, event := range events {
		if event == nil {
			continue
		}
		claimed, claimErr := r.repo.Claim(ctx, event.ID)
		if claimErr != nil {
			notification.SendErrorLog(ctx, "manual_event_replay-claim-failed", zap.Uint("event_id", event.ID), zap.Error(claimErr))
			continue
		}
		if !claimed {
			continue
		}
		result, executeErr := execute(event)
		if executeErr != nil {
			_ = r.repo.Update(ctx, event.ID, map[string]interface{}{
				"status":     entity.ManualEventFailed,
				"error_text": trimError(executeErr.Error(), 1024),
			})
			logger.InfoZ(ctx, "manual_event_replay-failed", zap.Uint("event_id", event.ID), zap.Error(executeErr))
			continue
		}
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			_ = r.repo.Update(ctx, event.ID, map[string]interface{}{
				"status":     entity.ManualEventFailed,
				"error_text": trimError(marshalErr.Error(), 1024),
			})
			continue
		}
		if updateErr := r.repo.Update(ctx, event.ID, map[string]interface{}{
			"status":     entity.ManualEventCompleted,
			"result":     string(encoded),
			"error_text": "",
		}); updateErr != nil {
			notification.SendErrorLog(ctx, "manual_event_replay-update-failed", zap.Uint("event_id", event.ID), zap.Error(updateErr))
		}
	}
}

func execute(event *entity.BacktestManualEvent) (eventResult, error) {
	if event == nil {
		return eventResult{}, errors.New("manual event is nil")
	}
	var payload eventPayload
	if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
		return eventResult{}, fmt.Errorf("invalid event payload: %w", err)
	}
	eventType := strings.ToUpper(strings.TrimSpace(event.EventType))
	if strings.Contains(eventType, "RISK") || strings.TrimSpace(payload.RiskReason) != "" {
		return eventResult{Branch: "RISK_BLOCKED", RiskReason: strings.TrimSpace(payload.RiskReason)}, nil
	}
	if strings.Contains(eventType, "LEG_REPAIR") {
		return executeRepair(payload)
	}
	return executeOrderFlow(eventType, payload)
}

func executeOrderFlow(eventType string, payload eventPayload) (eventResult, error) {
	if strings.Contains(eventType, "FB_FAILURE") || strings.Contains(eventType, "FB_FAILED") {
		payload.FBResult = statusFailure
	}
	if strings.Contains(eventType, "FB_PENDING") {
		payload.FBResult = statusPending
	}
	if strings.Contains(eventType, "POLY_FAILURE") || strings.Contains(eventType, "POLY_FAILED") {
		payload.PolyResult = statusFailure
	}
	if strings.Contains(eventType, "POLY_PENDING") {
		payload.PolyResult = statusPending
	}
	askLimitEvent := strings.Contains(eventType, "ASK_LIMIT")
	if payload.Qty <= 0 {
		payload.Qty = 1
	}
	if payload.MaxCost <= 0 {
		payload.MaxCost = 1.01
	}
	if payload.FBPrice <= 0 {
		payload.FBPrice = 0.4
	}
	if payload.PolyAsk <= 0 {
		payload.PolyAsk = 0.6
	}
	if askLimitEvent && payload.PolyAsk < payload.MaxCost-payload.FBPrice {
		payload.PolyAsk = payload.MaxCost - payload.FBPrice + 0.01
	}
	if payload.FBResult == "" {
		payload.FBResult = statusSuccess
	}
	if payload.PolyResult == "" {
		payload.PolyResult = statusSuccess
	}
	fbBuyYes, polyBuyYes := true, false
	if payload.FBBuyYes != nil {
		fbBuyYes = *payload.FBBuyYes
	}
	if payload.PolyBuyYes != nil {
		polyBuyYes = *payload.PolyBuyYes
	}
	sender := &simulatedSender{payload: payload}
	fb := yesno.ExecSide{Side: yesno.Side{Index: 1, YesPx: payload.FBPrice, NoPx: payload.FBPrice}, Platform: appcommon.PlatformFB, YesToken: "fb-yes", NoToken: "fb-no"}
	poly := yesno.ExecSide{Side: yesno.Side{Index: 2, YesPx: payload.PolyAsk, NoPx: payload.PolyAsk}, Platform: appcommon.PlatformPolymarket, YesToken: "poly-yes", NoToken: "poly-no"}
	result := eventResult{}
	var errA, errB error
	fbResult, polyResult := watchgroup.SendResult{}, watchgroup.SendResult{}
	fbResult, polyResult, errA, errB = yesno.Fire(sender, fb, poly, fbBuyYes, polyBuyYes, payload.Qty, payload.MaxCost)
	result.FBResult = toLegResult(fbResult)
	result.PolyResult = toLegResult(polyResult)
	result.Calls = sender.calls
	result.FBError = errorString(errA)
	result.PolyError = errorString(errB)
	switch {
	case len(sender.calls) == 1 && !yesno.IsPolyAskLimitError(errB):
		result.Branch = "FB_FAILED_OR_PENDING_POLY_NOT_SENT"
	case len(sender.calls) == 1 && yesno.IsPolyAskLimitError(errB):
		result.Branch = "FB_SUCCESS_POLY_BLOCKED_BY_ASK_LIMIT"
	case len(sender.calls) == 2 && result.PolyError != "":
		result.Branch = "FB_SUCCESS_POLY_FAILED"
		if payload.RepairThreshold <= 0 {
			payload.RepairThreshold = 0.99
		}
		if repairPrice := payload.RepairThreshold - payload.FBPrice; repairPrice > 0 && repairPrice < 1 {
			result.Branch = "FB_SUCCESS_POLY_FAILED_LEG_REPAIR_READY"
			result.RepairPrice = repairPrice
			result.RepairTarget = appcommon.PlatformPolymarket
			result.RepairAction = "POST_ONLY"
		}
	case len(sender.calls) == 2 && result.PolyResult.Pending:
		result.Branch = "FB_SUCCESS_POLY_PENDING"
	case len(sender.calls) == 2:
		result.Branch = "FB_SUCCESS_POLY_SUCCESS"
	default:
		result.Branch = "ORDER_FLOW_COMPLETED"
	}
	return result, nil
}

func toLegResult(result watchgroup.SendResult) legResult {
	return legResult{
		Pending: result.Pending, Fill: result.Fill, OrderedQty: result.OrderedQty,
		PlatformOrderID: result.PlatformOrderID, ClientOrderID: result.ClientOrderID,
	}
}

func executeRepair(payload eventPayload) (eventResult, error) {
	if payload.Threshold <= 0 {
		payload.Threshold = 0.99
	}
	if payload.FilledPrice <= 0 || payload.FilledPrice >= 1 {
		return eventResult{}, fmt.Errorf("filled_price must be between 0 and 1")
	}
	price := payload.Threshold - payload.FilledPrice
	if price <= 0 || price >= 1 || math.IsNaN(price) {
		return eventResult{}, fmt.Errorf("repair price %.8f is outside (0,1)", price)
	}
	return eventResult{Branch: "LEG_REPAIR_PRICE_READY", RepairPrice: price, RepairTarget: strings.TrimSpace(payload.RepairPlatform)}, nil
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func trimError(value string, max int) string {
	if len(value) <= max {
		return value
	}
	return value[:max]
}
