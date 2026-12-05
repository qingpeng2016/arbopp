package entity

// SxbetAccount SX Bet 发单身份（EOA 私钥签名 + API Key；交易走已部署 proxy）。
type SxbetAccount struct {
	APIKey       string
	PrivateKey   string
	EOAAddress   string
	ProxyAddress string
}

// SxbetMetadataObv3 GET /metadata/obv3 data。
type SxbetMetadataObv3 struct {
	ChainID     int64                `json:"chainId"`
	Domain      SxbetEIP712Domain    `json:"domain"`
	ActiveAsset SxbetActiveAssetMeta `json:"activeAsset"`
}

// SxbetEIP712Domain EIP-712 domain（直接用于签名）。
type SxbetEIP712Domain struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	ChainID           int64  `json:"chainId"`
	VerifyingContract string `json:"verifyingContract"`
}

// SxbetActiveAssetMeta 结算资产。
type SxbetActiveAssetMeta struct {
	Symbol        string `json:"symbol"`
	BaseToken     string `json:"baseToken"`
	EscrowAddress string `json:"escrowAddress"`
	Decimals      int    `json:"decimals"`
}

// SxbetMetadataResponse GET /metadata/obv3。
type SxbetMetadataResponse struct {
	Status string            `json:"status"`
	Data   SxbetMetadataObv3 `json:"data"`
}

// SxbetCreateOrderItem POST /orders-v3 单笔。
type SxbetCreateOrderItem struct {
	MarketHash               string `json:"marketHash"`
	Maker                    string `json:"maker"`
	TotalBetSize             string `json:"totalBetSize"`
	PercentageOdds           string `json:"percentageOdds"`
	Salt                     string `json:"salt"`
	Expiry                   int64  `json:"expiry"`
	BaseToken                string `json:"baseToken"`
	IsMakerBettingOutcomeOne bool   `json:"isMakerBettingOutcomeOne"`
	TimeInForce              string `json:"timeInForce"`
	PostOnly                 bool   `json:"postOnly,omitempty"`
	OrderSignature           string `json:"orderSignature"`
	ClientOrderID            string `json:"clientOrderId,omitempty"`
}

// SxbetCreateOrdersRequest POST /orders-v3。
type SxbetCreateOrdersRequest struct {
	Orders         []SxbetCreateOrderItem `json:"orders"`
	WaitForOutcome bool                   `json:"waitForOutcome,omitempty"`
	MaxWaitTime    int                    `json:"maxWaitTime,omitempty"`
}

// SxbetCreateOrderOutcome waitForOutcome 时的匹配结果。
type SxbetCreateOrderOutcome struct {
	State           string   `json:"state"`
	RemainingAmount string   `json:"remainingAmount,omitempty"`
	FillAmount      string   `json:"fillAmount,omitempty"`
	BlendedOdds     string   `json:"blendedOdds,omitempty"`
	MatchIDs        []string `json:"matchIds,omitempty"`
	TradeID         string   `json:"tradeId,omitempty"`
	CancelReason    string   `json:"cancelReason,omitempty"`
}

// SxbetCreateOrderResult 单笔提交结果。
type SxbetCreateOrderResult struct {
	OrderID       string                   `json:"orderId"`
	Status        string                   `json:"status"`
	FailureReason string                   `json:"failureReason,omitempty"`
	CommandID     string                   `json:"commandId"`
	ClientOrderID string                   `json:"clientOrderId,omitempty"`
	Outcome       *SxbetCreateOrderOutcome `json:"outcome,omitempty"`
}

// SxbetCreateOrdersResponse POST /orders-v3。
type SxbetCreateOrdersResponse struct {
	Status string `json:"status"`
	Data   struct {
		Orders []SxbetCreateOrderResult `json:"orders"`
	} `json:"data"`
}

// SxbetPlaceOrderReq 策略侧发单请求（IOC 吃单或 GTC+PostOnly 挂单）。
type SxbetPlaceOrderReq struct {
	MarketHash    string
	BuyYes        bool    // true=outcomeOne；false=outcomeTwo(NO)
	Price         float64 // 隐含概率 0~1（percentageOdds）
	Quantity      float64 // USDC stake（写入 totalBetSize，非净兑付份额）
	ClientOrderID string  // 可选，原样回传
	PostOnly      bool    // 仅 GTC 挂单有效：true 时撞盘直接拒单（POST_ONLY_WOULD_CROSS）
	ExpirySec     int64   // 可选，相对当前秒数；<=0 使用默认 3600s
}

// SxbetGetOrderResponse GET /orders-v3/{orderId}。
type SxbetGetOrderResponse struct {
	Status string         `json:"status"`
	Data   SxbetOrderView `json:"data"`
}

// SxbetOrderView 订单视图。
type SxbetOrderView struct {
	ID                  string  `json:"id,omitempty"`
	OrderID             string  `json:"orderId,omitempty"`
	MarketHash          string  `json:"marketHash,omitempty"`
	IsBettingOutcomeOne bool    `json:"isBettingOutcomeOne,omitempty"`
	PercentageOdds      string  `json:"percentageOdds,omitempty"`
	Status              string  `json:"status"` // ACTIVE / INACTIVE / …
	InactiveReason      *string `json:"inactiveReason,omitempty"`
	TotalBetSize        string  `json:"totalBetSize"`
	RemainingSize       string  `json:"remainingSize"`
	FillAmount          string  `json:"fillAmount"`
	ClientOrderID       string  `json:"clientOrderId,omitempty"`
}

// EffectiveOrderID 兼容列表返回 id 与单查返回 orderId。
func (v SxbetOrderView) EffectiveOrderID() string {
	if v.OrderID != "" {
		return v.OrderID
	}
	return v.ID
}

// SxbetListOrdersResponse GET /orders-v3。
type SxbetListOrdersResponse struct {
	Status string `json:"status"`
	Data   struct {
		Orders        []SxbetOrderView `json:"orders"`
		PaginationKey string           `json:"paginationKey"`
		NextKey       string           `json:"nextKey"`
	} `json:"data"`
}

// SxbetCancelOrderItem DELETE /orders-v3 单笔。
type SxbetCancelOrderItem struct {
	OrderID string `json:"orderId"`
}

// SxbetCancelOrdersRequest DELETE /orders-v3。
type SxbetCancelOrdersRequest struct {
	Orders []SxbetCancelOrderItem `json:"orders"`
}

// SxbetCancelOrdersData DELETE /orders-v3 data。
type SxbetCancelOrdersData struct {
	Cancelled []struct {
		OrderID   string `json:"orderId"`
		CommandID string `json:"commandId"`
	} `json:"cancelled"`
	NotCancelled []struct {
		OrderID string `json:"orderId"`
		Reason  string `json:"reason"`
	} `json:"notCancelled"`
	Unconfirmed []struct {
		OrderID string `json:"orderId"`
	} `json:"unconfirmed"`
}

// SxbetCancelOrdersResponse DELETE /orders-v3。
type SxbetCancelOrdersResponse struct {
	Status string                `json:"status"`
	Data   SxbetCancelOrdersData `json:"data"`
}

// SxbetHeartbeatRequest POST /heartbeat/v3。
type SxbetHeartbeatRequest struct {
	TimeoutSeconds int `json:"timeoutSeconds"`
}

// SxbetHeartbeatData POST /heartbeat/v3 data。
type SxbetHeartbeatData struct {
	ProxyAddress   string `json:"proxyAddress"`
	TimeoutSeconds int    `json:"timeoutSeconds"`
	ExpiresAt      string `json:"expiresAt"`
}

// SxbetHeartbeatResponse POST /heartbeat/v3。
type SxbetHeartbeatResponse struct {
	Status string             `json:"status"`
	Data   SxbetHeartbeatData `json:"data"`
}

// SxbetUserFees GET /user/fees-v3 data（字符串小数，null 表示 0）。
type SxbetUserFees struct {
	MakerPayoutFee       *string `json:"makerPayoutFee"`
	TakerPayoutFee       *string `json:"takerPayoutFee"`
	MakerParlayPayoutFee *string `json:"makerParlayPayoutFee"`
	TakerParlayPayoutFee *string `json:"takerParlayPayoutFee"`
	RefundFee            *string `json:"refundFee"`
}

// SxbetUserFeesResponse GET /user/fees-v3。
type SxbetUserFeesResponse struct {
	Status string        `json:"status"`
	Data   SxbetUserFees `json:"data"`
}

// SxbetGetFillsResponse GET /fills-v3。
type SxbetGetFillsResponse struct {
	Status string `json:"status"`
	Data   struct {
		Fills []SxbetFillV3 `json:"fills"`
	} `json:"data"`
}

// SxbetFillV3 单笔 fill。
type SxbetFillV3 struct {
	ID                string `json:"id"`
	OrderID           string `json:"orderId"`
	Status            string `json:"status"`
	FillAmount        string `json:"fillAmount"`
	FillOdds          string `json:"fillOdds"`
	ReturnAmount      string `json:"returnAmount"`
	NetReturnAmount   string `json:"netReturnAmount"`
	CeRefundFeeAmount string `json:"ceRefundFeeAmount"`
}
