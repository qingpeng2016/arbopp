package fb

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

type testTransport func(*http.Request) (*http.Response, error)

func (rt testTransport) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

func testResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func sessionResponse(token, base string) *http.Response {
	return testResponse(http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"token":%q,"serverInfo":{"apiServerAddress":%q}}}`, token, base))
}

func TestSessionReuseAndAllowedHostRotation(t *testing.T) {
	const tokenHost = "token.example"
	const firstBase = "https://backup.example"
	const secondBase = "https://app.example"
	var tokenCalls int
	var details []string
	client, err := New("https://"+tokenHost+"/token", secondBase, &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		auth := req.Header.Get("Authorization")
		if req.URL.Host == tokenHost {
			tokenCalls++
			if auth != "" {
				t.Fatal("token endpoint must not receive an existing Authorization header")
			}
			if tokenCalls == 1 {
				return sessionResponse("first-token", firstBase+"/"), nil
			}
			return sessionResponse("second-token", secondBase), nil
		}
		details = append(details, req.URL.Host+" "+auth)
		if len(details) == 2 {
			return testResponse(http.StatusUnauthorized, ""), nil
		}
		return testResponse(http.StatusOK, `{"code":0,"data":{"id":42}}`), nil
	})}, firstBase)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	first, err := client.GetSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := client.GetSession(ctx)
	if err != nil || first != cached || tokenCalls != 1 {
		t.Fatalf("session was not reused, token calls=%d, err=%v", tokenCalls, err)
	}
	if _, err := client.GetMatchDetail(ctx, first, 42); err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetMatchDetail(ctx, first, 42); !errors.Is(err, repository.ErrFBSessionExpired) {
		t.Fatalf("expected 401 to invalidate the session, got %v", err)
	}
	if _, err := client.GetMatchDetail(ctx, first, 42); !errors.Is(err, repository.ErrFBSessionExpired) {
		t.Fatalf("expected stale session to be rejected locally, got %v", err)
	}
	if tokenCalls != 1 || len(details) != 2 {
		t.Fatalf("401 was retried within the current round, tokens=%d details=%d", tokenCalls, len(details))
	}
	second, err := client.GetSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetMatchDetail(ctx, second, 42); err != nil {
		t.Fatal(err)
	}
	want := []string{"backup.example first-token", "backup.example first-token", "app.example second-token"}
	if tokenCalls != 2 || !reflect.DeepEqual(details, want) {
		t.Fatalf("unexpected requests, tokens=%d details=%v", tokenCalls, details)
	}
}

func TestGetSessionUsesHTTP11ForFBTokenGateway(t *testing.T) {
	var protocol atomic.Int32
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocol.Store(int32(r.ProtoMajor))
		fmt.Fprintf(w, `{"code":0,"data":{"token":"test-token","serverInfo":{"apiServerAddress":%q}}}`, server.URL)
	}))
	defer server.Close()

	client, err := New(server.URL+"/token", server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.GetSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if session.Token != "test-token" {
		t.Fatalf("unexpected token %q", session.Token)
	}
	transport, ok := client.http.Transport.(*http.Transport)
	if !ok || transport.ForceAttemptHTTP2 {
		t.Fatal("FB client transport must disable HTTP/2")
	}
	if got := protocol.Load(); got != 1 {
		t.Fatalf("token request used HTTP/%d, want HTTP/1", got)
	}
}

func TestSessionFromFBLaunchURL(t *testing.T) {
	const launch = "https://pc.example/index.html#/?token=tt_prod_abc&apiSrc=https://a.example"
	client, err := New("https://token.example/token", "https://app.example", &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "token.example" {
			return testResponse(http.StatusOK, fmt.Sprintf(
				`{"code":0,"data":{"fbLaunchUrl":%q,"serverInfo":{"apiServerAddress":"https://a.example"}}}`,
				launch,
			)), nil
		}
		if req.Header.Get("Authorization") != "tt_prod_abc" {
			t.Fatalf("auth=%q", req.Header.Get("Authorization"))
		}
		return testResponse(http.StatusOK, `{"code":0,"data":{"id":7}}`), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.GetSession(t.Context())
	if err != nil || session.Token != "tt_prod_abc" {
		t.Fatalf("session=%+v err=%v", session, err)
	}
	if _, err := client.GetMatchDetail(t.Context(), session, 7); err != nil {
		t.Fatal(err)
	}
}

func TestAPI14010ClearsSessionLike401(t *testing.T) {
	var tokenCalls int
	client, err := New("https://token.example/token", "https://app.example", &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "token.example" {
			tokenCalls++
			return sessionResponse(fmt.Sprintf("tok-%d", tokenCalls), "https://app.example"), nil
		}
		return testResponse(http.StatusOK, `{"code":14010,"data":null}`), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	first, err := client.GetSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetMatchDetail(ctx, first, 42); !errors.Is(err, repository.ErrFBSessionExpired) {
		t.Fatalf("want session expired, got %v", err)
	}
	second, err := client.GetSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.Token != "tok-2" || tokenCalls != 2 {
		t.Fatalf("session not refreshed: token=%q calls=%d", second.Token, tokenCalls)
	}
}

func TestConcurrentGetSessionUsesOneTokenCall(t *testing.T) {
	var calls int
	client, err := New("https://token.example/token", "", &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return sessionResponse("test-token", "https://app.example"), nil
	})}, "https://app.example")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if session, err := client.GetSession(t.Context()); err != nil || session.Token != "test-token" {
				t.Errorf("GetSession failed: %v", err)
			}
		})
	}
	wg.Wait()
	if calls != 1 {
		t.Fatalf("token requests = %d, want 1", calls)
	}
}

func TestApp429PausesWithoutRefreshingToken(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		value string
		wait  time.Duration
	}{
		{"delay seconds", "125", 125 * time.Second},
		{"HTTP date", start.Add(3 * time.Minute).Format(http.TimeFormat), 3 * time.Minute},
		{"missing header", "", time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			var tokenCalls, detailCalls int
			client, err := New("https://token.example/token", "https://app.example", &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "token.example" {
					tokenCalls++
					return sessionResponse("test-token", "https://app.example"), nil
				}
				detailCalls++
				if detailCalls == 1 {
					resp := testResponse(http.StatusTooManyRequests, "")
					resp.Header.Set("Retry-After", tc.value)
					return resp, nil
				}
				return testResponse(http.StatusOK, `{"code":0,"data":{"id":42}}`), nil
			})})
			if err != nil {
				t.Fatal(err)
			}
			client.now = func() time.Time { return now }
			ctx := t.Context()
			session, err := client.GetSession(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.GetMatchDetail(ctx, session, 42); !errors.Is(err, repository.ErrFBRateLimited) {
				t.Fatalf("first detail: %v", err)
			}
			now = start.Add(tc.wait - time.Second)
			if _, err := client.GetSession(ctx); !errors.Is(err, repository.ErrFBRateLimited) {
				t.Fatalf("next round should pause: %v", err)
			}
			if _, err := client.GetMatchDetail(ctx, session, 42); !errors.Is(err, repository.ErrFBRateLimited) {
				t.Fatalf("queued request should pause: %v", err)
			}
			if tokenCalls != 1 || detailCalls != 1 {
				t.Fatalf("unexpected requests during cooldown: token=%d, detail=%d", tokenCalls, detailCalls)
			}
			now = now.Add(time.Second)
			cached, err := client.GetSession(ctx)
			if err != nil || cached != session {
				t.Fatalf("session should survive 429: %v", err)
			}
			if _, err := client.GetMatchDetail(ctx, cached, 42); err != nil {
				t.Fatalf("request after cooldown: %v", err)
			}
		})
	}
}

func TestToken429FallbackGrowsAndClears(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var calls int
	client, err := New("https://token.example/token", "https://app.example", &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls <= 2 {
			return testResponse(http.StatusTooManyRequests, ""), nil
		}
		return sessionResponse("test-token", "https://app.example"), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	client.now = func() time.Time { return now }
	ctx := t.Context()
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute} {
		if _, err := client.GetSession(ctx); !errors.Is(err, repository.ErrFBRateLimited) {
			t.Fatalf("token request %d: %v", i+1, err)
		}
		now = now.Add(wait - time.Second)
		if _, err := client.GetSession(ctx); !errors.Is(err, repository.ErrFBRateLimited) || calls != i+1 {
			t.Fatalf("unexpired token cooldown, calls=%d err=%v", calls, err)
		}
		now = now.Add(time.Second)
	}
	if _, err := client.GetSession(ctx); err != nil || calls != 3 || client.tokenRate.fallback != 0 {
		t.Fatalf("token request should recover, calls=%d err=%v", calls, err)
	}
}
