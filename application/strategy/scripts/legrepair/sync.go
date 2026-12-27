package legrepair

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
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
	repairType       = persistententity.StrategyTypeLegRepair
)

type Sync struct {
	orders                 persistentrepo.ArbBinaryOrderRepo
	accounts               persistentrepo.AccountRepo
	thresholds             persistentrepo.ConfigStrategyThresholdRepo
	poly                   httprepo.PolymarketRepo
	sx                     httprepo.SxbetRepo
	runMu                  sync.Mutex
	retryAfter, alertAfter map[string]time.Time
}

var errBookGone = errors.New("POLY book 404")

func NewSync(orders persistentrepo.ArbBinaryOrderRepo, accounts persistentrepo.AccountRepo, thresholds persistentrepo.ConfigStrategyThresholdRepo, poly httprepo.PolymarketRepo, sx httprepo.SxbetRepo) *Sync {
	return &Sync{orders: orders, accounts: accounts, thresholds: thresholds, poly: poly, sx: sx, retryAfter: make(map[string]time.Time), alertAfter: make(map[string]time.Time)}
}

func (s *Sync) loadLimits(ctx context.Context) (limits, bool) {
	l := limits{threshold: defaultThreshold, maxSlip: 1, mismatch: .01}
	if s.thresholds == nil {
		return l, false
	}
	_, rows, err := s.thresholds.List(ctx, nil, map[string]any{"config_key IN ?": []string{thresholdKey, "fb_poly_repair_enabled", "fb_poly_repair_max_loss_usd", "fb_poly_repair_max_notional_usd", "max_order_amount", "fb_poly_repair_max_slip", "fill_share_mismatch_pct"}}, "", "")
	if err != nil {
		return l, false
	}
	enabled := false
	for _, row := range rows {
		v := row.ConfigValue.InexactFloat64()
		if row.Status != 1 {
			continue
		}
		switch row.ConfigKey {
		case "fb_poly_repair_enabled":
			enabled = v == 1
		case thresholdKey:
			l.threshold = v
		case "fb_poly_repair_max_loss_usd":
			l.maxLoss = v
		case "fb_poly_repair_max_slip":
			l.maxSlip = v
		case "fill_share_mismatch_pct":
			l.mismatch = v
		case "fb_poly_repair_max_notional_usd", "max_order_amount":
			if v > 0 && (l.maxAmount == 0 || v < l.maxAmount) {
				l.maxAmount = v
			}
		}
	}
	return l, enabled && l.threshold > 0 && l.maxLoss >= 0 && l.maxSlip >= 0 && l.mismatch >= 0 && l.mismatch < 1
}

func (s *Sync) Run(ctx context.Context) {
	if s == nil || s.orders == nil || !s.runMu.TryLock() {
		return
	}
	defer s.runMu.Unlock()
	existing, err := s.orders.ListByStrategyType(ctx, repairType)
	if err != nil {
		notification.SendErrorLog(ctx, "leg-repair-list", zap.Error(err))
		return
	}
	prior := map[string][]*order{}
	var a accounts
	for _, row := range existing {
		if row == nil || row.IsSim != 0 {
			continue
		}
		if key := repairReservationKey(row); key != "" {
			prior[key] = append(prior[key], row)
		}
		if !terminal(row.Status) && row.PlatformOrderID != "" {
			if a == nil {
				a = s.accountsForRun(ctx)
			}
			s.syncOrder(ctx, row, a)
		}
	}
	l, enabled := s.loadLimits(ctx)
	if !enabled {
		return
	}
	rows, err := s.orders.ListRepairSources(ctx)
	if err != nil {
		notification.SendErrorLog(ctx, "leg-repair-sources", zap.Error(err))
		return
	}
	groups := map[string][]*order{}
	for _, row := range rows {
		if row != nil {
			groups[row.ArbOppNo] = append(groups[row.ArbOppNo], row)
		}
	}
	for source, legs := range groups {
		x, ok := inspect(legs, l.mismatch)
		if !ok || reserved(legs, prior) {
			continue
		}
		now := time.Now()
		if now.Before(s.retryAfter[source]) {
			continue
		}
		if a == nil {
			a = s.accountsForRun(ctx)
		}
		if err := s.repair(ctx, x, l, a); err != nil {
			delay := 5 * time.Second
			if errors.Is(err, errBookGone) {
				delay = 5 * time.Minute
				if markErr := s.orders.MarkRepairBlockedByArbOppNo(ctx, source, err.Error()); markErr != nil {
					notification.SendErrorLog(ctx, "leg-repair-block-mark-failed", zap.String("arb_opp_no", source), zap.Error(markErr))
				}
			}
			s.retryAfter[source] = now.Add(delay)
			if !now.Before(s.alertAfter[source]) {
				s.alertAfter[source] = now.Add(5 * time.Minute)
				notification.SendErrorLog(ctx, "leg-repair-not-placed", zap.String("arb_opp_no", source), zap.Error(err))
			} else {
				logger.InfoZ(ctx, "leg-repair-recheck", zap.String("arb_opp_no", source), zap.Error(err))
			}
		} else {
			delete(s.retryAfter, source)
			delete(s.alertAfter, source)
		}
	}
}

func repairReservationKey(row *order) string {
	if row == nil {
		return ""
	}
	if id := persistententity.RepairSourceOrderID(row.TimeList); id > 0 {
		return persistententity.RepairOrderNo(id)
	}
	// Legacy rows used ArbOppNo=leg-repair-<source-id>[-retry-*].
	key := strings.TrimSpace(row.ArbOppNo)
	if i := strings.Index(key, "-retry-"); i > 0 {
		key = key[:i]
	}
	if strings.HasPrefix(key, "leg-repair-") {
		return key
	}
	return ""
}

func reserved(legs []*order, prior map[string][]*order) bool {
	for _, o := range legs {
		id := persistententity.RepairOrderNo(o.ID)
		rows := prior[id]
		if len(rows) == 0 {
			continue
		}
		if len(rows) != 1 || !rows[0].RetryableTickRejection(id) {
			return true
		}
	}
	return false
}

type accounts map[string]persistententity.Account

func (s *Sync) accountsForRun(ctx context.Context) accounts {
	out := accounts{}
	if s.accounts == nil {
		return out
	}
	_, rows, err := s.accounts.List(ctx, nil, map[string]any{"platform IN ?": []string{appcommon.PlatformPolymarket, appcommon.PlatformSxbet}, "status = ?": "ACTIVE"}, "id asc", "")
	if err != nil {
		return out
	}
	for _, row := range rows {
		if _, ok := out[row.Platform]; !ok {
			out[row.Platform] = row
		}
	}
	return out
}
func val(p *string) string {
	if p != nil {
		return strings.TrimSpace(*p)
	}
	return ""
}
func (a accounts) poly() (httpentity.PolymarketAccount, bool) {
	r := a[appcommon.PlatformPolymarket]
	c := httpentity.PolymarketAccount{APIKey: val(r.APIKey), APISecret: val(r.APISecretEnc), APIPassphrase: val(r.APIPassphraseEnc), EOAAddress: val(r.EoaAddress), ProxyAddress: val(r.ProxyAddress), PrivateKey: val(r.PrivateKeyEnc), UseMagicAccount: r.UseMagicAccount != 0}
	if r.SignatureType != nil {
		c.SignatureType = *r.SignatureType
	}
	return c, c.APIKey != "" && c.PrivateKey != ""
}
func (a accounts) sx() (httpentity.SxbetAccount, bool) {
	r := a[appcommon.PlatformSxbet]
	c := httpentity.SxbetAccount{APIKey: val(r.APIKey), EOAAddress: val(r.EoaAddress), ProxyAddress: val(r.ProxyAddress), PrivateKey: val(r.PrivateKeyEnc)}
	return c, c.APIKey != "" && c.PrivateKey != "" && c.ProxyAddress != ""
}

func (s *Sync) marketFor(ctx context.Context, o *order, a accounts) (market, error) {
	var m market
	if o.Platform == appcommon.PlatformSxbet {
		c, ok := a.sx()
		if !ok || s.sx == nil {
			return m, fmt.Errorf("SXBET unavailable")
		}
		fees, err := s.sx.GetUserFees(ctx, c)
		if err != nil || fees == nil {
			return m, fmt.Errorf("SXBET maker fee unavailable")
		}
		if fees.MakerPayoutFee != nil {
			m.makerFee, err = strconv.ParseFloat(*fees.MakerPayoutFee, 64)
			if err != nil || !(m.makerFee >= 0 && m.makerFee < 1) {
				return m, fmt.Errorf("invalid SXBET maker fee")
			}
		}
		b, err := s.sx.GetOrderbookSnapshot(ctx, o.PlatformMarketOutcomeID)
		if err != nil || b == nil {
			return m, fmt.Errorf("SXBET book unavailable")
		}
		m.tick = .00125
		opposite := b.OutcomeTwo
		if o.Side == "NO" {
			opposite = b.OutcomeOne
		}
		for _, lv := range opposite {
			p := 1 - parse(lv.PercentageOdds)/1e20
			if p > 0 && p < 1 && (m.ask == 0 || p < m.ask) {
				m.ask = p
			}
		}
		return m, nil
	}
	if _, ok := a.poly(); !ok || s.poly == nil {
		return m, fmt.Errorf("POLY unavailable")
	}
	b, err := s.poly.GetOrderBook(ctx, httpentity.GetOrderBookRequest{TokenID: o.TokenID})
	if err != nil {
		if status, ok := apphttp.HTTPStatus(err); ok && status == 404 {
			return m, fmt.Errorf("%w for leg %d", errBookGone, o.SideNo)
		}
		if strings.Contains(strings.ToLower(err.Error()), "invalid token") {
			return m, fmt.Errorf("%w for leg %d: invalid token", errBookGone, o.SideNo)
		}
		return m, err
	}
	if b == nil || (b.AssetID != "" && b.AssetID != o.TokenID) {
		return m, fmt.Errorf("missing or mismatched POLY book")
	}
	m.tick, m.minSize, m.negRisk = parse(b.TickSize), parse(b.MinOrderSize), b.NegRisk
	for _, lv := range b.Asks {
		p := parse(lv.Price)
		if p > 0 && p < 1 && (m.ask == 0 || p < m.ask) {
			m.ask = p
		}
	}
	return m, nil
}

func (s *Sync) repair(ctx context.Context, x exposure, l limits, a accounts) error {
	markets := map[uint]market{}
	for _, o := range x.missing {
		m, err := s.marketFor(ctx, o, a)
		if err != nil {
			return err
		}
		markets[o.ID] = m
	}
	batch := x.plan(l, markets)
	if len(batch) == 0 {
		return fmt.Errorf("no post-only hedge within amount, loss, size and tick limits (paid %.4f, target %.4f)", x.paid, x.target)
	}
	rows := make([]*order, 0, len(batch))
	for _, p := range batch {
		rows = append(rows, p.row)
	}
	ok, err := s.orders.ClaimRepairs(ctx, x.legs, rows)
	if err != nil || !ok {
		return err
	}
	for _, p := range batch {
		o := p.row
		id, sendErr := s.submit(ctx, p, a)
		state, msg := "PENDING", ""
		if sendErr != nil || id == "" {
			msg = "supplement order failed: missing order acknowledgement"
			if sendErr != nil {
				msg = "supplement order failed: " + sendErr.Error()
			}
			if id == "" {
				state = "ERROR"
			}
		}
		if err := s.orders.UpdateFromHedgeAck(ctx, o.ID, 0, 0, 0, state, msg, id, o.ClientOrderID); err != nil {
			notification.SendErrorLog(ctx, "leg-repair-ack-persist", zap.Uint("id", o.ID), zap.String("order_id", id), zap.Error(err))
		}
		logger.InfoZ(ctx, "leg-repair-submitted", zap.String("source", x.legs[0].ArbOppNo), zap.Uint("order", o.ID), zap.String("status", state))
	}
	return nil
}

func (s *Sync) submit(ctx context.Context, p proposal, a accounts) (string, error) {
	o := p.row
	if o.Platform == appcommon.PlatformSxbet {
		c, _ := a.sx()
		resp, err := s.sx.PlaceGTCOrder(ctx, c, httpentity.SxbetPlaceOrderReq{MarketHash: o.PlatformMarketOutcomeID, BuyYes: o.Side == "YES", Quantity: p.stake, Price: o.Price.InexactFloat64(), ClientOrderID: o.ClientOrderID, PostOnly: true})
		if resp == nil || resp.Status == "FAILED" {
			return "", err
		}
		return strings.TrimSpace(resp.OrderID), err
	}
	c, _ := a.poly()
	resp, err := s.poly.PlaceOrder(ctx, httpentity.PlaceOrderReq{TokenID: o.TokenID, LimitPrice: formatOrderValue(o.Price.InexactFloat64()), LimitSize: formatOrderValue(o.Qty.InexactFloat64()), Side: "BUY", OrderType: "GTC", PostOnly: true, NegRisk: p.negRisk}, c)
	if resp == nil {
		return "", err
	}
	return strings.TrimSpace(resp.OrderID), err
}

func (s *Sync) syncOrder(ctx context.Context, o *order, a accounts) {
	var fill, fee float64
	px := o.Price.InexactFloat64()
	var done bool
	switch o.Platform {
	case appcommon.PlatformPolymarket:
		c, ok := a.poly()
		if !ok || s.poly == nil {
			return
		}
		d, err := s.poly.GetOrderById(ctx, httpentity.GetOrderReq{OrderID: o.PlatformOrderID}, c)
		if err != nil || d == nil {
			return
		}
		fill = parse(d.Order.SizeMatched)
		matched, dead := broker.PolyOrderTerminal(string(d.Order.Status))
		if matched && fill <= 0 {
			return
		}
		done = matched || dead
	case appcommon.PlatformSxbet:
		c, ok := a.sx()
		if !ok || s.sx == nil {
			return
		}
		d, err := s.sx.GetOrderByID(ctx, c, o.PlatformOrderID)
		if err != nil || d == nil {
			return
		}
		f, err := s.sx.GetFillsByOrderID(ctx, c, o.PlatformOrderID)
		if err != nil || f == nil || (d.FillQty > 0 && f.NetPayoutQty <= 0) {
			return
		}
		fill, fee = f.NetPayoutQty, f.FeeUSDT
		if f.AvgPrice > 0 {
			px = f.AvgPrice
		}
		done = broker.SXOrderTerminal(d, f)
	default:
		return
	}
	if fill+1e-8 < o.TradeQty.InexactFloat64() || math.IsInf(fill, 0) || math.IsNaN(fill) {
		return
	}
	status := "PENDING"
	if done {
		switch {
		case fill <= 0:
			status = "NO_FILL"
		case fill+1e-8 < o.Qty.InexactFloat64():
			status = "PARTIAL"
		default:
			status = "FILLED"
		}
	}
	if !done && fill == o.TradeQty.InexactFloat64() {
		return
	}
	if err := s.orders.UpdateFill(ctx, o.ID, fill, fee, px, status, ""); err != nil {
		notification.SendErrorLog(ctx, "leg-repair-fill", zap.Error(err))
	}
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

func formatOrderValue(value float64) string {
	return strconv.FormatFloat(value, 'f', 8, 64)
}
