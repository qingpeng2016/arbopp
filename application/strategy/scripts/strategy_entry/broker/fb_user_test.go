package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestFBUserSelectionsSaleOpen(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		n.Add(1)
		buf, _ := io.ReadAll(r.Body)
		ss := 1
		if strings.Contains(string(buf), `"type":2`) {
			ss = 0
		}
		fmt.Fprintf(w, `{"code":0,"success":true,"data":{"bms":[{"ss":%d,"op":{"od":2.1}}]}}`, ss)
	}))
	defer srv.Close()
	sels := []httpentity.FBSelection{{MatchID: 1, MarketID: 2, Type: 1}, {MatchID: 1, MarketID: 2, Type: 2}}
	open, err := FBUserSelectionsSaleOpen(t.Context(), srv.URL, "tok", sels)
	if err != nil {
		t.Fatal(err)
	}
	if open {
		t.Fatal("expected closed when any selection ss!=1")
	}
	if n.Load() != 2 {
		t.Fatalf("expected 2 quote posts, got %d", n.Load())
	}
}

func TestFBUserSelectionQuotesReadsSMin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"success":true,"data":{"bms":[{"mid":321,"ss":1,"op":{"ty":1,"od":1.8},"smin":"10","smax":500}]}}`))
	}))
	defer srv.Close()
	rows, err := FBUserSelectionQuotes(t.Context(), srv.URL, "tok", []httpentity.FBSelection{{MatchID: 9, MarketID: 321, Type: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SaleStatus != 1 || rows[0].Odds != 1.8 || rows[0].MinStake != 10 || rows[0].MaxStake != 500 {
		t.Fatalf("rows=%+v", rows)
	}
}

func TestSendFBUserRejectsInsufficientBalanceWithoutPostingTwice(t *testing.T) {
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts = append(posts, r.URL.Path)
		if r.Header.Get("Authorization") != "secret-token" {
			t.Errorf("missing authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/order/batchBetMatchMarketOfJumpLine":
			_, _ = w.Write([]byte(`{"code":0,"success":true,"data":{"bms":[{"ss":1,"op":{"od":2.5}}]}}`))
		default:
			_, _ = w.Write([]byte(`{"code":3001,"success":false,"message":"余额不足"}`))
		}
	}))
	defer srv.Close()

	cfg := `{"match_id":1,"market_id":2,"selection_type":1,"decimal_odds":"2.50"}`
	oc := &persistententity.MarketOutcome{Config: &cfg}
	_, err := SendFBUser(t.Context(), srv.URL, "secret-token", oc, true, 10, 0.4, FBSendOpts{})
	if !errors.Is(err, ErrFBRejected) || errors.Is(err, ErrFBMarketClosed) || !strings.Contains(err.Error(), "余额不足") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatal("error leaked the token")
	}
	if len(posts) != 1 || posts[0] != "/v1/order/bet/singlePass" {
		t.Fatalf("posts=%v", posts)
	}
}

func TestSendFBUserClassifiesExplicitMarketClosure(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if r.URL.Path != "/v1/order/bet/singlePass" {
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"code":1,"success":false,"message":"盘口已关闭！"}`)
	}))
	defer srv.Close()

	cfg := `{"match_id":1,"market_id":2,"selection_type":3}`
	res, err := SendFBUser(t.Context(), srv.URL, "token", &persistententity.MarketOutcome{Config: &cfg}, true, 10, .4, FBSendOpts{})
	if !errors.Is(err, ErrFBRejected) || !errors.Is(err, ErrFBMarketClosed) || res.Pending || res.Fill != 0 || posts.Load() != 1 {
		t.Fatalf("error = %v, result = %+v, requests = %d", err, res, posts.Load())
	}
}

func TestSendFBUserConfirmsFill(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/order/batchBetMatchMarketOfJumpLine" {
			_, _ = w.Write([]byte(`{"code":0,"success":true,"data":{"bms":[{"ss":1,"op":{"od":2.5}}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"success":true,"data":[{"id":"99","st":4,"ops":[{"od":2.5}]}]}`))
	}))
	defer srv.Close()

	cfg := `{"match_id":1,"market_id":2,"selection_type":3,"decimal_odds":"2.50"}`
	oc := &persistententity.MarketOutcome{Config: &cfg}
	res, err := SendFBUser(t.Context(), srv.URL, "secret-token", oc, true, 10, 0.4, FBSendOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.PlatformOrderID != "99" || !(res.Fill > 0) {
		t.Fatalf("res=%+v", res)
	}
}

func TestSendFBUserPollsLargeOrderIDUntilConfirmed(t *testing.T) {
	const id = "1884897262207762448"
	var lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/order/batchBetMatchMarketOfJumpLine":
			_, _ = w.Write([]byte(`{"code":0,"success":true,"data":{"bms":[{"ss":1,"op":{"od":1.34}}]}}`))
		case "/v1/order/bet/singlePass":
			fmt.Fprintf(w, `{"code":0,"success":true,"data":[{"id":"%s","st":0,"od":1.34}]}`, id)
		default:
			st := 1
			if lists.Add(1) >= 2 {
				st = 4
			}
			fmt.Fprintf(w, `{"code":0,"success":true,"data":{"records":[{"id":%s,"st":%d,"sat":19.8,"od":1.36}]}}`, id, st)
		}
	}))
	defer srv.Close()

	cfg := `{"match_id":1,"market_id":2,"selection_type":1,"decimal_odds":"1.34"}`
	oc := &persistententity.MarketOutcome{Config: &cfg}
	res, err := SendFBUser(t.Context(), srv.URL, "secret-token", oc, true, 4.02, 1/1.34, FBSendOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.PlatformOrderID != id || res.Fill < 4.01 || res.Fill > 4.03 || math.Abs(res.TradePrice-1/1.36) > 1e-12 {
		t.Fatalf("res=%+v", res)
	}
}

func TestSendFBUserRejectInSettledList(t *testing.T) {
	var bets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/order/batchBetMatchMarketOfJumpLine":
			fmt.Fprint(w, `{"code":0,"data":{"bms":[{"ss":1,"op":{"od":1.31}}]}}`)
		case "/v1/order/bet/singlePass":
			bets.Add(1)
			fmt.Fprint(w, `{"code":0,"data":[{"id":"1884994302363322128","st":1}]}`)
		case "/v1/order/bet/list":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), `"isSettled":true`) {
				fmt.Fprint(w, `{"code":0,"data":{"records":[{"id":1884994302363322128,"st":2,"sat":33,"rjs":"危险事件"}]}}`)
			} else {
				fmt.Fprint(w, `{"code":0,"data":{"records":[{"id":1884994302363322129,"st":4}]}}`)
			}
		}
	}))
	defer srv.Close()
	cfg := `{"match_id":1,"market_id":2,"selection_type":1,"decimal_odds":"1.31"}`
	res, err := SendFBUser(t.Context(), srv.URL, "token", &persistententity.MarketOutcome{Config: &cfg}, true, 6.55, 1/1.31, FBSendOpts{})
	if !errors.Is(err, ErrFBRejected) || errors.Is(err, ErrFBMarketClosed) || !strings.Contains(err.Error(), "危险事件") || res.Pending || res.Fill != 0 || bets.Load() != 1 {
		t.Fatalf("res=%+v err=%v bets=%d", res, err, bets.Load())
	}
}

func TestLookupFBOrderHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"current":2`) && strings.Contains(string(body), `"isSettled":true`) {
			fmt.Fprint(w, `{"code":0,"data":{"records":[{"id":"99","st":"5","sat":"19.8","ops":[{"od":"1.34"}]}]}}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"current":1,"size":50,"total":51}}`)
	}))
	defer srv.Close()
	hit, ok := LookupFBOrder(t.Context(), srv.URL, "token", "99", true)
	if !ok || hit.Status != 5 || hit.Stake != 19.8 || hit.Odds != 1.34 {
		t.Fatalf("hit=%+v ok=%v", hit, ok)
	}
}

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
