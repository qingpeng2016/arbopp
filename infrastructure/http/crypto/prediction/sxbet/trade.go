package sxbet

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethmath "github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	repo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

const (
	oddsScale   = 1e20
	usdcScale   = 1e6
	orderExpiry = 3600 // seconds
)

// GetMetadataObv3 GET /metadata/obv3（带内存 TTL 缓存，避免每笔下单重复跨网请求）。
func (c *Client) GetMetadataObv3(ctx context.Context) (*entity.SxbetMetadataObv3, error) {
	c.metaMu.Lock()
	if c.cachedMeta != nil && time.Now().Before(c.metaUntil) {
		cp := *c.cachedMeta
		c.metaMu.Unlock()
		return &cp, nil
	}
	c.metaMu.Unlock()

	var resp entity.SxbetMetadataResponse
	if err := c.doGET(ctx, "/metadata/obv3", nil, &resp); err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Status, "failure") {
		return nil, fmt.Errorf("sxbet metadata/obv3: status failure")
	}
	cp := resp.Data
	c.metaMu.Lock()
	c.cachedMeta = &cp
	c.metaUntil = time.Now().Add(metadataObv3CacheTTL)
	c.metaMu.Unlock()
	out := cp
	return &out, nil
}

// PlaceIOCOrder 限价 IOC（≈ FAK）：以 best_ask 为限价，立刻成交能成交的部分。
func (c *Client) PlaceIOCOrder(ctx context.Context, acc entity.SxbetAccount, req entity.SxbetPlaceOrderReq) (*repo.SxbetPlaceOrderResult, error) {
	return c.placeOrder(ctx, acc, req, "IOC", false, 12000)
}

// PlaceGTCOrder 限价 GTC 挂单（Maker，支持 postOnly=true，0 延迟进簿）。
func (c *Client) PlaceGTCOrder(ctx context.Context, acc entity.SxbetAccount, req entity.SxbetPlaceOrderReq) (*repo.SxbetPlaceOrderResult, error) {
	return c.placeOrder(ctx, acc, req, "GTC", req.PostOnly, 3000)
}

func (c *Client) placeOrder(ctx context.Context, acc entity.SxbetAccount, req entity.SxbetPlaceOrderReq, tif string, postOnly bool, maxWaitMs int) (*repo.SxbetPlaceOrderResult, error) {
	if c == nil {
		return nil, fmt.Errorf("sxbet client is nil")
	}
	marketHash := strings.TrimSpace(req.MarketHash)
	if marketHash == "" || !(req.Price > 0 && req.Price < 1) || !(req.Quantity > 0) {
		return nil, fmt.Errorf("sxbet order: invalid market/price/qty")
	}
	apiKey := c.resolveAPIKey(acc)
	if apiKey == "" || strings.TrimSpace(acc.PrivateKey) == "" {
		return nil, fmt.Errorf("sxbet order: missing api_key or private_key")
	}
	meta, err := c.GetMetadataObv3(ctx)
	if err != nil {
		return nil, err
	}
	priv, addr, err := parsePrivateKey(acc.PrivateKey)
	if err != nil {
		return nil, err
	}
	if eoa := strings.TrimSpace(acc.EOAAddress); eoa != "" && !strings.EqualFold(eoa, addr.Hex()) {
		return nil, fmt.Errorf("sxbet order: eoa_address mismatch key")
	}
	salt, err := randomSaltHex()
	if err != nil {
		return nil, err
	}
	totalBet := formatBaseUnits(req.Quantity)
	pctOdds := formatOdds(req.Price)
	expSec := req.ExpirySec
	if expSec <= 0 {
		expSec = orderExpiry
	}
	expiry := time.Now().Unix() + expSec
	item := entity.SxbetCreateOrderItem{
		MarketHash:               marketHash,
		Maker:                    addr.Hex(),
		TotalBetSize:             totalBet,
		PercentageOdds:           pctOdds,
		Salt:                     salt,
		Expiry:                   expiry,
		BaseToken:                strings.TrimSpace(meta.ActiveAsset.BaseToken),
		IsMakerBettingOutcomeOne: req.BuyYes,
		TimeInForce:              tif,
		PostOnly:                 postOnly && tif == "GTC",
		ClientOrderID:            strings.TrimSpace(req.ClientOrderID),
	}
	sig, err := signSxbetOrder(meta, item, priv)
	if err != nil {
		return nil, err
	}
	item.OrderSignature = sig
	body := entity.SxbetCreateOrdersRequest{
		Orders:         []entity.SxbetCreateOrderItem{item},
		WaitForOutcome: true,
		MaxWaitTime:    maxWaitMs,
	}
	var resp entity.SxbetCreateOrdersResponse
	if err := c.doPOSTJSON(ctx, apiKey, "/orders-v3", body, &resp); err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Status, "failure") || len(resp.Data.Orders) == 0 {
		return nil, fmt.Errorf("sxbet place order failed: status=%s", resp.Status)
	}
	one := resp.Data.Orders[0]
	out := &repo.SxbetPlaceOrderResult{
		OrderID: one.OrderID,
		Status:  one.Status,
		State:   "",
	}
	if one.Status == "FAILED" {
		out.RawError = one.FailureReason
		return out, fmt.Errorf("sxbet order FAILED: %s", one.FailureReason)
	}
	if one.Outcome != nil {
		out.State = one.Outcome.State
		if out.RawError == "" && one.Outcome.CancelReason != "" {
			out.RawError = one.Outcome.CancelReason
		}
		out.FillQty = parseBaseUnits(one.Outcome.FillAmount)
	}
	return out, nil
}

// CancelOrdersByID DELETE /orders-v3 按 orderId 批量撤单。
func (c *Client) CancelOrdersByID(ctx context.Context, acc entity.SxbetAccount, orderIDs []string) (*entity.SxbetCancelOrdersData, error) {
	if c == nil {
		return nil, fmt.Errorf("sxbet client is nil")
	}
	items := make([]entity.SxbetCancelOrderItem, 0, len(orderIDs))
	for _, id := range orderIDs {
		if id = strings.TrimSpace(id); id != "" {
			items = append(items, entity.SxbetCancelOrderItem{OrderID: id})
		}
	}
	if len(items) == 0 {
		return &entity.SxbetCancelOrdersData{}, nil
	}
	apiKey := c.resolveAPIKey(acc)
	if apiKey == "" {
		return nil, fmt.Errorf("sxbet cancel: missing api_key")
	}
	var resp entity.SxbetCancelOrdersResponse
	if err := c.doDELETEJSON(ctx, apiKey, "/orders-v3", entity.SxbetCancelOrdersRequest{Orders: items}, &resp); err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Status, "failure") {
		return nil, fmt.Errorf("sxbet cancel orders failure")
	}
	return &resp.Data, nil
}

// CancelAllOrders DELETE /orders-v3/all 撤光账号下所有挂单。
func (c *Client) CancelAllOrders(ctx context.Context, acc entity.SxbetAccount) error {
	if c == nil {
		return fmt.Errorf("sxbet client is nil")
	}
	apiKey := c.resolveAPIKey(acc)
	if apiKey == "" {
		return fmt.Errorf("sxbet cancel all: missing api_key")
	}
	return c.doDELETEJSON(ctx, apiKey, "/orders-v3/all", nil, nil)
}

// SendHeartbeat POST /heartbeat/v3 续期或清除（timeoutSeconds=0）断线全撤定时器。
func (c *Client) SendHeartbeat(ctx context.Context, acc entity.SxbetAccount, timeoutSeconds int) (*entity.SxbetHeartbeatData, error) {
	if c == nil {
		return nil, fmt.Errorf("sxbet client is nil")
	}
	if timeoutSeconds < 0 || timeoutSeconds > 3600 {
		return nil, fmt.Errorf("sxbet heartbeat: timeoutSeconds out of range [0,3600]: %d", timeoutSeconds)
	}
	apiKey := c.resolveAPIKey(acc)
	if apiKey == "" {
		return nil, fmt.Errorf("sxbet heartbeat: missing api_key")
	}
	var resp entity.SxbetHeartbeatResponse
	if err := c.doPOSTJSON(ctx, apiKey, "/heartbeat/v3", entity.SxbetHeartbeatRequest{TimeoutSeconds: timeoutSeconds}, &resp); err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Status, "failure") {
		return nil, fmt.Errorf("sxbet heartbeat failure")
	}
	return &resp.Data, nil
}

// GetUserFees GET /user/fees-v3 获取账号级 Maker/Taker 费率。
func (c *Client) GetUserFees(ctx context.Context, acc entity.SxbetAccount) (*entity.SxbetUserFees, error) {
	if c == nil {
		return nil, fmt.Errorf("sxbet client is nil")
	}
	apiKey := c.resolveAPIKey(acc)
	if apiKey == "" {
		return nil, fmt.Errorf("sxbet user fees: missing api_key")
	}
	var resp entity.SxbetUserFeesResponse
	if err := c.doGETJSON(ctx, apiKey, "/user/fees-v3", nil, &resp); err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Status, "failure") {
		return nil, fmt.Errorf("sxbet user fees failure")
	}
	return &resp.Data, nil
}

// GetActiveOrders GET /orders-v3 查询当前活跃挂单。
// 接口按页返回。只读第一页时，页外的单会被对账当成「已经不在」，本地忘掉后再挂一张，旧单仍留在盘上。
func (c *Client) GetActiveOrders(ctx context.Context, acc entity.SxbetAccount, marketHash string) ([]entity.SxbetOrderView, error) {
	if c == nil {
		return nil, fmt.Errorf("sxbet client is nil")
	}
	apiKey := c.resolveAPIKey(acc)
	if apiKey == "" {
		return nil, fmt.Errorf("sxbet active orders: missing api_key")
	}
	var all []entity.SxbetOrderView
	seenKey := make(map[string]struct{})
	pageKey := ""
	for page := 0; page < 20; page++ {
		q := url.Values{}
		if mh := strings.TrimSpace(marketHash); mh != "" {
			q.Set("marketHash", mh)
		}
		q.Set("pageSize", "100")
		if pageKey != "" {
			q.Set("paginationKey", pageKey)
		}
		var resp entity.SxbetListOrdersResponse
		if err := c.doGETJSON(ctx, apiKey, "/orders-v3", q, &resp); err != nil {
			return nil, err
		}
		if strings.EqualFold(resp.Status, "failure") {
			return nil, fmt.Errorf("sxbet active orders failure")
		}
		all = append(all, resp.Data.Orders...)
		next := strings.TrimSpace(resp.Data.PaginationKey)
		if next == "" {
			next = strings.TrimSpace(resp.Data.NextKey)
		}
		if next == "" || len(resp.Data.Orders) == 0 {
			break
		}
		if _, dup := seenKey[next]; dup {
			break
		}
		seenKey[next] = struct{}{}
		pageKey = next
	}
	return all, nil
}

func (c *Client) resolveAPIKey(acc entity.SxbetAccount) string {
	if k := strings.TrimSpace(acc.APIKey); k != "" {
		return k
	}
	return strings.TrimSpace(c.apiKey)
}

// GetOrderByID GET /orders-v3/{orderId}。
func (c *Client) GetOrderByID(ctx context.Context, acc entity.SxbetAccount, orderID string) (*repo.SxbetOrderFill, error) {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return nil, fmt.Errorf("sxbet order id required")
	}
	apiKey := strings.TrimSpace(acc.APIKey)
	if apiKey == "" {
		apiKey = c.apiKey
	}
	var resp entity.SxbetGetOrderResponse
	if err := c.doGETJSON(ctx, apiKey, "/orders-v3/"+orderID, nil, &resp); err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Status, "failure") {
		return nil, fmt.Errorf("sxbet get order failure")
	}
	o := resp.Data
	fill := parseBaseUnits(o.FillAmount)
	if fill <= 0 {
		fill = parseBaseUnits(o.TotalBetSize) - parseBaseUnits(o.RemainingSize)
	}
	if fill < 0 {
		fill = 0
	}
	return &repo.SxbetOrderFill{
		OrderID: strings.TrimSpace(o.OrderID),
		Status:  strings.TrimSpace(o.Status),
		FillQty: fill,
	}, nil
}

// GetFillsByOrderID GET /fills-v3?orderId=；汇总本金(fillAmount)、净兑付份额(netReturnAmount)与费用(ceRefundFeeAmount)。
func (c *Client) GetFillsByOrderID(ctx context.Context, acc entity.SxbetAccount, orderID string) (*repo.SxbetOrderFill, error) {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return nil, fmt.Errorf("sxbet order id required")
	}
	apiKey := strings.TrimSpace(acc.APIKey)
	if apiKey == "" {
		apiKey = c.apiKey
	}
	q := url.Values{}
	q.Set("orderId", orderID)
	q.Set("perPage", "100")
	var resp entity.SxbetGetFillsResponse
	if err := c.doGETJSON(ctx, apiKey, "/fills-v3", q, &resp); err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Status, "failure") {
		return nil, fmt.Errorf("sxbet get fills failure")
	}
	out := &repo.SxbetOrderFill{OrderID: orderID}
	for _, f := range resp.Data.Fills {
		stake := parseBaseUnits(f.FillAmount)
		out.FillQty += stake
		out.FeeUSDT += parseBaseUnits(f.CeRefundFeeAmount)
		netShares := parseBaseUnits(f.NetReturnAmount)
		if netShares <= 0 {
			netShares = parseBaseUnits(f.ReturnAmount)
		}
		if netShares <= 0 && stake > 0 {
			if odds := parseOdds(f.FillOdds); odds > 0 && odds < 1 {
				netShares = stake / odds
			}
		}
		out.NetPayoutQty += netShares
		if st := strings.TrimSpace(f.Status); st != "" {
			out.Status = st
		}
	}
	if out.FillQty > 0 && out.NetPayoutQty > 0 {
		avg := out.FillQty / out.NetPayoutQty
		if !math.IsNaN(avg) && !math.IsInf(avg, 0) && avg > 0 && avg < 1 {
			out.AvgPrice = avg
		}
	}
	return out, nil
}

func (c *Client) doGETJSON(ctx context.Context, apiKey, path string, query url.Values, out any) error {
	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if k := strings.TrimSpace(apiKey); k != "" {
		req.Header.Set(apiKeyHeader, k)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sxbet GET %s: http %d: %s", path, resp.StatusCode, truncateErrBody(b))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("sxbet decode %s: %w (body %s)", path, err, truncateErrBody(b))
	}
	return nil
}

func (c *Client) doPOSTJSON(ctx context.Context, apiKey, path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if k := strings.TrimSpace(apiKey); k != "" {
		req.Header.Set(apiKeyHeader, k)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sxbet POST %s: http %d: %s", path, resp.StatusCode, truncateErrBody(b))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("sxbet decode %s: %w (body %s)", path, err, truncateErrBody(b))
	}
	return nil
}

func (c *Client) doDELETEJSON(ctx context.Context, apiKey, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if k := strings.TrimSpace(apiKey); k != "" {
		req.Header.Set(apiKeyHeader, k)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sxbet DELETE %s: http %d: %s", path, resp.StatusCode, truncateErrBody(b))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("sxbet decode %s: %w (body %s)", path, err, truncateErrBody(b))
	}
	return nil
}

func signSxbetOrder(meta *entity.SxbetMetadataObv3, item entity.SxbetCreateOrderItem, key *ecdsa.PrivateKey) (string, error) {
	if meta == nil || key == nil {
		return "", fmt.Errorf("sxbet sign: nil meta/key")
	}
	domain := apitypes.TypedDataDomain{
		Name:              meta.Domain.Name,
		Version:           meta.Domain.Version,
		ChainId:           ethmath.NewHexOrDecimal256(meta.Domain.ChainID),
		VerifyingContract: common.HexToAddress(meta.Domain.VerifyingContract).Hex(),
	}
	if domain.Name == "" {
		domain.Name = "OBv3 Escrow"
	}
	if domain.Version == "" {
		domain.Version = "1"
	}
	typed := apitypes.TypedData{
		Types: apitypes.Types{
			"EIP712Domain": {
				{Name: "name", Type: "string"},
				{Name: "version", Type: "string"},
				{Name: "chainId", Type: "uint256"},
				{Name: "verifyingContract", Type: "address"},
			},
			"Order": {
				{Name: "marketHash", Type: "bytes32"},
				{Name: "baseToken", Type: "address"},
				{Name: "totalBetSize", Type: "uint256"},
				{Name: "percentageOdds", Type: "uint256"},
				{Name: "salt", Type: "uint256"},
				{Name: "expiry", Type: "uint256"},
				{Name: "maker", Type: "address"},
				{Name: "isMakerBettingOutcomeOne", Type: "bool"},
			},
		},
		PrimaryType: "Order",
		Domain:      domain,
		Message: apitypes.TypedDataMessage{
			"marketHash":               padBytes32(item.MarketHash),
			"baseToken":                common.HexToAddress(item.BaseToken).Hex(),
			"totalBetSize":             item.TotalBetSize,
			"percentageOdds":           item.PercentageOdds,
			"salt":                     saltToUint(item.Salt),
			"expiry":                   fmt.Sprintf("%d", item.Expiry),
			"maker":                    common.HexToAddress(item.Maker).Hex(),
			"isMakerBettingOutcomeOne": item.IsMakerBettingOutcomeOne,
		},
	}
	domainSep, err := typed.HashStruct("EIP712Domain", typed.Domain.Map())
	if err != nil {
		return "", err
	}
	msgHash, err := typed.HashStruct(typed.PrimaryType, typed.Message)
	if err != nil {
		return "", err
	}
	raw := crypto.Keccak256([]byte{0x19, 0x01}, domainSep, msgHash)
	sig, err := crypto.Sign(raw, key)
	if err != nil {
		return "", err
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return "0x" + hex.EncodeToString(sig), nil
}

func parsePrivateKey(hexKey string) (*ecdsa.PrivateKey, common.Address, error) {
	hexKey = strings.TrimPrefix(strings.TrimSpace(hexKey), "0x")
	b, err := hex.DecodeString(hexKey)
	if err != nil {
		return nil, common.Address{}, fmt.Errorf("sxbet private key: %w", err)
	}
	key, err := crypto.ToECDSA(b)
	if err != nil {
		return nil, common.Address{}, err
	}
	return key, crypto.PubkeyToAddress(key.PublicKey), nil
}

func randomSaltHex() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(b), nil
}

func padBytes32(h string) string {
	h = strings.TrimPrefix(strings.TrimSpace(h), "0x")
	if len(h) > 64 {
		h = h[len(h)-64:]
	}
	for len(h) < 64 {
		h = "0" + h
	}
	return "0x" + h
}

func saltToUint(salt string) string {
	salt = strings.TrimPrefix(strings.TrimSpace(salt), "0x")
	if salt == "" {
		return "0"
	}
	n := new(big.Int)
	if _, ok := n.SetString(salt, 16); !ok {
		return "0"
	}
	return n.String()
}

func formatOdds(price float64) string {
	// SX OBv3 概率赔率（1e20 标度）：向下对齐到 0.125% 阶梯（oddsLadderStepSize=125 → step=125e15）。
	// 必须使用 big.Int 整数乘法，避免 float64 在 1e20 数量级出现末尾脏位导致 INVALID_ODDS_LADDER。
	const stepProb = 0.00125
	ticks := int64(math.Floor((price + 1e-12) / stepProb))
	if ticks < 1 {
		ticks = 1
	}
	if ticks > 799 {
		ticks = 799
	}
	stepBig := big.NewInt(125_000_000_000_000_000) // 1.25e17 = 0.00125 * 1e20
	return new(big.Int).Mul(big.NewInt(ticks), stepBig).String()
}

func formatBaseUnits(qty float64) string {
	v := new(big.Float).SetFloat64(qty * usdcScale)
	i, _ := v.Int(nil)
	if i == nil || i.Sign() <= 0 {
		return "0"
	}
	return i.String()
}

func parseBaseUnits(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	n := new(big.Int)
	if _, ok := n.SetString(s, 10); !ok {
		f, err := parseFloat(s)
		if err != nil {
			return 0
		}
		return f / usdcScale
	}
	f := new(big.Float).SetInt(n)
	out, _ := new(big.Float).Quo(f, big.NewFloat(usdcScale)).Float64()
	if math.IsNaN(out) || math.IsInf(out, 0) {
		return 0
	}
	return out
}

func parseFloat(s string) (float64, error) {
	return strconv.ParseFloat(s, 64)
}

func parseOdds(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	n := new(big.Int)
	if _, ok := n.SetString(s, 10); !ok {
		f, err := parseFloat(s)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0
		}
		if f > 1 {
			return f / oddsScale
		}
		return f
	}
	f := new(big.Float).SetInt(n)
	out, _ := new(big.Float).Quo(f, big.NewFloat(oddsScale)).Float64()
	if math.IsNaN(out) || math.IsInf(out, 0) {
		return 0
	}
	return out
}
