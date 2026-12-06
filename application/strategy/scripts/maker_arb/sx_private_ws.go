package makerarb

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/centrifugal/centrifuge-go"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"go.uber.org/zap"
)

const (
	sxRealtimeWSURL = "wss://realtime.sx.bet/connection/websocket"
	sxOddsScale     = 1e20
	sxUSDCScale     = 1e6
)

// SXOrderEvent account:orders_v3_#{address} 解析后的订单状态变更事件。
type SXOrderEvent struct {
	OrderID             string
	MarketHash          string
	IsBettingOutcomeOne bool
	Odds                float64
	TotalBetUSDC        float64
	RemainingUSDC       float64
	Status              string // PENDING / ACTIVE / INACTIVE
	InactiveReason      string // FILLED / USER_REQUESTED / POST_ONLY_WOULD_CROSS / MARKET_HALTED / EVENT_LIFECYCLE / HEARTBEAT_TIMEOUT / ...
	ClientOrderID       string
	EventID             string
}

// SXFillEvent account:fills_v3_#{address} 解析后的逐笔成交事件。
type SXFillEvent struct {
	FillID              string
	MatchID             string
	OrderID             string
	TradeID             string
	MarketHash          string
	IsBettingOutcomeOne bool
	IsMaker             bool
	Status              string // MATCHED / LOCKED / FAILED / SETTLED
	StakeUSDC           float64
	FillOdds            float64
	ReturnUSDC          float64
	NetReturnUSDC       float64 // 净兑付份额（与 Polymarket shares 1:1 对应）
	NetShares           float64 // 最终用于对冲的净份额
	AvgPrice            float64 // 实际每份本金（StakeUSDC / NetShares）
	CeRefundFeeUSDC     float64
	ClientOrderID       string
	ReceivedAt          time.Time
	// ForceLive 重启回补的真实成交：即使当前配置是模拟盘，也按实盘去 Poly 对冲。
	ForceLive bool
	// BoundPolyMaxSignPrice 挂单时绑定的第一枪最高签单价（dynamic_sizing 使用）。
	BoundPolyMaxSignPrice float64
	// BoundPolyMaxSignPrices 3 腿合成套利时每条 Poly 腿绑定的最高签单价。
	BoundPolyMaxSignPrices []float64
	// BoundRoute 挂单时绑定的必然事件对冲路径（1 腿或 2 腿 Poly；为空时退化为 pair 默认路径）。
	BoundRoute HedgeRoute
	// 成交瞬间盘口（仅内存，供利润表理论深度；不来自交易所推送）
	SnapSXAsk    float64
	SnapSXAskSz  float64
	SnapPolyAsk  float64
	SnapPolyAskSz float64
	SnapPolyBid  float64
	SnapPolyBidSz float64
}

// ParseSXOrderEvent 解析 account:orders_v3_#{address} 推送。
func ParseSXOrderEvent(raw []byte) (SXOrderEvent, bool, error) {
	var env struct {
		Order *struct {
			ID                  string  `json:"id"`
			OrderID             string  `json:"orderId"`
			MarketHash          string  `json:"marketHash"`
			IsBettingOutcomeOne bool    `json:"isBettingOutcomeOne"`
			PercentageOdds      string  `json:"percentageOdds"`
			TotalBetSize        string  `json:"totalBetSize"`
			RemainingSize       string  `json:"remainingSize"`
			Status              string  `json:"status"`
			InactiveReason      *string `json:"inactiveReason"`
			EventID             string  `json:"eventId"`
			ClientOrderID       string  `json:"clientOrderId"`
		} `json:"order"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return SXOrderEvent{}, false, err
	}
	if env.Order == nil {
		return SXOrderEvent{}, false, nil
	}
	o := env.Order
	oid := strings.TrimSpace(o.ID)
	if oid == "" {
		oid = strings.TrimSpace(o.OrderID)
	}
	reason := ""
	if o.InactiveReason != nil {
		reason = strings.ToUpper(strings.TrimSpace(*o.InactiveReason))
	}
	return SXOrderEvent{
		OrderID:             oid,
		MarketHash:          strings.TrimSpace(o.MarketHash),
		IsBettingOutcomeOne: o.IsBettingOutcomeOne,
		Odds:                parseSXOdds(o.PercentageOdds),
		TotalBetUSDC:        parseSXUSDC(o.TotalBetSize),
		RemainingUSDC:       parseSXUSDC(o.RemainingSize),
		Status:              strings.ToUpper(strings.TrimSpace(o.Status)),
		InactiveReason:      reason,
		ClientOrderID:       strings.TrimSpace(o.ClientOrderID),
		EventID:             strings.TrimSpace(o.EventID),
	}, oid != "", nil
}

// ParseSXFillEvent 解析 account:fills_v3_#{address} 推送。
func ParseSXFillEvent(raw []byte, now time.Time) (SXFillEvent, bool, error) {
	var env struct {
		Fill *struct {
			ID                  string `json:"id"`
			MatchID             string `json:"matchId"`
			OrderID             string `json:"orderId"`
			TradeID             string `json:"tradeId"`
			MarketHash          string `json:"marketHash"`
			IsBettingOutcomeOne bool   `json:"isBettingOutcomeOne"`
			IsMaker             bool   `json:"isMaker"`
			Status              string `json:"status"`
			FillAmount          string `json:"fillAmount"`
			FillOdds            string `json:"fillOdds"`
			ReturnAmount        string `json:"returnAmount"`
			NetReturnAmount     string `json:"netReturnAmount"`
			CeRefundFeeAmount   string `json:"ceRefundFeeAmount"`
			ClientOrderID       string `json:"clientOrderId"`
		} `json:"fill"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return SXFillEvent{}, false, err
	}
	if env.Fill == nil {
		return SXFillEvent{}, false, nil
	}
	f := env.Fill
	stake := parseSXUSDC(f.FillAmount)
	odds := parseSXOdds(f.FillOdds)
	ret := parseSXUSDC(f.ReturnAmount)
	netRet := parseSXUSDC(f.NetReturnAmount)
	netShares := netRet
	if netShares <= 0 {
		netShares = ret
	}
	if netShares <= 0 && stake > 0 && odds > 0 && odds < 1 {
		netShares = stake / odds
	}
	avgPrice := odds
	if stake > 0 && netShares > 0 {
		avgPrice = stake / netShares
	}
	fillID := strings.TrimSpace(f.ID)
	if fillID == "" && f.MatchID != "" && f.OrderID != "" {
		fillID = f.MatchID + ":" + f.OrderID
	}
	return SXFillEvent{
		FillID:              fillID,
		MatchID:             strings.TrimSpace(f.MatchID),
		OrderID:             strings.TrimSpace(f.OrderID),
		TradeID:             strings.TrimSpace(f.TradeID),
		MarketHash:          strings.TrimSpace(f.MarketHash),
		IsBettingOutcomeOne: f.IsBettingOutcomeOne,
		IsMaker:             f.IsMaker,
		Status:              strings.ToUpper(strings.TrimSpace(f.Status)),
		StakeUSDC:           stake,
		FillOdds:            odds,
		ReturnUSDC:          ret,
		NetReturnUSDC:       netRet,
		NetShares:           netShares,
		AvgPrice:            avgPrice,
		CeRefundFeeUSDC:     parseSXUSDC(f.CeRefundFeeAmount),
		ClientOrderID:       strings.TrimSpace(f.ClientOrderID),
		ReceivedAt:          now,
	}, fillID != "" && strings.TrimSpace(f.OrderID) != "", nil
}

func parseSXUSDC(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return v / sxUSDCScale
}

func parseSXOdds(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return v / sxOddsScale
}

// FormatSXPrivateChannels 生成 SX Bet OBv3 校验和地址对应的私有频道名。
// 官方文档明确要求：address 必须是 checksummed EOA 地址，且包含 `#`。
func FormatSXPrivateChannels(eoaAddress string) (ordersCh, fillsCh string, err error) {
	raw := strings.TrimSpace(eoaAddress)
	if !common.IsHexAddress(raw) {
		return "", "", fmt.Errorf("sxbet private ws: invalid eoa address %q", eoaAddress)
	}
	checksummed := common.HexToAddress(raw).Hex()
	return "account:orders_v3_#" + checksummed, "account:fills_v3_#" + checksummed, nil
}

// StreamSXPrivateAccount 订阅当前账号的 orders_v3 与 fills_v3 私有流（支持自动重连）。
func StreamSXPrivateAccount(
	ctx context.Context,
	api httprepo.SxbetRepo,
	eoaAddress string,
	onOrder func(SXOrderEvent),
	onFill func(SXFillEvent),
) error {
	if api == nil {
		return fmt.Errorf("sxbet private ws: nil api")
	}
	if strings.TrimSpace(api.APIKey()) == "" {
		return fmt.Errorf("sxbet private ws: missing api key")
	}
	ordersCh, fillsCh, err := FormatSXPrivateChannels(eoaAddress)
	if err != nil {
		return err
	}
	client := centrifuge.NewJsonClient(sxRealtimeWSURL, centrifuge.Config{
		GetToken: func(centrifuge.ConnectionTokenEvent) (string, error) {
			return api.GetRealtimeToken(ctx)
		},
		HandshakeTimeout: 10 * time.Second,
		ReadTimeout:      15 * time.Second,
		WriteTimeout:     5 * time.Second,
	})
	client.OnError(func(e centrifuge.ErrorEvent) {
		logger.WarnZ(ctx, "maker_arb-sxbet-private-ws-error", zap.Error(e.Error))
	})
	if err := client.Connect(); err != nil {
		client.Close()
		return err
	}
	defer client.Close()

	subCfg := centrifuge.SubscriptionConfig{Recoverable: true}

	orderSub, err := client.NewSubscription(ordersCh, subCfg)
	if err != nil {
		return err
	}
	orderSub.OnPublication(func(e centrifuge.PublicationEvent) {
		ev, ok, err := ParseSXOrderEvent(e.Data)
		if err != nil {
			logger.WarnZ(ctx, "maker_arb-sxbet-order-parse-err", zap.Error(err))
			return
		}
		if ok && onOrder != nil {
			onOrder(ev)
		}
	})
	if err := orderSub.Subscribe(); err != nil {
		return err
	}

	fillSub, err := client.NewSubscription(fillsCh, subCfg)
	if err != nil {
		return err
	}
	fillSub.OnPublication(func(e centrifuge.PublicationEvent) {
		ev, ok, err := ParseSXFillEvent(e.Data, time.Now().UTC())
		if err != nil {
			logger.WarnZ(ctx, "maker_arb-sxbet-fill-parse-err", zap.Error(err))
			return
		}
		if ok && onFill != nil {
			onFill(ev)
		}
	})
	if err := fillSub.Subscribe(); err != nil {
		return err
	}

	<-ctx.Done()
	return ctx.Err()
}
