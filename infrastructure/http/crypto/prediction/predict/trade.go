package predict

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"strconv"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"go.uber.org/zap"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

// GetMarket GET /markets/{id}（带进程内缓存，避免发单路径重复拉）。
func (c *Client) GetMarket(ctx context.Context, marketID string) (*httpentity.PredictMarket, error) {
	marketID = strings.TrimSpace(marketID)
	if marketID == "" {
		return nil, fmt.Errorf("predict market id required")
	}
	if c != nil {
		if v, ok := c.marketCache.Load(marketID); ok {
			if m, ok := v.(*httpentity.PredictMarket); ok && m != nil {
				cp := *m
				return &cp, nil
			}
		}
	}
	var resp httpentity.PredictGetMarketResponse
	if err := c.doGET(ctx, "/markets/"+marketID, nil, &resp); err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("predict market %s: %s", marketID, apiErr(resp.Message, resp.Error))
	}
	m := resp.Data
	if c != nil {
		cp := m
		c.marketCache.Store(marketID, &cp)
	}
	return &m, nil
}

// PlaceMarketOrder MARKET 买入/卖出 outcome token。
// 深度由策略侧内存订单簿 SizeCheck 保证；此处按 PriceLimit+Quantity 签名后直接 POST /orders，不再 REST 拉盘口。
func (c *Client) PlaceMarketOrder(ctx context.Context, acc httpentity.PredictAccount, req repository.PredictMarketOrderReq) (*repository.PredictPlaceOrderResult, error) {
	if c == nil {
		return nil, fmt.Errorf("predict client is nil")
	}
	marketID := strings.TrimSpace(req.MarketID)
	tokenID := strings.TrimSpace(req.TokenID)
	if marketID == "" || tokenID == "" || req.Quantity <= 0 {
		return nil, fmt.Errorf("predict order: invalid market/token/qty")
	}
	if !(req.PriceLimit > 0 && req.PriceLimit < 1) {
		return nil, fmt.Errorf("predict order: price_limit required (memory book check already done upstream)")
	}
	jwt, err := c.ensureJWT(ctx, acc)
	if err != nil {
		return nil, err
	}
	feeBpsInt, negRisk, yield, err := c.resolveMarketMeta(ctx, marketID, req.Market)
	if err != nil {
		return nil, err
	}
	slippage := req.SlippageBps
	if slippage <= 0 {
		slippage = defaultSlippageBps
	}
	if slippage > 10_000 {
		slippage = 10_000
	}
	isMinOut := req.IsMinAmountOut
	amounts, ok := marketAmountsAtLimit(req.Quantity, req.PriceLimit, req.Sell, slippage, isMinOut)
	if !ok {
		return nil, fmt.Errorf("predict order: invalid qty/price_limit")
	}
	side := int64(0)
	if req.Sell {
		side = 1
	}
	_, priv, addr, predictAcct, err := resolveSigner(acc)
	if err != nil {
		return nil, err
	}
	maker := addr.Hex()
	if predictAcct != "" {
		maker = predictAcct
	}
	feeBps := strconv.Itoa(feeBpsInt)
	signed, pricePerShare, expUnix, err := buildSignedMarketOrder(
		maker, tokenID, feeBps, amounts, side, predictAcct, negRisk, yield, priv,
	)
	if err != nil {
		return nil, err
	}
	order := httpentity.PredictSignedOrder{
		Salt:          fmt.Sprint(signed["salt"]),
		Maker:         fmt.Sprint(signed["maker"]),
		Signer:        fmt.Sprint(signed["signer"]),
		Taker:         zeroAddress,
		TokenID:       tokenID,
		MakerAmount:   fmt.Sprint(signed["makerAmount"]),
		TakerAmount:   fmt.Sprint(signed["takerAmount"]),
		Expiration:    expUnix,
		Nonce:         "0",
		FeeRateBps:    feeBps,
		Side:          int(side),
		SignatureType: 0,
		Signature:     fmt.Sprint(signed["signature"]),
		Hash:          fmt.Sprint(signed["hash"]),
	}
	body := httpentity.PredictCreateOrderBody{
		Data: httpentity.PredictCreateOrderData{
			Order:          order,
			PricePerShare:  pricePerShare,
			Strategy:       "MARKET",
			SlippageBps:    strconv.FormatInt(amounts.slippageBps, 10),
			IsMinAmountOut: amounts.isMinAmountOut,
		},
	}
	apiKey := strings.TrimSpace(acc.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(c.apiKey)
	}
	var resp httpentity.PredictCreateOrderResponse
	var timing postTiming
	err = c.doPOSTWithKey(ctx, apiKey, "/orders", body, jwt, &resp, &timing)
	if log := logger.GetLogger(); log != nil {
		log.Info("predict-order-post",
			zap.String("order_hash", strings.ToLower(order.Hash)),
			zap.String("order_id", resp.Data.OrderID),
			zap.String("market_id", marketID),
			zap.Bool("buy_yes", req.BuyYes),
			zap.Bool("sell", req.Sell),
			zap.Float64("price_per_share", req.PriceLimit),
			zap.Float64("qty", req.Quantity),
			zap.Int64("slippage_bps", amounts.slippageBps),
			zap.Bool("is_min_amount_out", amounts.isMinAmountOut),
			zap.Int64("post_start_ms", timing.startedMS),
			zap.Int64("post_written_ms", timing.writtenMS.Load()),
			zap.Int64("http_response_ms", timing.receivedMS),
			zap.Int("http_status", timing.status),
			zap.Bool("accepted", err == nil && resp.Success),
		)
	}
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("predict place order: %s", apiErr(resp.Message, resp.Error))
	}
	// POST /orders 只表示受理，成交量必须查单；勿用签名金额当成交。
	return &repository.PredictPlaceOrderResult{
		OrderID:   resp.Data.OrderID,
		OrderHash: resp.Data.OrderHash,
		FillQty:   0,
	}, nil
}

func (c *Client) resolveMarketMeta(ctx context.Context, marketID string, meta *repository.PredictMarketMeta) (feeBps int, negRisk, yield bool, err error) {
	if meta != nil {
		return meta.FeeRateBps, meta.IsNegRisk, meta.IsYieldBearing, nil
	}
	mkt, err := c.GetMarket(ctx, marketID)
	if err != nil {
		return 0, false, false, err
	}
	return mkt.FeeRateBps, mkt.IsNegRisk, mkt.IsYieldBearing, nil
}

// GetOrderByHash GET /orders/{hash}（JWT）；amountFilled 为份额 wei。
func (c *Client) GetOrderByHash(ctx context.Context, acc httpentity.PredictAccount, orderHash string) (*repository.PredictOrderFill, error) {
	if c == nil {
		return nil, fmt.Errorf("predict client is nil")
	}
	orderHash = strings.ToLower(strings.TrimSpace(orderHash))
	if orderHash == "" {
		return nil, fmt.Errorf("predict order hash required")
	}
	jwt, err := c.ensureJWT(ctx, acc)
	if err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(acc.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(c.apiKey)
	}
	var resp httpentity.PredictGetOrderResponse
	if err := c.doGETAuth(ctx, apiKey, jwt, "/orders/"+orderHash, nil, &resp); err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("predict get order: %s", apiErr(resp.Message, resp.Error))
	}
	d := resp.Data
	out := &repository.PredictOrderFill{
		OrderID:      strings.TrimSpace(d.ID),
		OrderHash:    strings.TrimSpace(d.Order.Hash),
		Status:       strings.TrimSpace(d.Status),
		Amount:       weiStringToShares(d.Amount),
		AmountFilled: weiStringToShares(d.AmountFilled),
		AvgPrice:     predictOrderAvgPrice(d.Order),
	}
	if out.OrderHash == "" {
		out.OrderHash = orderHash
	} else {
		out.OrderHash = strings.ToLower(out.OrderHash)
	}
	// amountFilled 仍为 0 时，用 matches.amountFilled 兜底（已撮合未结算 / 字段空）。
	if out.AmountFilled <= 0 {
		if fill, err := c.sumMatchFillShares(ctx, apiKey, jwt, out.OrderHash); err == nil && fill > 0 {
			out.AmountFilled = fill
		}
	}
	// 手续费从 matches 汇总（可选；失败不挡查单）。
	if fee, err := c.sumMatchFees(ctx, apiKey, jwt, out.OrderHash); err == nil {
		out.FeeUSDT = fee
	}
	return out, nil
}

func (c *Client) sumMatchFees(ctx context.Context, apiKey, jwt, orderHash string) (float64, error) {
	matches, err := c.listMatchesByOrderHash(ctx, apiKey, jwt, orderHash)
	if err != nil {
		return 0, err
	}
	var sum float64
	for _, m := range matches {
		sum += matchFeeUSDT(m.TakerFee)
		if m.TakerFee == nil {
			sum += weiStringToShares(m.TakerFeeAmount) // 兼容旧字段，按 COLLATERAL 口径
		}
		for i := range m.Makers {
			sum += matchFeeUSDT(m.Makers[i].Fee)
		}
		for _, f := range m.MakerFeeAmounts {
			sum += weiStringToShares(f)
		}
	}
	return sum, nil
}

func (c *Client) sumMatchFillShares(ctx context.Context, apiKey, jwt, orderHash string) (float64, error) {
	matches, err := c.listMatchesByOrderHash(ctx, apiKey, jwt, orderHash)
	if err != nil {
		return 0, err
	}
	var sum float64
	for _, m := range matches {
		sum += weiStringToShares(m.AmountFilled)
	}
	return sum, nil
}

func (c *Client) listMatchesByOrderHash(ctx context.Context, apiKey, jwt, orderHash string) ([]httpentity.PredictMatchEvent, error) {
	q := url.Values{}
	q.Set("orderHashes", orderHash)
	q.Set("first", "50")
	var resp httpentity.PredictGetMatchesResponse
	if err := c.doGETAuth(ctx, apiKey, jwt, "/orders/matches", q, &resp); err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("predict matches: %s", apiErr(resp.Message, resp.Error))
	}
	return resp.Data, nil
}

func matchFeeUSDT(f *httpentity.PredictMatchFee) float64 {
	if f == nil {
		return 0
	}
	// COLLATERAL=USDT wei；SHARES 时暂按份额 wei 记（无均价则无法换 USDT）
	if strings.EqualFold(f.Type, "SHARES") {
		return 0
	}
	return weiStringToShares(f.Amount)
}

// predictOrderAvgPrice 从签名 maker/taker 推均价：买=USDT/份额，卖=USDT/份额。
func predictOrderAvgPrice(o httpentity.PredictSignedOrder) float64 {
	maker := weiStringToShares(o.MakerAmount)
	taker := weiStringToShares(o.TakerAmount)
	if maker <= 0 || taker <= 0 {
		return 0
	}
	var px float64
	if o.Side == 0 { // BUY
		px = maker / taker
	} else {
		px = taker / maker
	}
	if px <= 0 || px >= 1 || math.IsNaN(px) || math.IsInf(px, 0) {
		return 0
	}
	return px
}

func weiStringToShares(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	n := new(big.Int)
	if _, ok := n.SetString(s, 10); ok {
		return weiToFloatShares(n)
	}
	// 兼容十进制字符串（非纯整型 wei）
	f, _, err := big.ParseFloat(s, 10, 256, big.ToNearestEven)
	if err != nil {
		return 0
	}
	f.Quo(f, big.NewFloat(weiPrecision))
	out, _ := f.Float64()
	if out < 0 || math.IsNaN(out) || math.IsInf(out, 0) {
		return 0
	}
	return out
}
