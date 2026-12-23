package manualevent

import (
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestExecuteOrderFlowBranches(t *testing.T) {
	tests := []struct {
		name      string
		eventType string
		payload   string
		branch    string
		calls     int
	}{
		{
			name:    "fb failure does not send poly",
			payload: `{"qty":100,"fb_price":0.4,"poly_ask":0.6,"fb_result":"failure"}`,
			branch:  "FB_FAILED_OR_PENDING_POLY_NOT_SENT",
			calls:   1,
		},
		{
			name:      "fb success sends poly without local ask gate",
			eventType: "FB_SUCCESS_POLY_ASK_LIMIT",
			payload:   `{"qty":100,"max_cost":1.01,"fb_price":0.4}`,
			branch:    "FB_SUCCESS_POLY_SUCCESS",
			calls:     2,
		},
		{
			name:      "poly failure is recorded",
			payload:   `{"qty":100,"max_cost":1.01,"fb_price":0.4,"poly_ask":0.6}`,
			branch:    "FB_SUCCESS_POLY_FAILED_LEG_REPAIR_READY",
			calls:     2,
			eventType: "FB_SUCCESS_POLY_FAILURE",
		},
		{
			name:    "both succeed",
			payload: `{"qty":100,"max_cost":1.01,"fb_price":0.4,"poly_ask":0.6}`,
			branch:  "FB_SUCCESS_POLY_SUCCESS",
			calls:   2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eventType := tt.eventType
			if eventType == "" {
				eventType = "ORDER_FLOW"
			}
			result, err := execute(&entity.BacktestManualEvent{EventType: eventType, Payload: tt.payload})
			if err != nil {
				t.Fatal(err)
			}
			if result.Branch != tt.branch {
				t.Fatalf("branch = %q, want %q", result.Branch, tt.branch)
			}
			if len(result.Calls) != tt.calls {
				t.Fatalf("calls = %d, want %d", len(result.Calls), tt.calls)
			}
		})
	}
}

func TestExecuteRepairPrice(t *testing.T) {
	result, err := execute(&entity.BacktestManualEvent{
		EventType: "LEG_REPAIR_PRICE",
		Payload:   `{"threshold":0.99,"filled_price":0.4,"repair_platform":"POLYMARKET"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Branch != "LEG_REPAIR_PRICE_READY" || result.RepairPrice != 0.59 {
		t.Fatalf("unexpected repair result: %+v", result)
	}
}

func TestExecuteRiskEvent(t *testing.T) {
	result, err := execute(&entity.BacktestManualEvent{
		EventType: "RISK_BLOCK",
		Payload:   `{"risk_reason":"cooldown"}`,
	})
	if err != nil || result.Branch != "RISK_BLOCKED" || result.RiskReason != "cooldown" || len(result.Calls) != 0 {
		t.Fatalf("unexpected risk result: %+v, err=%v", result, err)
	}
}
