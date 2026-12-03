package sxbet

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type bestOddsTransport func(*http.Request) (*http.Response, error)

func (f bestOddsTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGetBestOddsRequestsBothMarketsInMakerFrame(t *testing.T) {
	client := NewClientWithOptions("https://example.invalid", "test", &http.Client{Transport: bestOddsTransport(func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query()
		if req.Method != http.MethodGet || req.URL.Path != "/orders-v3/odds/best" ||
			query.Get("marketHashes") != "0xa,0xb" || query.Has("showTakerPerspective") || req.Header.Get("x-sx-api-key") != "test" {
			t.Fatalf("wrong best-odds request: %s %s", req.Method, req.URL)
		}
		body := `{"status":"success","data":{"bestOdds":[{"marketHash":"0xa","outcomeOne":{"percentageOdds":"40000000000000000000","size":"2000000"},"outcomeTwo":null}]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	odds, err := client.GetBestOdds(t.Context(), []string{"0xa", "0xb"})
	if err != nil || len(odds) != 1 || odds[0].OutcomeOne == nil || odds[0].OutcomeOne.Size != "2000000" || odds[0].OutcomeTwo != nil {
		t.Fatalf("unexpected best odds: %+v, %v", odds, err)
	}
}
