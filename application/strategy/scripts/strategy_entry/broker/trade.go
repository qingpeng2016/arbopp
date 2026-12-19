package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	cryptoPredictionEnum "github.com/gph-tech/fgmm-strategy-bitfinex/common/enum/crypto/prediction"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

var errEmptyOrder = errors.New("empty order response")

// PolyCreds Polymarket 发单身份。
type PolyCreds struct {
	Account httpentity.PolymarketAccount
	OK      bool
}

// KalshiCreds Kalshi 发单身份。
type KalshiCreds struct {
	Account httpentity.KalshiAccount
	OK      bool
}

// PredictCreds Predict.fun 发单身份。
type PredictCreds struct {
	Account httpentity.PredictAccount
	OK      bool
}

// SxbetCreds SX Bet 发单身份。
type SxbetCreds struct {
	Account httpentity.SxbetAccount
	OK      bool
}

func newClientOrderID() string {
	return "se" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// polyConfirmWait 下单已受理后，查到成交、撤余或拒单再返回。
// 和 FB 一样在本腿的协程里轮询，不占用另一条腿。
const polyConfirmWait = 8 * time.Second

// SendPoly 向 Polymarket 发 LIMIT + FAK，然后轮询到终态再返回成交量。
func SendPoly(poly httprepo.PolymarketRepo, cred PolyCreds, token string, price, qty float64, buy, neg bool) (watchgroup.SendResult, error) {
	return sendPoly(poly, cred, token, price, qty, buy, neg, "", time.Time{})
}

func SendProtectedPoly(poly httprepo.PolymarketRepo, cred PolyCreds, token string, price, qty float64, buy, neg bool, version string, until time.Time) (watchgroup.SendResult, error) {
	if !until.After(time.Now()) || version == "" {
		return watchgroup.SendResult{}, fmt.Errorf("missing or expired protected quote")
	}
	return sendPoly(poly, cred, token, price, qty, buy, neg, version, until)
}

func sendPoly(poly httprepo.PolymarketRepo, cred PolyCreds, token string, price, qty float64, buy, neg bool, version string, until time.Time) (watchgroup.SendResult, error) {
	out := watchgroup.SendResult{ClientOrderID: newClientOrderID()}
	if poly == nil || token == "" || qty <= 0 || !cred.OK {
		return out, nil
	}
	preAPI := time.Now().UnixMilli()
	placeCtx, placeCancel := context.WithTimeout(context.Background(), 8*time.Second)
	req := httpentity.PlaceOrderReq{
		ClobProtocolVersion: version, ProtectedUntil: until,
		TokenID:    token,
		Side:       cryptoPredictionEnum.OrderSideBuy,
		OrderType:  cryptoPredictionEnum.PolymarketOrderTypeFAK,
		IsMarket:   false,
		NegRisk:    neg,
		LimitPrice: strconv.FormatFloat(price, 'f', 4, 64),
		LimitSize:  strconv.FormatFloat(qty, 'f', 4, 64),
	}
	if !buy {
		req.Side = cryptoPredictionEnum.OrderSideSell
	}
	resp, err := poly.PlaceOrder(placeCtx, req, cred.Account)
	placeCancel()
	var placeErr error
	if err != nil || resp == nil {
		if err == nil {
			err = errEmptyOrder
		}
		placeErr = err
		// FAK 400 常仍带 orderID，订单可能已经吃到，不能把这次错误当成终态。
		if oid := orderIDFromErrMsg(err.Error()); oid != "" {
			out.PlatformOrderID = oid
		}
	} else {
		out.PlatformOrderID = strings.TrimSpace(resp.OrderID)
	}
	if out.PlatformOrderID == "" {
		if placeErr == nil {
			placeErr = errEmptyOrder
		}
		out.Pending = errors.Is(placeErr, errEmptyOrder) || errors.Is(placeErr, context.DeadlineExceeded) ||
			errors.Is(placeErr, context.Canceled) || strings.Contains(strings.ToLower(placeErr.Error()), "timeout")
		known := time.Now().UnixMilli()
		out.Timing = watchgroup.LegTiming{PreAPIMS: preAPI, KnownMS: known, ExchangeMS: known}
		return out, placeErr
	}
	fill, terminal := polyPollFill(context.Background(), poly, cred, token, out.PlatformOrderID)
	out.Fill = fill
	known := time.Now().UnixMilli()
	out.Timing = watchgroup.LegTiming{PreAPIMS: preAPI, KnownMS: known, ExchangeMS: known}
	if terminal {
		return out, nil
	}
	out.Pending = true
	if placeErr != nil {
		return out, fmt.Errorf("poly order pending confirm: %s: %w", out.PlatformOrderID, placeErr)
	}
	return out, fmt.Errorf("poly order pending confirm: %s", out.PlatformOrderID)
}

// polyPollFill 立刻查一次，之后每 400ms 再查，直到成交、撤余或超时。
// 滚球 FAK 经常先回 delayed，马上 GetOrder 是空的，这时还不能当未成交。
func polyPollFill(ctx context.Context, poly httprepo.PolymarketRepo, cred PolyCreds, token, orderID string) (fill float64, terminal bool) {
	if poly == nil || strings.TrimSpace(orderID) == "" {
		return 0, false
	}
	cctx, cancel := context.WithTimeout(ctx, polyConfirmWait)
	defer cancel()
	var tick *time.Timer
	var seen float64
	for {
		got, status := polyReadFill(cctx, poly, cred, token, orderID)
		if got > seen {
			seen = got
		}
		matched, dead := PolyOrderTerminal(status)
		if dead || (matched && seen > 0) {
			return seen, true
		}
		if cctx.Err() != nil {
			return seen, false
		}
		if tick == nil {
			tick = time.NewTimer(400 * time.Millisecond)
		} else {
			tick.Reset(400 * time.Millisecond)
		}
		select {
		case <-cctx.Done():
			tick.Stop()
			return seen, false
		case <-tick.C:
		}
	}
}

func PolyOrderTerminal(status string) (matched, dead bool) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "filled", "matched":
		return true, false
	case "unmatched", "canceled", "cancelled", "canceled_market_resolved", "expired", "failed", "rejected", "invalidated", "invalid", "create_failed":
		return false, true
	default:
		return false, false
	}
}

func polyReadFill(ctx context.Context, poly httprepo.PolymarketRepo, cred PolyCreds, token, orderID string) (fill float64, status string) {
	detail, err := poly.GetOrderById(ctx, httpentity.GetOrderReq{OrderID: orderID}, cred.Account)
	if err == nil && detail != nil {
		fill = book.ParseNum(detail.Order.SizeMatched)
		status = strings.TrimSpace(string(detail.Order.Status))
	}
	if fill > 0 {
		return fill, status
	}
	traded := polyTradeFill(ctx, poly, cred, token, orderID)
	if traded > fill {
		fill = traded
	}
	return fill, status
}

func polyTradeFill(ctx context.Context, poly httprepo.PolymarketRepo, cred PolyCreds, token, orderID string) float64 {
	resp, err := poly.GetTrades(ctx, httpentity.GetTradesReq{TokenID: token, Limit: 100}, cred.Account)
	if err != nil || resp == nil {
		return 0
	}
	var sum float64
	for _, tr := range resp.Trades {
		if !strings.EqualFold(strings.TrimSpace(tr.TakerOrderID), orderID) || strings.EqualFold(tr.Status, "FAILED") {
			continue
		}
		if sz := book.ParseNum(tr.Size); sz > 0 {
			sum += sz
		}
	}
	if math.IsNaN(sum) || math.IsInf(sum, 0) || sum < 0 {
		return 0
	}
	return sum
}

// SendKalshi 向 Kalshi 发 IOC。
func SendKalshi(kalshi httprepo.KalshiRepo, cred KalshiCreds, oc *persistententity.MarketOutcome, yes bool, price, qty float64, sell bool) (watchgroup.SendResult, error) {
	out := watchgroup.SendResult{ClientOrderID: newClientOrderID()}
	if kalshi == nil || oc == nil || qty <= 0 || !cred.OK {
		return out, nil
	}
	preAPI := time.Now().UnixMilli()
	ticker := strings.TrimSpace(oc.PlatformMarketOutcomeID)
	side := "bid"
	px := price
	if yes && sell {
		side = "ask"
		px = 0.01
	}
	if !yes && !sell {
		side = "ask"
		px = 1 - price
	}
	if !yes && sell {
		side = "bid"
		px = 0.99
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := kalshi.PlaceOrder(ctx, httpentity.KalshiPlaceOrderReq{
		Ticker:                  ticker,
		ClientOrderID:           out.ClientOrderID,
		Side:                    side,
		Count:                   strconv.FormatFloat(qty, 'f', 2, 64),
		Price:                   strconv.FormatFloat(px, 'f', 4, 64),
		TimeInForce:             "immediate_or_cancel",
		SelfTradePreventionType: "taker_at_cross",
	}, cred.Account)
	if err != nil || resp == nil {
		if err == nil {
			err = errEmptyOrder
		}
		known := time.Now().UnixMilli()
		out.Timing = watchgroup.LegTiming{PreAPIMS: preAPI, KnownMS: known, ExchangeMS: known}
		return out, err
	}
	out.PlatformOrderID = strings.TrimSpace(resp.OrderID)
	if cid := strings.TrimSpace(resp.ClientOrderID); cid != "" {
		out.ClientOrderID = cid
	}
	out.Fill = book.ParseNum(resp.FillCountFp)
	known := time.Now().UnixMilli()
	out.Timing = watchgroup.LegTiming{PreAPIMS: preAPI, KnownMS: known, ExchangeMS: known}
	return out, nil
}

// PredictSlippage 共用绝对价格滑点（config_strategy_threshold.predict_polymarket_sxbet_slippage_bps）。
// Abs=0.03 表示限价可上浮到 price+0.03（例：0.50→0.53）；键名带 _bps，语义是绝对值不是百分比。
// Predict 发单固定 isMinAmountOut=false（固定份额、滑点体现在多付 USDC）。
type PredictSlippage struct {
	Abs float64 // 绝对价格上浮（非百分比）
}

// SendPredict Predict.fun MARKET（未成交取消≈FAK）；price=限价，qty=平台份额。
// 深度由策略内存簿 SizeCheck 保证；此处把 outcome.config 里的签名参数带上，避免发单再 REST 拉盘口/市场。
func SendPredict(predict httprepo.PredictRepo, cred PredictCreds, oc *persistententity.MarketOutcome, yes bool, price, qty float64, sell bool, slip PredictSlippage) (watchgroup.SendResult, error) {
	out := watchgroup.SendResult{ClientOrderID: newClientOrderID()}
	if predict == nil || oc == nil || qty <= 0 || !cred.OK {
		return out, nil
	}
	token := strings.TrimSpace(oc.YesTokenID)
	if !yes {
		token = strings.TrimSpace(oc.NoTokenID)
	}
	preAPI := time.Now().UnixMilli()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := predict.PlaceMarketOrder(ctx, cred.Account, httprepo.PredictMarketOrderReq{
		MarketID:       strings.TrimSpace(oc.PlatformMarketOutcomeID),
		TokenID:        token,
		BuyYes:         yes,
		Sell:           sell,
		PriceLimit:     price,
		Quantity:       qty,
		SlippageBps:    AbsoluteSlipToPredictBps(price, slip.Abs, sell, false),
		IsMinAmountOut: false,
		Market:         predictMarketMeta(oc),
	})
	if err != nil || resp == nil {
		if err == nil {
			err = errEmptyOrder
		}
		known := time.Now().UnixMilli()
		out.Timing = watchgroup.LegTiming{PreAPIMS: preAPI, KnownMS: known}
		return out, err
	}
	// Predict 查单走 hash；成交以 GetOrderByHash.amountFilled 为准（受理≠成交）。
	out.PlatformOrderID = strings.TrimSpace(resp.OrderHash)
	if out.PlatformOrderID == "" {
		out.PlatformOrderID = strings.TrimSpace(resp.OrderID)
	}
	if out.PlatformOrderID != "" {
		out.Fill = pollPredictFill(ctx, predict, cred.Account, out.PlatformOrderID, qty)
	}
	// REST 查单没有交易所终态时间，KnownMS 是本机获知时间。
	out.Timing = watchgroup.LegTiming{PreAPIMS: preAPI, KnownMS: time.Now().UnixMilli()}
	return out, nil
}

// pollPredictFill 下单后短轮询查单：FILLED/有 amountFilled 即返回；CANCELLED 等终态停。
func pollPredictFill(ctx context.Context, predict httprepo.PredictRepo, acc httpentity.PredictAccount, orderHash string, qty float64) (fill float64) {
	if predict == nil || strings.TrimSpace(orderHash) == "" {
		return 0
	}
	for i := 0; i < 6; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return fill
			case <-time.After(500 * time.Millisecond):
			}
		}
		d, err := predict.GetOrderByHash(ctx, acc, orderHash)
		if err != nil || d == nil {
			continue
		}
		if d.AmountFilled > 0 {
			fill = d.AmountFilled
			if qty > 0 && fill > qty {
				fill = qty
			}
		}
		st := strings.ToUpper(strings.TrimSpace(d.Status))
		switch st {
		case "FILLED":
			if fill > 0 {
				return fill
			}
		case "CANCELLED", "CANCELED", "EXPIRED", "INVALIDATED":
			return fill
		}
	}
	return fill
}

func orderIDFromErrMsg(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}
	// body: {"error":"...","orderID":"0x..."}
	const key = `"orderID"`
	i := strings.Index(msg, key)
	if i < 0 {
		i = strings.Index(msg, `"orderId"`)
		if i < 0 {
			return ""
		}
	}
	rest := msg[i:]
	colon := strings.Index(rest, ":")
	if colon < 0 {
		return ""
	}
	rest = strings.TrimSpace(rest[colon+1:])
	if !strings.HasPrefix(rest, `"`) {
		return ""
	}
	rest = rest[1:]
	end := strings.Index(rest, `"`)
	if end <= 0 {
		return ""
	}
	oid := strings.TrimSpace(rest[:end])
	if oid == "" || strings.EqualFold(oid, "null") {
		return ""
	}
	return oid
}

// SendSxbet SX Bet LIMIT+IOC（waitForOutcome）；qty=USDC stake。
func SendSxbet(sxbet httprepo.SxbetRepo, cred SxbetCreds, oc *persistententity.MarketOutcome, yes bool, price, qty float64) (watchgroup.SendResult, error) {
	out := watchgroup.SendResult{ClientOrderID: newClientOrderID()}
	if sxbet == nil || oc == nil || qty <= 0 || !cred.OK {
		return out, nil
	}
	preAPI := time.Now().UnixMilli()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := sxbet.PlaceIOCOrder(ctx, cred.Account, httpentity.SxbetPlaceOrderReq{
		MarketHash:    strings.TrimSpace(oc.PlatformMarketOutcomeID),
		BuyYes:        yes,
		Price:         price,
		Quantity:      qty,
		ClientOrderID: out.ClientOrderID,
	})
	known := time.Now().UnixMilli()
	out.Timing = watchgroup.LegTiming{PreAPIMS: preAPI, KnownMS: known, ExchangeMS: known}
	if err != nil || resp == nil {
		if err == nil {
			err = errEmptyOrder
		}
		return out, err
	}
	out.PlatformOrderID = strings.TrimSpace(resp.OrderID)
	if resp.FillQty > 0 {
		out.Fill = resp.FillQty
	}
	return out, nil
}

// SendOnOutcome 在一条 market_outcome 上买 YES 或 NO（LIMIT+立刻成交）。
func SendOnOutcome(
	poly httprepo.PolymarketRepo, kalshi httprepo.KalshiRepo, predict httprepo.PredictRepo, sxbet httprepo.SxbetRepo,
	polyCred PolyCreds, kalshiCred KalshiCreds, predictCred PredictCreds, sxbetCred SxbetCreds,
	oc *persistententity.MarketOutcome, yes bool, price, qty float64, negRisk bool, predictSlip PredictSlippage,
) (watchgroup.SendResult, error) {
	if oc == nil {
		return watchgroup.SendResult{}, nil
	}
	if strings.EqualFold(oc.Platform, appcommon.PlatformKalshi) {
		return SendKalshi(kalshi, kalshiCred, oc, yes, price, qty, false)
	}
	if strings.EqualFold(oc.Platform, appcommon.PlatformPredict) {
		return SendPredict(predict, predictCred, oc, yes, price, qty, false, predictSlip)
	}
	if strings.EqualFold(oc.Platform, appcommon.PlatformSxbet) {
		// SX IOC：percentageOdds = 最差可接受价；文档明确可按更优价成交且份额/stake 语义固定。
		return SendSxbet(sxbet, sxbetCred, oc, yes, limitPriceWithAbsSlip(price, predictSlip.Abs), qty)
	}
	token := strings.TrimSpace(oc.YesTokenID)
	if !yes {
		token = strings.TrimSpace(oc.NoTokenID)
	}
	// Poly BUY：限价=卖一+abs（与 Predict/SX 同配置）；makerAmount≈限价×size，吃更优价时预算上浮、份数可能略多。
	return SendPoly(poly, polyCred, token, limitPriceWithAbsSlip(price, predictSlip.Abs), qty, true, negRisk)
}

// LimitPriceWithAbsSlip 返回发单所用的绝对滑点限价，供开仓前风控试算复用。
func LimitPriceWithAbsSlip(price, abs float64) float64 {
	return limitPriceWithAbsSlip(price, abs)
}

// limitPriceWithAbsSlip 买入限价绝对上浮：price+abs，封顶 0.99（Poly / SX 等限价吃单）。
func limitPriceWithAbsSlip(price, abs float64) float64 {
	if !(price > 0) {
		return price
	}
	if !(abs > 0) {
		return price
	}
	out := price + abs
	if out >= 1 {
		return 0.99
	}
	return out
}

// AbsoluteSlipToPredictBps 把绝对价格滑点反算成 Predict API 的 slippageBps（策略固定份额：isMinAmountOut=false）。
// 买/卖：最差均价 = price*(1±s) → s = abs/price
func AbsoluteSlipToPredictBps(price, abs float64, sell, isMinAmountOut bool) int64 {
	if !(price > 0) || !(abs > 0) {
		return 0
	}
	var s float64
	if sell || !isMinAmountOut {
		s = abs / price
	} else {
		s = abs / (price + abs)
	}
	if s <= 0 {
		return 0
	}
	if s >= 1 {
		return 10_000
	}
	bps := int64(math.Round(s * 10_000))
	if bps > 10_000 {
		bps = 10_000
	}
	if bps < 0 {
		return 0
	}
	return bps
}

// FlattenOnOutcome 单边成交后在该 outcome 上反向平仓。
func FlattenOnOutcome(
	poly httprepo.PolymarketRepo, kalshi httprepo.KalshiRepo, predict httprepo.PredictRepo, sxbet httprepo.SxbetRepo,
	polyCred PolyCreds, kalshiCred KalshiCreds, predictCred PredictCreds, sxbetCred SxbetCreds,
	oc *persistententity.MarketOutcome, boughtYes bool, mine, other float64, negRisk bool, predictSlip PredictSlippage,
) {
	if oc == nil || mine <= 0 || other > 0 {
		return
	}
	if strings.EqualFold(oc.Platform, appcommon.PlatformKalshi) {
		_, _ = SendKalshi(kalshi, kalshiCred, oc, boughtYes, 0.01, mine, true)
		return
	}
	if strings.EqualFold(oc.Platform, appcommon.PlatformPredict) {
		_, _ = SendPredict(predict, predictCred, oc, boughtYes, 0.01, mine, true, predictSlip)
		return
	}
	if strings.EqualFold(oc.Platform, appcommon.PlatformSxbet) {
		_, _ = SendSxbet(sxbet, sxbetCred, oc, !boughtYes, 0.99, mine)
		return
	}
	token := strings.TrimSpace(oc.YesTokenID)
	if !boughtYes {
		token = strings.TrimSpace(oc.NoTokenID)
	}
	_, _ = SendPoly(poly, polyCred, token, 0.01, mine, false, negRisk)
}

// ReadNegRisk 从盘口配置读出 negRisk。
func ReadNegRisk(cfg *string) bool {
	if cfg == nil || strings.TrimSpace(*cfg) == "" {
		return false
	}
	var body struct {
		NegRisk bool `json:"negRisk"`
	}
	if err := json.Unmarshal([]byte(*cfg), &body); err != nil {
		return false
	}
	return body.NegRisk
}

// predictMarketMeta 从 market_outcome.config 读签名参数；字段不全则返回 nil，由客户端走缓存 GetMarket。
func predictMarketMeta(oc *persistententity.MarketOutcome) *httprepo.PredictMarketMeta {
	if oc == nil || oc.Config == nil || strings.TrimSpace(*oc.Config) == "" {
		return nil
	}
	var cfg struct {
		FeeRateBps     *int  `json:"feeRateBps"`
		IsNegRisk      *bool `json:"isNegRisk"`
		IsYieldBearing *bool `json:"isYieldBearing"`
		NegRisk        *bool `json:"negRisk"`
	}
	if err := json.Unmarshal([]byte(*oc.Config), &cfg); err != nil || cfg.FeeRateBps == nil {
		return nil
	}
	neg := false
	if cfg.IsNegRisk != nil {
		neg = *cfg.IsNegRisk
	} else if cfg.NegRisk != nil {
		neg = *cfg.NegRisk
	} else {
		return nil
	}
	yield := false
	if cfg.IsYieldBearing != nil {
		yield = *cfg.IsYieldBearing
	} else {
		return nil
	}
	return &httprepo.PredictMarketMeta{
		FeeRateBps:     *cfg.FeeRateBps,
		IsNegRisk:      neg,
		IsYieldBearing: yield,
	}
}
