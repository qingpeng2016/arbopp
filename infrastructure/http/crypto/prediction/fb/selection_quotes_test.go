package fb

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

func TestGetSelectionQuotesContract(t *testing.T) {
	client, err := New("https://token.example/token", "https://app.example", &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "token.example" {
			return sessionResponse("test-token", "https://app.example"), nil
		}
		if req.Method != http.MethodPost || req.URL.Path != "/v1/order/batchBetMatchMarketOfJumpLine" || req.Header.Get("Authorization") != "test-token" {
			t.Fatal("unexpected quote request")
		}
		var body struct {
			Selections []entity.FBSelection `json:"betMatchMarketList"`
			Currency   int                  `json:"currencyId"`
			Series     *bool                `json:"isSelectSeries"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Currency != 11 || body.Series == nil || *body.Series || len(body.Selections) != 1 || body.Selections[0] != (entity.FBSelection{MatchID: 42, MarketID: 321, Type: 3, OddsType: 1}) {
			t.Fatalf("incorrect quote body: %+v", body)
		}
		return testResponse(http.StatusOK, `{"code":0,"data":{"bms":[{"mid":321,"ss":1,"op":{"ty":3,"od":2.5},"smin":"0.5","smax":30}]}}`), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	client.SetQuoteCurrencyID(11)
	ctx := t.Context()
	session, err := client.GetSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	quotes, err := client.GetSelectionQuotes(ctx, session, []entity.FBSelection{{MatchID: 42, MarketID: 321, Type: 3, OddsType: 1}})
	if err != nil || len(quotes) != 1 || quotes[0].Option == nil || quotes[0].Option.Odds != "2.5" || quotes[0].MinStake != "0.5" || quotes[0].MaxStake != "30" {
		t.Fatalf("quotes=%+v err=%v", quotes, err)
	}
}
