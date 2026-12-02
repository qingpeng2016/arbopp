package predict

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestStreamWalletOrdersReturnsReasonAndRepliesToHeartbeat(t *testing.T) {
	const topic = "predictWalletEvents/test-jwt"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(apiKeyHeader) != "test-api-key" {
			t.Error("missing websocket API key")
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var subscribe struct {
			Method string   `json:"method"`
			Params []string `json:"params"`
		}
		if err := conn.ReadJSON(&subscribe); err != nil {
			t.Error(err)
			return
		}
		if subscribe.Method != "subscribe" || len(subscribe.Params) != 1 || subscribe.Params[0] != topic {
			t.Errorf("unexpected subscription: %+v", subscribe)
		}

		frames := []string{
			`{"type":"R","requestId":1,"success":true}`,
			`{"type":"M","topic":"heartbeat","data":123}`,
		}
		for _, frame := range frames {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				t.Error(err)
				return
			}
		}
		var heartbeat struct {
			Method string          `json:"method"`
			Data   json.RawMessage `json:"data"`
		}
		if err := conn.ReadJSON(&heartbeat); err != nil {
			t.Error(err)
			return
		}
		if heartbeat.Method != "heartbeat" || string(heartbeat.Data) != "123" {
			t.Errorf("unexpected heartbeat: %+v", heartbeat)
		}
		event := `{"type":"M","topic":"` + topic + `","data":{"type":"orderNotAccepted","orderId":"42","orderHash":"0x42","reason":"noMarketMatch","timestamp":1000,"details":{"marketId":7,"outcome":"YES","quantityFilled":"0.0"}}}`
		if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var got walletOrderEvent
	err := streamWalletOrders(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), "test-api-key", "test-jwt", func(event walletOrderEvent) {
		got = event
		cancel()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if got.OrderHash != "0x42" || got.Reason != "noMarketMatch" || got.Timestamp != 1000 || got.Details.MarketID != 7 {
		t.Fatalf("unexpected wallet event: %+v", got)
	}
}
