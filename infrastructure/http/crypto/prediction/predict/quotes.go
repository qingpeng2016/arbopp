package predict

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

const (
	quotesPerRequest      = 100
	quoteReservedRequests = 60
	quoteFallbackReset    = 5 * time.Second
	quoteResetMargin      = 250 * time.Millisecond
)

// GetQuotes fetches only the top of book and reserves part of the shared trading
// request budget for order submission and reconciliation.
func (c *Client) GetQuotes(ctx context.Context, marketIDs []string) ([]entity.PredictMarketQuote, error) {
	ids := uniqueNonEmpty(marketIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	c.quoteMu.Lock()
	defer c.quoteMu.Unlock()
	if time.Now().Before(c.nextQuotePoll) {
		return nil, repository.ErrPredictQuotesDeferred
	}

	batches := (len(ids) + quotesPerRequest - 1) / quotesPerRequest
	var quotes []entity.PredictMarketQuote
	for chunk := range slices.Chunk(ids, quotesPerRequest) {
		batch := struct {
			entity.PredictEnvelope
			Data []entity.PredictMarketQuote `json:"data"`
		}{}
		// A single comma-separated ids value can exceed the API's query parser limit.
		query := url.Values{"ids": chunk}
		var budget quoteBudget
		err := c.doGETAuthResponse(ctx, c.apiKey, "", "/markets/quotes", query, &batch, func(resp *http.Response) {
			budget = readQuoteBudget(resp, time.Now())
		})
		if !budget.at.IsZero() {
			c.nextQuotePoll = budget.nextPoll(batches)
		}
		if err != nil {
			return quotes, err
		}
		if !batch.Success {
			return quotes, fmt.Errorf("predict quotes: %s", apiErr(batch.Message, batch.Error))
		}
		quotes = append(quotes, batch.Data...)
		if budget.remaining >= 0 && budget.remaining <= budget.reserve {
			break
		}
	}
	return quotes, nil
}

type quoteBudget struct {
	at        time.Time
	remaining int
	reserve   int
	reset     time.Duration
	limited   bool
}

func readQuoteBudget(resp *http.Response, at time.Time) quoteBudget {
	reserve := quoteReservedRequests
	if n, err := strconv.Atoi(resp.Header.Get("RateLimit-Limit")); err == nil && n > 0 {
		reserve = min(reserve, max(1, n/5))
	}
	remaining, err := strconv.Atoi(resp.Header.Get("RateLimit-Remaining"))
	if err != nil || remaining < 0 {
		remaining = -1
	}
	reset, err := time.ParseDuration(resp.Header.Get("RateLimit-Reset") + "s")
	if err != nil || reset < 0 {
		reset = quoteFallbackReset
	}
	return quoteBudget{
		at: at, remaining: remaining, reserve: reserve, reset: reset,
		limited: resp.StatusCode == http.StatusTooManyRequests,
	}
}

func (b quoteBudget) nextPoll(batches int) time.Time {
	available := b.remaining - b.reserve
	switch {
	case b.limited || (b.remaining >= 0 && available <= 0):
		return b.at.Add(b.reset + quoteResetMargin)
	case available > 0:
		// Spread the remaining quote budget over the current window.
		return b.at.Add(b.reset / time.Duration(available) * time.Duration(batches))
	default:
		return time.Time{}
	}
}
