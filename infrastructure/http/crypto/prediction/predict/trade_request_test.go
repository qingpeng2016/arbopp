package predict

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

func TestPlaceMarketOrderSendsSlippageAndExplicitMinAmountOut(t *testing.T) {
	for _, isMinAmountOut := range []bool{false, true} {
		t.Run(fmt.Sprint(isMinAmountOut), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /auth/message":
					fmt.Fprint(w, `{"success":true,"data":{"message":"test message"}}`)
				case "POST /auth":
					fmt.Fprint(w, `{"success":true,"data":{"token":"test-jwt"}}`)
				case "POST /orders":
					var request struct {
						Data struct {
							Order          entity.PredictSignedOrder `json:"order"`
							Strategy       string                    `json:"strategy"`
							SlippageBps    string                    `json:"slippageBps"`
							IsMinAmountOut *bool                     `json:"isMinAmountOut"`
						} `json:"data"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if request.Data.IsMinAmountOut == nil || *request.Data.IsMinAmountOut != isMinAmountOut {
						t.Errorf("isMinAmountOut must be present and equal %v", isMinAmountOut)
					}
					if request.Data.Strategy != "MARKET" || request.Data.SlippageBps != "3529" {
						t.Errorf("unexpected strategy or slippage: %+v", request.Data)
					}
					if !isMinAmountOut {
						if got := predictOrderAvgPrice(request.Data.Order); got < 0.22999299 || got > 0.22999301 {
							t.Errorf("signed buy cap = %.10f, want 0.229993", got)
						}
					}
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"success":true,"data":{"orderId":"42","orderHash":"0x42"}}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			client := NewClientWithOptions(server.URL, "test-key", server.Client())
			account := entity.PredictAccount{PrivateKey: fmt.Sprintf("%x", crypto.FromECDSA(key))}
			result, err := client.PlaceMarketOrder(context.Background(), account, repository.PredictMarketOrderReq{
				MarketID: "1", TokenID: "123", PriceLimit: 0.17, Quantity: 7.2, BuyYes: true,
				SlippageBps: 3529, IsMinAmountOut: isMinAmountOut, Market: &repository.PredictMarketMeta{FeeRateBps: 200},
			})
			if err != nil {
				t.Fatal(err)
			}
			if result.OrderHash != "0x42" || result.FillQty != 0 {
				t.Fatalf("unexpected submission result: %+v", result)
			}
		})
	}
}

func TestOrderPostRecordsTransportTiming(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, "test-key", server.Client())
	var timing postTiming
	if err := client.doPOSTWithKey(context.Background(), "test-key", "/orders", struct{}{}, "test-jwt", nil, &timing); err != nil {
		t.Fatal(err)
	}
	written := timing.writtenMS.Load()
	if timing.status != http.StatusCreated || timing.startedMS <= 0 || written < timing.startedMS || timing.receivedMS < written {
		t.Fatalf("unexpected POST timing: start=%d written=%d response=%d status=%d", timing.startedMS, written, timing.receivedMS, timing.status)
	}
}
