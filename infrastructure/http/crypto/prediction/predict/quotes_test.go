package predict

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

type quoteTransport func(*http.Request) (*http.Response, error)

func (f quoteTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGetQuotesBatchesAndReservesTradingQuota(t *testing.T) {
	calls := 0
	client := NewClientWithOptions("https://example.invalid/v1", "test", &http.Client{Transport: quoteTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		ids := req.URL.Query()["ids"]
		if req.Method != http.MethodGet || req.URL.Path != "/v1/markets/quotes" || req.Header.Get(apiKeyHeader) != "test" {
			t.Fatalf("wrong quote request: %s %s", req.Method, req.URL.Path)
		}
		wantCount := quotesPerRequest
		remaining := "300"
		if calls == 2 {
			wantCount, remaining = 1, "60"
		}
		if len(ids) != wantCount {
			t.Fatalf("batch %d contains %d markets, want %d", calls, len(ids), wantCount)
		}
		for _, id := range ids {
			if _, err := strconv.Atoi(id); err != nil {
				t.Fatalf("ids query needs one parameter per market, got %q", id)
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{
			"Ratelimit-Limit": {"500"}, "Ratelimit-Remaining": {remaining}, "Ratelimit-Reset": {"30"},
		}, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":[{"marketId":42,"bestBid":{"price":0.34,"size":3},"bestAsk":null}]}`))}, nil
	})})
	var ids []string
	for id := 1; id <= quotesPerRequest+1; id++ {
		ids = append(ids, strconv.Itoa(4_100_000+id))
	}
	quotes, err := client.GetQuotes(t.Context(), ids)
	if err != nil || len(quotes) != 2 || quotes[0].BestBid == nil || quotes[0].BestBid.Size != 3 || quotes[0].BestAsk != nil {
		t.Fatalf("unexpected quotes: %+v, %v", quotes, err)
	}
	if _, err := client.GetQuotes(t.Context(), ids); !errors.Is(err, repository.ErrPredictQuotesDeferred) || calls != 2 {
		t.Fatalf("expected quota deferral, calls=%d, error=%v", calls, err)
	}
	if time.Until(client.nextQuotePoll) < 29*time.Second {
		t.Fatalf("did not respect reset: next=%s", client.nextQuotePoll)
	}
}

func TestGetQuotesDefersAfter429(t *testing.T) {
	calls := 0
	client := NewClientWithOptions("", "test", &http.Client{Transport: quoteTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Ratelimit-Reset": {"9"}},
			Body:       io.NopCloser(strings.NewReader(`{"success":false,"message":"Rate limit exceeded"}`)),
		}, nil
	})})
	ids := []string{"42"}
	if _, err := client.GetQuotes(t.Context(), ids); err == nil || !strings.Contains(err.Error(), "http 429") {
		t.Fatalf("expected first request to report the 429, got %v", err)
	}
	if _, err := client.GetQuotes(t.Context(), ids); !errors.Is(err, repository.ErrPredictQuotesDeferred) || calls != 1 {
		t.Fatalf("reissued during rate-limit window: calls=%d error=%v", calls, err)
	}
	if time.Until(client.nextQuotePoll) < 8*time.Second {
		t.Fatalf("did not respect reset: next=%s", client.nextQuotePoll)
	}
}

func TestQuoteBudgetSlowsAsRemainingQuotaShrinks(t *testing.T) {
	now := time.Now()
	budget := quoteBudget{at: now, remaining: 65, reserve: 60, reset: 30 * time.Second}
	if delay := budget.nextPoll(2).Sub(now); delay != 12*time.Second {
		t.Fatalf("computed delay %s", delay)
	}
}
