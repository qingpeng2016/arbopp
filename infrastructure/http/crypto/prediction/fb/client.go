package fb

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

const maxResponseBytes = 8 << 20

type Client struct {
	tokenURL string
	appBases map[string]struct{}
	http     *http.Client
	now      func() time.Time

	sessionMu       sync.Mutex
	session         entity.FBSession
	quoteCurrencyID int
	tokenRate       rateLimitState
	appRate         rateLimitState
}

var _ repository.FBRepo = (*Client)(nil)

// New accepts a full Token URL and the explicitly trusted APP API bases.
func New(tokenURL, appBase string, client *http.Client, additionalBases ...string) (*Client, error) {
	token, err := httpsURL(tokenURL)
	if err != nil {
		return nil, fmt.Errorf("FB token_url: %w", err)
	}
	appBases := make(map[string]struct{}, len(additionalBases)+1)
	bases := append([]string{}, additionalBases...)
	if strings.TrimSpace(appBase) != "" || len(bases) == 0 {
		bases = append(bases, appBase)
	}
	for _, raw := range bases {
		app, err := appBaseURL(raw)
		if err != nil {
			return nil, fmt.Errorf("FB app API base: %w", err)
		}
		appBases[strings.TrimRight(app.String(), "/")] = struct{}{}
	}
	if client == nil {
		return nil, errors.New("FB HTTP client is required")
	}
	// The Token and Authorization header are only sent to the configured URLs.
	hc := *client
	// The FB token gateway currently returns an HTML 404 for HTTP/2 requests
	// while serving the same endpoint correctly over HTTP/1.1. Clone the
	// standard/custom transport so this client stays on HTTP/1.1 without
	// mutating a transport owned by its caller.
	switch tr := client.Transport.(type) {
	case nil:
		if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
			transport := defaultTransport.Clone()
			disableFBHTTP2(transport)
			hc.Transport = transport
		}
	case *http.Transport:
		transport := tr.Clone()
		disableFBHTTP2(transport)
		hc.Transport = transport
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{tokenURL: token.String(), appBases: appBases, http: &hc, now: time.Now}, nil
}

func disableFBHTTP2(transport *http.Transport) {
	transport.ForceAttemptHTTP2 = false
	tlsConfig := transport.TLSClientConfig
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
	} else {
		tlsConfig = tlsConfig.Clone()
	}
	if tlsConfig.MinVersion == 0 {
		tlsConfig.MinVersion = tls.VersionTLS12
	}
	if tlsConfig.MaxVersion == 0 {
		// This gateway intermittently returns its HTML 404 page for Go TLS 1.3
		// handshakes. TLS 1.2 is stable for the token endpoint.
		tlsConfig.MaxVersion = tls.VersionTLS12
	}
	tlsConfig.NextProtos = []string{"http/1.1"}
	transport.TLSClientConfig = tlsConfig
}

func httpsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("expected an absolute HTTPS URL without user information or fragment")
	}
	return u, nil
}

var fbLaunchTokenRE = regexp.MustCompile(`[?&]token=([^&]+)`)

func tokenFromFBLaunchURL(raw string) string {
	m := fbLaunchTokenRE.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 2 {
		return ""
	}
	dec, err := url.QueryUnescape(m[1])
	if err != nil {
		return m[1]
	}
	return dec
}

func appBaseURL(raw string) (*url.URL, error) {
	app, err := httpsURL(raw)
	if err != nil {
		return nil, err
	}
	if app.RawQuery != "" || app.ForceQuery {
		return nil, errors.New("APP API base must not contain a query")
	}
	return app, nil
}

func (c *Client) GetSession(ctx context.Context) (entity.FBSession, error) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if err := ctx.Err(); err != nil {
		return entity.FBSession{}, err
	}
	if err := c.appRate.check(c.now(), "APP API"); err != nil {
		return entity.FBSession{}, err
	}
	if c.session.Token != "" {
		return c.session, nil
	}

	var session entity.FBSession
	if err := c.request(ctx, &c.tokenRate, "get token", http.MethodGet, c.tokenURL, "", nil, &session); err != nil {
		return entity.FBSession{}, err
	}
	if strings.TrimSpace(session.Token) == "" {
		session.Token = tokenFromFBLaunchURL(session.FBLaunchURL)
	}
	if strings.TrimSpace(session.Token) == "" {
		return entity.FBSession{}, errors.New("FB session has no player token")
	}
	app, err := appBaseURL(session.ServerInfo.APIServerAddress)
	if err != nil {
		return entity.FBSession{}, errors.New("FB session has no valid APP API address")
	}
	base := strings.TrimRight(app.String(), "/")
	if _, allowed := c.appBases[base]; !allowed {
		// Token endpoint returned a session-specific APP host (e.g. a.y5q3.com).
		c.appBases[base] = struct{}{}
	}
	session.ServerInfo.APIServerAddress = base
	c.session = session
	return session, nil
}

func (c *Client) ListMatches(ctx context.Context, session entity.FBSession, args entity.FBListMatchesParams) (entity.FBMatchPage, error) {
	var page entity.FBMatchPage
	err := c.appRequest(ctx, session, "/v1/match/getList", args, &page)
	return page, err
}

func (c *Client) GetMatchDetail(ctx context.Context, session entity.FBSession, id int64) (entity.FBMatch, error) {
	var match entity.FBMatch
	err := c.appRequest(ctx, session, "/v1/match/getMatchDetail", struct {
		MatchID      int64  `json:"matchId"`
		LanguageType string `json:"languageType"`
		OddsType     int    `json:"oddsType"`
	}{MatchID: id, LanguageType: "ENG", OddsType: 1}, &match)
	return match, err
}

// SetQuoteCurrencyID configures the wallet currency before the client is shared.
func (c *Client) SetQuoteCurrencyID(id int) { c.quoteCurrencyID = id }

func (c *Client) HasQuoteCurrency() bool { return c.quoteCurrencyID > 0 }

func (c *Client) GetSelectionQuotes(ctx context.Context, session entity.FBSession, selections []entity.FBSelection) ([]entity.FBSelectionQuote, error) {
	var quotes struct {
		Selections []entity.FBSelectionQuote `json:"bms"`
	}
	err := c.appRequest(ctx, session, "/v1/order/batchBetMatchMarketOfJumpLine", struct {
		Selections     []entity.FBSelection `json:"betMatchMarketList"`
		LanguageType   string               `json:"languageType"`
		IsSelectSeries bool                 `json:"isSelectSeries"`
		CurrencyID     int                  `json:"currencyId,omitempty"`
	}{Selections: selections, LanguageType: "ENG", CurrencyID: c.quoteCurrencyID}, &quotes)
	return quotes.Selections, err
}

func fbSessionRejectCode(code int) bool {
	return code == 14010 || code == 14011
}

func (c *Client) appRequest(ctx context.Context, session entity.FBSession, path string, args, result any) error {
	c.sessionMu.Lock()
	valid := session.Token != "" && session == c.session
	c.sessionMu.Unlock()
	if !valid {
		return repository.ErrFBSessionExpired
	}
	err := c.request(ctx, &c.appRate, path, http.MethodPost, session.ServerInfo.APIServerAddress+path, session.Token, args, result)
	if errors.Is(err, repository.ErrFBSessionExpired) {
		c.sessionMu.Lock()
		if c.session == session {
			c.session = entity.FBSession{}
		}
		c.sessionMu.Unlock()
	}
	return err
}

func (c *Client) request(ctx context.Context, limits *rateLimitState, operation, method, address, token string, args, result any) error {
	var body io.Reader
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			return fmt.Errorf("FB %s: encode request: %w", operation, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return fmt.Errorf("FB %s: unable to build request", operation)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	started := c.now()
	if err := limits.check(started, operation); err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Transport errors may include a token URL query or a malformed header.
		if ctx.Err() != nil {
			return fmt.Errorf("FB %s: %w", operation, ctx.Err())
		}
		var operationError *url.Error
		if errors.As(err, &operationError) && operationError.Timeout() {
			return fmt.Errorf("FB %s: HTTP request timed out", operation)
		}
		return fmt.Errorf("FB %s: HTTP request failed (%T)", operation, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return limits.pause(c.now(), operation, resp.Header.Get("Retry-After"))
	case http.StatusUnauthorized:
		if token != "" {
			return fmt.Errorf("FB %s: HTTP 401: %w", operation, repository.ErrFBSessionExpired)
		}
	case http.StatusForbidden, http.StatusNotFound:
		return fmt.Errorf("FB %s: HTTP %d: %w", operation, resp.StatusCode, repository.ErrFBMatchNotAccessible)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("FB %s: HTTP %d", operation, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(b) > maxResponseBytes {
		return fmt.Errorf("FB %s: could not read response within size limit", operation)
	}
	var envelope struct {
		Code    *int            `json:"code"`
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &envelope); err != nil || envelope.Code == nil {
		return fmt.Errorf("FB %s: invalid response envelope", operation)
	}
	if *envelope.Code != 0 || (envelope.Success != nil && !*envelope.Success) {
		if fbSessionRejectCode(*envelope.Code) {
			return fmt.Errorf("FB %s: API code %d: %w", operation, *envelope.Code, repository.ErrFBSessionExpired)
		}
		return fmt.Errorf("FB %s: API code %d", operation, *envelope.Code)
	}
	if len(envelope.Data) == 0 || bytes.Equal(envelope.Data, []byte("null")) || json.Unmarshal(envelope.Data, result) != nil {
		return fmt.Errorf("FB %s: invalid response data", operation)
	}
	limits.success(started)
	return nil
}
