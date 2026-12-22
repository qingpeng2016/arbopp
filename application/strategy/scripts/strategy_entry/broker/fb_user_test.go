package broker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestSendFBUserPollsPendingOrderFromNonZeroSubmitCode(t *testing.T) {
	cfg := `{"match_id":42,"market_id":321,"market_type":1005,"period":1001,"selection_type":1,"decimal_odds":"4"}`
	oc := &persistententity.MarketOutcome{Platform: "FB", Config: &cfg}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/order/bet/singlePass":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 1, "success": false, "message": "pending",
				"data": []map[string]any{{"id": "fb-123", "st": 1, "od": 4, "stAmount": 10}},
			})
		case "/v1/order/bet/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "success": true,
				"data": map[string]any{"records": []map[string]any{{"id": "fb-123", "st": 4, "od": 4, "stAmount": 10}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	res, err := SendFBUser(context.Background(), server.URL, "token", oc, true, 10, 0.25, FBSendOpts{DeadlineMS: 8000})
	if err != nil {
		t.Fatalf("pending FB order should resolve before returning: %v", err)
	}
	if res.Pending || res.PlatformOrderID != "fb-123" || res.Fill <= 0 {
		t.Fatalf("unexpected resolved result: %+v", res)
	}
}
