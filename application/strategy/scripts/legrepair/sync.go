package legrepair

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	apphttp "github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/http"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
)

const (
	TaskName         = "fb_poly_leg_repair"
	thresholdKey     = "fb_poly_leg_repair_threshold"
	defaultThreshold = 0.99
	repairType       = "LEG_REPAIR"
)

type Sync struct {
	orders     persistentrepo.ArbBinaryOrderRepo
	accounts   persistentrepo.AccountRepo
	thresholds persistentrepo.ConfigStrategyThresholdRepo
	poly       httprepo.PolymarketRepo
	bookMu     sync.Mutex
	bookMisses map[string]time.Time
}

const bookNotFoundCooldown = 5 * time.Minute

func NewSync(orders persistentrepo.ArbBinaryOrderRepo, accounts persistentrepo.AccountRepo, thresholds persistentrepo.ConfigStrategyThresholdRepo, poly httprepo.PolymarketRepo) *Sync {
	return &Sync{orders: orders, accounts: accounts, thresholds: thresholds, poly: poly, bookMisses: make(map[string]time.Time)}
}

func (s *Sync) Run(ctx context.Context) {
	if s == nil || s.orders == nil || s.poly == nil {
		return
	}
	creds, ok := s.loadCreds(ctx)
	if !ok {
		return
	}
	s.syncPending(ctx, creds)
	threshold := s.threshold(ctx)
	rows, err := s.orders.ListByStrategyType(ctx, "BINARY_YES_NO")
	if err != nil {
		notification.SendErrorLog(ctx, "fb_poly_leg_repair-list", zap.Error(err))
		return
	}
	groups := make(map[string][]*persistententity.ArbBinaryOrder)
	for _, row := range rows {
		if row == nil || row.IsSim != 0 || row.OrderTrigger != persistententity.OrderTriggerLocal || row.StrategyMode != persistententity.StrategyModeWSTaker {
			continue
		}
		groups[row.ArbOppNo] = append(groups[row.ArbOppNo], row)
	}
	for source, legs := range groups {
		s.repairGroup(ctx, source, legs, threshold, creds)
	}
}

func (s *Sync) threshold(ctx context.Context) float64 {
	if s.thresholds != nil {
		row, err := s.thresholds.FindOne(ctx, nil, map[string]interface{}{"config_key = ?": thresholdKey, "status = ?": 1}, "")
		if err == nil && row.ConfigValue.InexactFloat64() > 0 {
			return row.ConfigValue.InexactFloat64()
		}
	}
	return defaultThreshold
}

func (s *Sync) repairGroup(ctx context.Context, source string, legs []*persistententity.ArbBinaryOrder, threshold float64, cred broker.PolyCreds) {
	if strings.TrimSpace(source) == "" || len(legs) != 2 {
		return
	}
	var filled, empty *persistententity.ArbBinaryOrder
	for _, row := range legs {
		if row.TradeQty.IsPositive() && terminal(row.Status) {
			filled = row
		}
		if row.TradeQty.IsZero() && repairEmptyCandidate(row) {
			empty = row
		}
	}
	if filled == nil || empty == nil || !strings.EqualFold(filled.Platform, appcommon.PlatformFB) || !strings.EqualFold(empty.Platform, appcommon.PlatformPolymarket) {
		return
	}
	px := filled.TradePrice.InexactFloat64()
	if px <= 0 {
		return
	}
	price := threshold - px
	// FB rounds the accepted CNY stake and may return a fill slightly larger
	// than the requested share quantity. The empty leg has zero fill here, so
	// its original planned quantity must not cap the hedge. Use the actual FB
	// fill to avoid leaving the rounding surplus unhedged.
	qty := filled.TradeQty.InexactFloat64()
	if price <= 0.001 || price >= 0.999 || qty <= 0 {
		return
	}
	if s.bookUnavailableRecently(empty.TokenID, time.Now()) {
		return
	}
	// Polymarket validates limit prices against the token's tick size. The
	// hedge price is a safety ceiling, so round down to the nearest legal tick
	// to keep the combined cost within the configured threshold.
	tickSize := 0.01
	if book, err := s.poly.GetOrderBook(ctx, httpentity.GetOrderBookRequest{TokenID: empty.TokenID}); err == nil && book != nil {
		if parsed := parse(book.TickSize); parsed > 0 {
			tickSize = parsed
		}
	} else if status, ok := apphttp.HTTPStatus(err); ok && status == 404 {
		const reason = "polymarket orderbook 404; leg repair cannot be placed for this token"
		if updateErr := s.orders.UpdateFill(ctx, empty.ID, 0, 0, 0, "NO_FILL", reason); updateErr != nil {
			notification.SendErrorLog(ctx, "fb_poly_leg_repair-mark-no-fill-failed",
				zap.Uint("order_id", empty.ID), zap.String("token_id", empty.TokenID), zap.Error(updateErr))
			return
		}
		s.rememberBookUnavailable(empty.TokenID, time.Now())
		return
	}
	price = floorToTick(price, tickSize)
	// PlaceOrder converts the limit price and size to integer token and USDC
	// amounts. A quantity with more decimal places than the market tick can be
	// truncated during that conversion, changing an apparently aligned price
	// such as 0.81 into an invalid effective price such as 0.809628. Align the
	// quantity to the tick precision before signing the order.
	price, qty = alignPriceQtyForTick(price, qty, tickSize)
	if price <= 0.001 || price >= 0.999 {
		return
	}
	if qty <= 0 {
		return
	}
	repair := &persistententity.ArbBinaryOrder{
		StrategyType: repairType, StrategyMode: persistententity.StrategyModeWSTaker,
		ArbOppNo: fmt.Sprintf("leg-repair-%d", empty.ID), MapKey: empty.MapKey, SideNo: empty.SideNo,
		Platform: appcommon.PlatformPolymarket, PlatformMarketOutcomeID: empty.PlatformMarketOutcomeID, TokenID: empty.TokenID,
		ClientOrderID: fmt.Sprintf("leg-repair-%d", empty.ID), Side: empty.Side, Action: "BUY",
		Price: decimal.NewFromFloat(price).Round(8), Qty: decimal.NewFromFloat(qty).Round(8), Status: "PENDING",
		OrderTrigger: persistententity.OrderTriggerLocal, IsSim: 0, SentAt: time.Now(), ErrMsg: fmt.Sprintf("source=%s threshold=%g filled_price=%g", source, threshold, px),
	}
	claimed, err := s.orders.ClaimRepair(ctx, source, filled.ID, empty.ID, repair)
	if err != nil || !claimed {
		return
	}
	req := httpentity.PlaceOrderReq{TokenID: empty.TokenID, LimitPrice: formatOrderValue(price), LimitSize: formatOrderValue(qty), Side: "BUY", OrderType: "GTC", PostOnly: true, IsMarket: false, NegRisk: false}
	resp, err := s.poly.PlaceOrder(ctx, req, cred.Account)
	if err != nil || resp == nil || strings.TrimSpace(resp.OrderID) == "" {
		msg := "supplement order failed"
		if err != nil {
			msg += ": " + err.Error()
		}
		_ = s.orders.UpdateFill(ctx, repair.ID, 0, 0, 0, "ERROR", msg)
		return
	}
	_ = s.orders.UpdateFromHedgeAck(ctx, repair.ID, 0, 0, price, "PENDING", "", strings.TrimSpace(resp.OrderID), repair.ClientOrderID)
}

func (s *Sync) bookUnavailableRecently(token string, now time.Time) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	s.bookMu.Lock()
	defer s.bookMu.Unlock()
	seen, ok := s.bookMisses[token]
	return ok && now.Sub(seen) < bookNotFoundCooldown
}

func (s *Sync) rememberBookUnavailable(token string, now time.Time) {
	token = strings.TrimSpace(token)
	if token == "" {
		return
	}
	s.bookMu.Lock()
	if s.bookMisses == nil {
		s.bookMisses = make(map[string]time.Time)
	}
	s.bookMisses[token] = now
	s.bookMu.Unlock()
}

// repairEmptyCandidate excludes an in-flight exchange order from repair. A
// pending row without a platform order id is still eligible because it can be
// a local placeholder created before the exchange acknowledgement arrives.
func repairEmptyCandidate(row *persistententity.ArbBinaryOrder) bool {
	if row == nil || !row.TradeQty.IsZero() {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(row.Status)) {
	case "NO_FILL":
		return !strings.Contains(strings.ToLower(row.ErrMsg), "polymarket orderbook 404")
	case "ERROR":
		return true
	case "PENDING":
		return strings.TrimSpace(row.PlatformOrderID) == ""
	default:
		return false
	}
}

func (s *Sync) syncPending(ctx context.Context, cred broker.PolyCreds) {
	rows, err := s.orders.ListByStrategyType(ctx, repairType)
	if err != nil {
		return
	}
	for _, row := range rows {
		if row == nil || terminal(row.Status) || strings.TrimSpace(row.PlatformOrderID) == "" {
			continue
		}
		detail, err := s.poly.GetOrderById(ctx, httpentity.GetOrderReq{OrderID: row.PlatformOrderID}, cred.Account)
		if err != nil || detail == nil {
			continue
		}
		fill := parse(detail.Order.SizeMatched)
		status := strings.ToUpper(strings.TrimSpace(string(detail.Order.Status)))
		if status == "FILLED" || status == "MATCHED" {
			status = "FILLED"
		} else if status == "CANCELED" || status == "CANCELLED" || status == "EXPIRED" || status == "FAILED" || status == "REJECTED" {
			status = "NO_FILL"
		} else {
			status = "PENDING"
		}
		_ = s.orders.UpdateFill(ctx, row.ID, fill, 0, row.Price.InexactFloat64(), status, "")
	}
}

func (s *Sync) loadCreds(ctx context.Context) (broker.PolyCreds, bool) {
	if s.accounts == nil {
		return broker.PolyCreds{}, false
	}
	_, list, err := s.accounts.List(ctx, nil, map[string]interface{}{"platform = ?": appcommon.PlatformPolymarket, "status = ?": "ACTIVE"}, "id asc", "")
	if err != nil || len(list) == 0 {
		return broker.PolyCreds{}, false
	}
	a := list[0]
	d := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	acc := httpentity.PolymarketAccount{APIKey: d(a.APIKey), APISecret: d(a.APISecretEnc), APIPassphrase: d(a.APIPassphraseEnc), EOAAddress: d(a.EoaAddress), ProxyAddress: d(a.ProxyAddress), PrivateKey: d(a.PrivateKeyEnc)}
	if a.SignatureType != nil {
		acc.SignatureType = *a.SignatureType
	}
	acc.UseMagicAccount = a.UseMagicAccount != 0
	return broker.PolyCreds{Account: acc, OK: acc.APIKey != "" && acc.PrivateKey != ""}, acc.APIKey != "" && acc.PrivateKey != ""
}

func terminal(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "FILLED", "PARTIAL", "NO_FILL", "ERROR":
		return true
	}
	return false
}
func parse(s string) float64 { v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64); return v }

func floorToTick(price, tick float64) float64 {
	if price <= 0 || tick <= 0 {
		return 0
	}
	return decimal.NewFromFloat(price).Div(decimal.NewFromFloat(tick)).Floor().Mul(decimal.NewFromFloat(tick)).Round(8).InexactFloat64()
}

func floorQtyForTick(qty, tick float64) float64 {
	if qty <= 0 || tick <= 0 {
		return 0
	}
	places := decimal.NewFromFloat(tick).Exponent()
	if places >= 0 {
		return decimal.NewFromFloat(qty).Floor().InexactFloat64()
	}
	scale := decimal.New(1, -places)
	return decimal.NewFromFloat(qty).Mul(scale).Floor().Div(scale).Round(8).InexactFloat64()
}

// alignPriceQtyForTick mirrors the CLOB signing precision. Limit amounts are
// rounded down to cents and token sizes to 0.01 shares before the order is
// signed. A price that is on the market tick can therefore become an invalid
// effective price after those two roundings. Keep the highest legal price and
// the largest quantity at that price whose signed ratio remains on tick.
func alignPriceQtyForTick(price, qty, tick float64) (float64, float64) {
	if price <= 0 || qty <= 0 || tick <= 0 {
		return 0, 0
	}
	maxCents := int(math.Floor(qty*100 + 1e-9))
	maxTicks := int(math.Floor(price/tick + 1e-9))
	for priceTicks := maxTicks; priceTicks >= 1; priceTicks-- {
		candidate := float64(priceTicks) * tick
		for cents := maxCents; cents >= 1; cents-- {
			product := candidate * float64(cents)
			if math.Abs(product-math.Round(product)) <= 1e-8 {
				return candidate, float64(cents) / 100
			}
		}
	}
	return 0, 0
}

func formatOrderValue(value float64) string {
	return strconv.FormatFloat(value, 'f', 8, 64)
}
