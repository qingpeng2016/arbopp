package sxbet

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestGetMetadataObv3CachesResult(t *testing.T) {
	var hits int32
	cli := NewClientWithOptions("https://sx.test", "k", &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/metadata/obv3" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			atomic.AddInt32(&hits, 1)
			return jsonResp(`{"status":"success","data":{"chainId":4162,"domain":{"name":"OBv3 Escrow","version":"1","chainId":4162,"verifyingContract":"0x890482680C3a0116aBB003B17e7D694D13a6c1eB"},"activeAsset":{"symbol":"USDC","baseToken":"0x6629Ce1Cf35Cc1329ebB4F63202F3f197b3F050B","decimals":6}}}`), nil
		}),
	})

	m1, err := cli.GetMetadataObv3(context.Background())
	if err != nil {
		t.Fatalf("first GetMetadataObv3: %v", err)
	}
	m2, err := cli.GetMetadataObv3(context.Background())
	if err != nil {
		t.Fatalf("second GetMetadataObv3: %v", err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("expected 1 HTTP hit due to cache, got %d", got)
	}
	if m1.ChainID != 4162 || m2.ActiveAsset.BaseToken != "0x6629Ce1Cf35Cc1329ebB4F63202F3f197b3F050B" {
		t.Fatalf("unexpected metadata: %+v / %+v", m1, m2)
	}
}

func TestGetFillsByOrderIDComputesNetSharesAndAvgPrice(t *testing.T) {
	// 实盘样本：Order #9，本金 1.209266 USDC，成交赔率 0.2125，净兑付 5.645850 份。
	cli := NewClientWithOptions("https://sx.test", "k", &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/fills-v3" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			return jsonResp(`{"status":"success","data":{"fills":[{"id":"f1","orderId":"0xabc","status":"SETTLED","fillAmount":"1209266","fillOdds":"21250000000000000000","returnAmount":"5690663","netReturnAmount":"5645850","ceRefundFeeAmount":"0"}]}}`), nil
		}),
	})

	got, err := cli.GetFillsByOrderID(context.Background(), entity.SxbetAccount{APIKey: "k"}, "0xabc")
	if err != nil {
		t.Fatalf("GetFillsByOrderID: %v", err)
	}
	if math.Abs(got.FillQty-1.209266) > 1e-6 {
		t.Fatalf("FillQty=%v want 1.209266", got.FillQty)
	}
	if math.Abs(got.NetPayoutQty-5.64585) > 1e-6 {
		t.Fatalf("NetPayoutQty=%v want 5.64585", got.NetPayoutQty)
	}
	wantAvg := 1.209266 / 5.64585
	if math.Abs(got.AvgPrice-wantAvg) > 1e-6 {
		t.Fatalf("AvgPrice=%v want %v", got.AvgPrice, wantAvg)
	}
	if math.Abs(got.AvgPrice*got.NetPayoutQty-1.209266) > 1e-6 {
		t.Fatalf("AvgPrice*NetPayoutQty=%v want 1.209266", got.AvgPrice*got.NetPayoutQty)
	}
	if got.Status != "SETTLED" {
		t.Fatalf("Status=%q want SETTLED", got.Status)
	}
}

func TestMakerOrderLifecycleEndpoints(t *testing.T) {
	// 测试私钥（仅单元测试用，非实盘资产）
	const testPrivHex = "4f3edf983ac636a65a842ce7c78d9aa706d3b113bce9c46f30d7d21715b23b1d"
	var gotGTCReq entity.SxbetCreateOrdersRequest
	var gotCancelReq entity.SxbetCancelOrdersRequest
	var gotHBReq entity.SxbetHeartbeatRequest
	var cancelAllCalled bool

	cli := NewClientWithOptions("https://sx.test", "k", &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/metadata/obv3":
				return jsonResp(`{"status":"success","data":{"chainId":4162,"domain":{"name":"OBv3 Escrow","version":"1","chainId":4162,"verifyingContract":"0x890482680C3a0116aBB003B17e7D694D13a6c1eB"},"activeAsset":{"symbol":"USDC","baseToken":"0x6629Ce1Cf35Cc1329ebB4F63202F3f197b3F050B","decimals":6}}}`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/orders-v3":
				_ = json.NewDecoder(r.Body).Decode(&gotGTCReq)
				return jsonResp(`{"status":"success","data":{"orders":[{"orderId":"0xord1","status":"SUBMITTED","outcome":{"state":"ACTIVE"}}]}}`), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/orders-v3":
				_ = json.NewDecoder(r.Body).Decode(&gotCancelReq)
				return jsonResp(`{"status":"success","data":{"cancelled":[{"orderId":"0xord1","commandId":"cmd1"}],"notCancelled":[],"unconfirmed":[]}}`), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/orders-v3/all":
				cancelAllCalled = true
				return jsonResp(`{"status":"success"}`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/heartbeat/v3":
				_ = json.NewDecoder(r.Body).Decode(&gotHBReq)
				return jsonResp(`{"status":"success","data":{"proxyAddress":"0xproxy","timeoutSeconds":30,"expiresAt":"2026-12-04T20:00:00Z"}}`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/user/fees-v3":
				return jsonResp(`{"status":"success","data":{"makerPayoutFee":null,"takerPayoutFee":"0.01"}}`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/orders-v3":
				return jsonResp(`{"status":"success","data":{"orders":[{"id":"0xord1","marketHash":"0xm1","status":"ACTIVE","totalBetSize":"10000000","remainingSize":"10000000"}]}}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
				return nil, nil
			}
		}),
	})

	acc := entity.SxbetAccount{APIKey: "k", PrivateKey: testPrivHex, ProxyAddress: "0xproxy"}
	res, err := cli.PlaceGTCOrder(context.Background(), acc, entity.SxbetPlaceOrderReq{
		MarketHash:    "0x1111111111111111111111111111111111111111111111111111111111111111",
		BuyYes:        true,
		Price:         0.515,
		Quantity:      10.0,
		PostOnly:      true,
		ClientOrderID: "mk-1",
	})
	if err != nil {
		t.Fatalf("PlaceGTCOrder: %v", err)
	}
	if res.OrderID != "0xord1" || res.State != "ACTIVE" {
		t.Fatalf("unexpected GTC result: %+v", res)
	}
	if len(gotGTCReq.Orders) != 1 || gotGTCReq.Orders[0].TimeInForce != "GTC" || !gotGTCReq.Orders[0].PostOnly {
		t.Fatalf("expected GTC+postOnly=true, got %+v", gotGTCReq.Orders)
	}

	cd, err := cli.CancelOrdersByID(context.Background(), acc, []string{"0xord1"})
	if err != nil || len(cd.Cancelled) != 1 || len(gotCancelReq.Orders) != 1 || gotCancelReq.Orders[0].OrderID != "0xord1" {
		t.Fatalf("CancelOrdersByID failed: cd=%+v err=%v", cd, err)
	}

	if err := cli.CancelAllOrders(context.Background(), acc); err != nil || !cancelAllCalled {
		t.Fatalf("CancelAllOrders failed: called=%v err=%v", cancelAllCalled, err)
	}

	hb, err := cli.SendHeartbeat(context.Background(), acc, 30)
	if err != nil || gotHBReq.TimeoutSeconds != 30 || hb.TimeoutSeconds != 30 {
		t.Fatalf("SendHeartbeat failed: hb=%+v err=%v", hb, err)
	}

	fees, err := cli.GetUserFees(context.Background(), acc)
	if err != nil || fees.MakerPayoutFee != nil || fees.TakerPayoutFee == nil || *fees.TakerPayoutFee != "0.01" {
		t.Fatalf("GetUserFees failed: fees=%+v err=%v", fees, err)
	}

	active, err := cli.GetActiveOrders(context.Background(), acc, "0xm1")
	if err != nil || len(active) != 1 || active[0].EffectiveOrderID() != "0xord1" {
		t.Fatalf("GetActiveOrders failed: active=%+v err=%v", active, err)
	}
}

func TestFormatOddsExactLadderBigInt(t *testing.T) {
	cases := []struct {
		price float64
		want  string
	}{
		{0.5075, "50750000000000000000"},
		{0.29, "29000000000000000000"},
		{0.33, "33000000000000000000"},
		{0.58, "58000000000000000000"},
		{0.00125, "125000000000000000"},
		{0.99875, "99875000000000000000"},
		// 处于两个 0.00125 阶梯之间时向下取整
		{0.5081, "50750000000000000000"},
		// 极小/极大边界钳位
		{0.0001, "125000000000000000"},
		{0.9999, "99875000000000000000"},
	}
	for _, tc := range cases {
		if got := formatOdds(tc.price); got != tc.want {
			t.Fatalf("formatOdds(%v) = %s, want %s", tc.price, got, tc.want)
		}
	}
}
