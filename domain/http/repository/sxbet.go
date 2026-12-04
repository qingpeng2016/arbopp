package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

// SxbetListActiveMarketsParams GET /markets/active 查询参数。
type SxbetListActiveMarketsParams struct {
	LeagueID      int
	EventID       string
	SportIDs      []int
	Types         []int
	OnlyMainLine  bool
	LiveOnly      bool
	PageSize      int
	PaginationKey string
	GameTimeAfter int64
}

// SxbetPlaceOrderResult 发单结果（IOC + waitForOutcome）。
type SxbetPlaceOrderResult struct {
	OrderID  string
	Status   string
	FillQty  float64 // 策略份额口径（base units / 1e6）
	State    string
	RawError string
}

// SxbetRepo SX Bet REST（公开市场数据无需 API Key；下单/盘口快照等另需 x-sx-api-key）。
type SxbetRepo interface {
	APIKey() string
	GetActiveMarkets(ctx context.Context, params SxbetListActiveMarketsParams) (*entity.SxbetActiveMarketsResponse, error)
	GetActiveLeagues(ctx context.Context) ([]entity.SxbetLeague, error)
	GetSports(ctx context.Context) ([]entity.SxbetSport, error)
	GetRealtimeToken(ctx context.Context) (string, error)
	GetOrderbookSnapshot(ctx context.Context, marketHash string) (*entity.SxbetOrderbookV3, error)
	// GetBestOdds 批量查询两边最优挂单，每批最多 100 个 marketHash。
	GetBestOdds(ctx context.Context, marketHashes []string) ([]entity.SxbetBestOdds, error)
	GetMetadataObv3(ctx context.Context) (*entity.SxbetMetadataObv3, error)
	// PlaceIOCOrder LIMIT+IOC（当场能成交多少是多少），waitForOutcome 取成交量。
	PlaceIOCOrder(ctx context.Context, acc entity.SxbetAccount, req entity.SxbetPlaceOrderReq) (*SxbetPlaceOrderResult, error)
	// PlaceGTCOrder LIMIT+GTC 挂单（Maker，支持 postOnly=true，0 延迟进簿）。
	PlaceGTCOrder(ctx context.Context, acc entity.SxbetAccount, req entity.SxbetPlaceOrderReq) (*SxbetPlaceOrderResult, error)
	// CancelOrdersByID DELETE /orders-v3 按 orderId 批量撤单（同步等待引擎确认）。
	CancelOrdersByID(ctx context.Context, acc entity.SxbetAccount, orderIDs []string) (*entity.SxbetCancelOrdersData, error)
	// CancelAllOrders DELETE /orders-v3/all 撤光当前账号全部挂单。
	CancelAllOrders(ctx context.Context, acc entity.SxbetAccount) error
	// SendHeartbeat POST /heartbeat/v3 续期或关闭（timeoutSeconds=0）断线全撤保护。
	SendHeartbeat(ctx context.Context, acc entity.SxbetAccount, timeoutSeconds int) (*entity.SxbetHeartbeatData, error)
	// GetUserFees GET /user/fees-v3 查询账号级 Maker/Taker 费率。
	GetUserFees(ctx context.Context, acc entity.SxbetAccount) (*entity.SxbetUserFees, error)
	// GetActiveOrders GET /orders-v3 查询当前活跃挂单（marketHash 可空）。
	GetActiveOrders(ctx context.Context, acc entity.SxbetAccount, marketHash string) ([]entity.SxbetOrderView, error)
	// GetOrderByID GET /orders-v3/{orderId}；INACTIVE 后约 10–20 分钟仍可查。
	GetOrderByID(ctx context.Context, acc entity.SxbetAccount, orderID string) (*SxbetOrderFill, error)
	// GetFillsByOrderID GET /fills-v3?orderId=
	GetFillsByOrderID(ctx context.Context, acc entity.SxbetAccount, orderID string) (*SxbetOrderFill, error)
}

// SxbetOrderFill 查单/成交回补。
type SxbetOrderFill struct {
	OrderID      string
	Status       string
	FillQty      float64 // USDC stake（实际投入本金）
	NetPayoutQty float64 // 净兑付份额（优先取 fills-v3 netReturnAmount，与 orders.qty 同口径）
	AvgPrice     float64 // 净份额单价（FillQty / NetPayoutQty，乘以 NetPayoutQty 等于真实本金）
	FeeUSDT      float64 // ceRefundFee 等已付费汇总
	RawError     string
}
