package fb

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

type rateLimitState struct {
	mu       sync.Mutex
	until    time.Time
	fallback time.Duration
}

func (s *rateLimitState) check(now time.Time, operation string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.until) {
		return rateLimited(operation, s.until)
	}
	return nil
}

func (s *rateLimitState) pause(now time.Time, operation, retryAfter string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	until := retryAfterTime(now, retryAfter)
	if !until.After(now) {
		if s.fallback == 0 {
			s.fallback = time.Minute
		} else {
			s.fallback = min(s.fallback*2, 15*time.Minute)
		}
		until = now.Add(s.fallback)
	}
	if until.After(s.until) {
		s.until = until
	}
	return rateLimited(operation, s.until)
}

func (s *rateLimitState) success(started time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A successful request already in flight when a 429 arrived cannot reset the backoff.
	if !started.Before(s.until) {
		s.fallback = 0
	}
}

func rateLimited(operation string, until time.Time) error {
	return fmt.Errorf("FB %s: %w until %s", operation, repository.ErrFBRateLimited, until.UTC().Format(time.RFC3339))
}

func retryAfterTime(now time.Time, value string) time.Time {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 && seconds <= (1<<63-1)/int64(time.Second) {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	when, _ := http.ParseTime(value)
	return when
}
