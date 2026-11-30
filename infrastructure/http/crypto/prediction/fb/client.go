package fb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

const maxResponseBytes = 8 << 20

type Client struct {
	tokenURL string
	appBase  string
	http     *http.Client
}

var _ repository.FBRepo = (*Client)(nil)

// New accepts a full Token URL and the separately configured APP API base.
func New(tokenURL, appBase string, client *http.Client) (*Client, error) {
	token, err := httpsURL(tokenURL)
	if err != nil {
		return nil, fmt.Errorf("FB token_url: %w", err)
	}
	app, err := httpsURL(appBase)
	if err != nil {
		return nil, fmt.Errorf("FB app API base: %w", err)
	}
	if app.RawQuery != "" || app.ForceQuery {
		return nil, errors.New("FB app API base must not contain a query")
	}
	if client == nil {
		return nil, errors.New("FB HTTP client is required")
	}
	// The Token and Authorization header are only sent to the configured URLs.
	hc := *client
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{tokenURL: token.String(), appBase: strings.TrimRight(app.String(), "/"), http: &hc}, nil
}

func httpsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("expected an absolute HTTPS URL without user information or fragment")
	}
	return u, nil
}

func (c *Client) GetSession(ctx context.Context) (entity.FBSession, error) {
	var session entity.FBSession
	if err := c.request(ctx, "get token", http.MethodGet, c.tokenURL, "", nil, &session); err != nil {
		return session, err
	}
	if err := c.validateSession(session); err != nil {
		return entity.FBSession{}, err
	}
	return session, nil
}

func (c *Client) validateSession(session entity.FBSession) error {
	if strings.TrimSpace(session.Token) == "" {
		return errors.New("FB session has no player token")
	}
	app, err := httpsURL(session.ServerInfo.APIServerAddress)
	if err != nil {
		return errors.New("FB session has no valid APP API address")
	}
	if strings.TrimRight(app.String(), "/") != c.appBase {
		return fmt.Errorf("FB session APP API address differs from the configured base (returned host %s)", app.Hostname())
	}
	return nil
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

func (c *Client) appRequest(ctx context.Context, session entity.FBSession, path string, args, result any) error {
	if err := c.validateSession(session); err != nil {
		return err
	}
	return c.request(ctx, path, http.MethodPost, c.appBase+path, session.Token, args, result)
}

func (c *Client) request(ctx context.Context, operation, method, address, token string, args, result any) error {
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
		return fmt.Errorf("FB %s: API code %d", operation, *envelope.Code)
	}
	if len(envelope.Data) == 0 || bytes.Equal(envelope.Data, []byte("null")) || json.Unmarshal(envelope.Data, result) != nil {
		return fmt.Errorf("FB %s: invalid response data", operation)
	}
	return nil
}
