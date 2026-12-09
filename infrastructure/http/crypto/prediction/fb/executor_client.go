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
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

// ExecutorClient calls the persistent fb_browser_executor HTTP service.
type ExecutorClient struct {
	baseURL string
	secret  string
	http    *http.Client
}

var _ repository.FBExecutorRepo = (*ExecutorClient)(nil)

func NewExecutorClient(baseURL, secret string, hc *http.Client) (*ExecutorClient, error) {
	raw := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid fb executor baseURL %q", baseURL)
	}
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &ExecutorClient{
		baseURL: raw,
		secret:  strings.TrimSpace(secret),
		http:    hc,
	}, nil
}

func (c *ExecutorClient) Health(ctx context.Context) (entity.FBExecutorHealthResp, error) {
	var out entity.FBExecutorHealthResp
	err := c.doJSON(ctx, http.MethodGet, "/v1/fb/health", nil, &out)
	return out, err
}

func (c *ExecutorClient) PlaceBet(ctx context.Context, req entity.FBPlaceBetReq) (entity.FBPlaceBetResp, error) {
	var out entity.FBPlaceBetResp
	// 浏览器可能正在校准，点单要排队。等真实回执，避免页面已成交、订单却因 15s 超时写成失败。
	timeout := 45 * time.Second
	if d, ok := ctx.Deadline(); ok {
		if u := time.Until(d); u > 0 && u < timeout {
			timeout = u
		}
	}
	hc := &http.Client{Timeout: timeout, Transport: c.http.Transport}
	if hc.Transport == nil {
		hc.Transport = http.DefaultTransport
	}
	err := c.doJSONWithClient(ctx, hc, http.MethodPost, "/v1/fb/place-bet", req, &out)
	return out, err
}

func (c *ExecutorClient) GetOrderStatus(ctx context.Context, clientOrderID string) (entity.FBOrderStatusResp, error) {
	var out entity.FBOrderStatusResp
	id := strings.TrimSpace(clientOrderID)
	if id == "" {
		return out, errors.New("clientOrderID is required")
	}
	err := c.doJSON(ctx, http.MethodGet, "/v1/fb/order/"+url.PathEscape(id), nil, &out)
	return out, err
}

func (c *ExecutorClient) PrewarmMatch(ctx context.Context, req entity.FBPrewarmReq) error {
	var out map[string]any
	return c.doJSON(ctx, http.MethodPost, "/v1/fb/arm-trio", req, &out)
}

func (c *ExecutorClient) ListFavoriteMatchIDs(ctx context.Context) (entity.FBFavoriteIDsResp, error) {
	var out entity.FBFavoriteIDsResp
	err := c.doJSON(ctx, http.MethodGet, "/v1/fb/favorite-ids", nil, &out)
	return out, err
}

func (c *ExecutorClient) FavoriteMatch(ctx context.Context, matchID int64) (entity.FBFavoriteMatchResp, error) {
	var raw struct {
		OK      bool   `json:"ok"`
		Reason  string `json:"reason,omitempty"`
		Results []struct {
			MatchID int64  `json:"match_id"`
			OK      bool   `json:"ok"`
			Reason  string `json:"reason,omitempty"`
		} `json:"results"`
	}
	err := c.doJSON(ctx, http.MethodPost, "/v1/fb/favorite-match", map[string]any{"match_id": matchID}, &raw)
	out := entity.FBFavoriteMatchResp{OK: raw.OK, MatchID: matchID, Reason: raw.Reason}
	if len(raw.Results) > 0 {
		out.MatchID = raw.Results[0].MatchID
		out.OK = raw.Results[0].OK
		if raw.Results[0].Reason != "" {
			out.Reason = raw.Results[0].Reason
		}
	}
	return out, err
}

func (c *ExecutorClient) CalibrateFavorites(ctx context.Context, matchIDs []int64) (entity.FBCalibrateFavoritesResp, error) {
	var out entity.FBCalibrateFavoritesResp
	// 全表扫收藏位常 >15s，勿用默认 ExecutorClient 的 15s 总超时。
	timeout := 90 * time.Second
	if d, ok := ctx.Deadline(); ok {
		if u := time.Until(d); u > 0 && u < timeout {
			timeout = u
		}
	}
	hc := &http.Client{Timeout: timeout, Transport: c.http.Transport}
	if hc.Transport == nil {
		hc.Transport = http.DefaultTransport
	}
	err := c.doJSONWithClient(ctx, hc, http.MethodPost, "/v1/fb/calibrate-favorites", map[string]any{"match_ids": matchIDs}, &out)
	return out, err
}

func (c *ExecutorClient) MarketLocked(ctx context.Context, req entity.FBMarketLockReq) (entity.FBMarketLockResp, error) {
	var out entity.FBMarketLockResp
	err := c.doJSON(ctx, http.MethodPost, "/v1/fb/market-locked", req, &out)
	return out, err
}

func (c *ExecutorClient) doJSON(ctx context.Context, method, path string, body any, dst any) error {
	return c.doJSONWithClient(ctx, c.http, method, path, body, dst)
}

func (c *ExecutorClient) doJSONWithClient(ctx context.Context, hc *http.Client, method, path string, body any, dst any) error {
	if hc == nil {
		hc = c.http
	}
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode fb executor request: %w", err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, r)
	if err != nil {
		return fmt.Errorf("build fb executor request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.secret != "" {
		req.Header.Set("X-FB-Secret", c.secret)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("fb executor %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return fmt.Errorf("read fb executor response: %w", err)
	}
	if dst != nil && len(data) > 0 {
		if err := json.Unmarshal(data, dst); err != nil {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return fmt.Errorf("decode fb executor response: %w (body=%s)", err, string(data))
			}
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("fb executor HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}
