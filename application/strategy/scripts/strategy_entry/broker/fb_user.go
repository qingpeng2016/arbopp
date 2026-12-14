package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// SendFBUser 用内存里的 user-token 直接打报价和下单，不经过浏览器。
func SendFBUser(ctx context.Context, apiBase, token string, oc *persistententity.MarketOutcome, buyYes bool, netQty, impliedProbPx float64, opts FBSendOpts) (watchgroup.SendResult, error) {
	out := watchgroup.SendResult{ClientOrderID: newClientOrderID()}
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")
	token = strings.TrimSpace(token)
	if !fbUserBaseOK(apiBase) || token == "" {
		return out, fmt.Errorf("fb user session is empty")
	}
	if !buyYes {
		return out, fmt.Errorf("fb legs only support buyYes")
	}
	if netQty <= 0 {
		return out, fmt.Errorf("fb net qty must be positive")
	}
	fbCfg, err := ParseFBOutcomeConfig(oc)
	if err != nil {
		return out, err
	}
	expectedOdds := 0.0
	if impliedProbPx > 0 && impliedProbPx < 1 {
		expectedOdds = 1 / impliedProbPx
	}
	if !(expectedOdds > 1) {
		expectedOdds, _ = fbCfg.DecimalOdds.Float64()
	}
	if !(expectedOdds > 1) {
		return out, fmt.Errorf("fb expected decimal odds unknown")
	}
	stake := FBStakeForShares(netQty, expectedOdds)
	if stake <= 0 {
		return out, fmt.Errorf("fb stake from netQty=%.4f / odds=%.4f is zero", netQty, expectedOdds)
	}
	minOdds := opts.MinOdds
	if minOdds <= 0 {
		minOdds = math.Floor(expectedOdds*0.98*100) / 100
	}
	timeout := time.Duration(opts.DeadlineMS) * time.Millisecond
	if timeout < 8*time.Second {
		timeout = 8 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	quoteBody := map[string]any{
		"betMatchMarketList": []map[string]any{{
			"matchId": fbCfg.MatchID, "marketId": fbCfg.MarketID, "type": fbCfg.Selection, "oddsType": 1,
		}},
		"languageType":   "CMN",
		"isSelectSeries": false,
	}
	quote, err := fbUserPost(cctx, apiBase, token, "/v1/order/batchBetMatchMarketOfJumpLine", quoteBody)
	if err != nil {
		return out, err
	}
	if quote.Code != 0 || (quote.Success != nil && !*quote.Success) {
		return out, fmt.Errorf("fb bet rejected: %s", fbReasonWithBoard(quote.reason(), fbCfg, oc, 0))
	}
	liveOdds, saleStatus := quote.firstOdds()
	if saleStatus != 1 || !(liveOdds > 1) {
		return out, fmt.Errorf("fb bet rejected: %s", fbReasonWithBoard(fmt.Sprintf("sale status %d", saleStatus), fbCfg, oc, liveOdds))
	}
	if minOdds > 1 && liveOdds+1e-6 < minOdds {
		return out, fmt.Errorf("fb bet rejected: %s", fbReasonWithBoard(fmt.Sprintf("live odds %.2f < min_odds %.2f", liveOdds, minOdds), fbCfg, oc, liveOdds))
	}
	if opts.DryRun {
		out.Fill = netQty
		now := time.Now().UnixMilli()
		out.Timing = watchgroup.LegTiming{KnownMS: now, ExchangeMS: now}
		return out, nil
	}
	betBody := map[string]any{
		"languageType": "CMN",
		"currencyId":   1,
		"singleBetList": []map[string]any{{
			"unitStake":  stake,
			"oddsChange": 1,
			"betOptionList": []map[string]any{{
				"marketId": fbCfg.MarketID, "odds": liveOdds, "optionType": fbCfg.Selection, "oddsFormat": 1,
			}},
		}},
	}
	submitted, err := fbUserPost(cctx, apiBase, token, "/v1/order/bet/singlePass", betBody)
	now := time.Now().UnixMilli()
	out.Timing.KnownMS = now
	if err != nil {
		out.Pending = true
		return out, err
	}
	if submitted.Code != 0 || (submitted.Success != nil && !*submitted.Success) {
		return out, fmt.Errorf("fb bet rejected: %s", fbReasonWithBoard(submitted.reason(), fbCfg, oc, liveOdds))
	}
	orderID, st, acceptedOdds, acceptedStake := submitted.firstOrder()
	if !(acceptedOdds > 1) {
		acceptedOdds = liveOdds
	}
	if acceptedStake <= 0 {
		acceptedStake = stake
	}
	out.PlatformOrderID = orderID
	var reason string
	if orderID != "" && !fbOrderTerminal(st) {
		if hit, ok := fbUserPollOrder(ctx, apiBase, token, orderID); ok {
			st = hit.Status
			reason = hit.Reason
			if hit.Odds > 1 {
				acceptedOdds = hit.Odds
			}
			if hit.Stake > 0 {
				acceptedStake = hit.Stake
			}
		}
		out.Timing.KnownMS = time.Now().UnixMilli()
	}
	switch st {
	case 4, 5:
		fill := FBUSDSharesFromCNYPayout(acceptedStake * acceptedOdds)
		if fill > netQty {
			fill = netQty
		}
		out.Fill = fill
		return out, nil
	case 2, 3:
		return out, fmt.Errorf("fb bet rejected: %s", fbReasonWithBoard(strings.TrimSpace(fmt.Sprintf("order status %d %s", st, reason)), fbCfg, oc, acceptedOdds))
	default:
		out.Pending = true
		if orderID != "" {
			return out, fmt.Errorf("fb order pending confirm: %s", fbReasonWithBoard(orderID, fbCfg, oc, acceptedOdds))
		}
		return out, fmt.Errorf("fb order pending confirm: empty order id")
	}
}

// 前台只等短窗口，超时由 order_fill_sync 接手，不重新投注。
const fbConfirmWait = 5 * time.Second

func fbOrderTerminal(st int) bool {
	return st == 2 || st == 3 || st == 4 || st == 5
}

type FBOrderHit struct {
	Status int
	Odds   float64
	Stake  float64
	Reason string
}

// LookupFBOrder 只查单。未结算仍在确认时不重复拉历史；拒单可能直接移入已结算。
func LookupFBOrder(ctx context.Context, apiBase, token, orderID string, history bool) (FBOrderHit, bool) {
	if orderID == "" || !fbUserBaseOK(apiBase) || token == "" {
		return FBOrderHit{}, false
	}
	for _, settled := range []bool{false, true} {
		for page := 1; ctx.Err() == nil; page++ {
			resp, err := fbUserPost(ctx, apiBase, token, "/v1/order/bet/list", map[string]any{
				"isSettled": settled, "current": page, "size": 50, "languageType": "CMN",
			})
			if err != nil || resp.Code != 0 || (resp.Success != nil && !*resp.Success) {
				break
			}
			if hit, ok := resp.orderByID(orderID); ok {
				if fbOrderTerminal(hit.Status) {
					return hit, true
				}
				if hit.Status == 0 || hit.Status == 1 {
					return FBOrderHit{}, false
				}
				break
			}
			var meta struct{ Total, Size, Current int }
			if !history || json.Unmarshal(resp.Data, &meta) != nil || meta.Current != page || meta.Size <= 0 || page*meta.Size >= meta.Total {
				break
			}
		}
	}
	return FBOrderHit{}, false
}

func fbUserPollOrder(ctx context.Context, apiBase, token, orderID string) (FBOrderHit, bool) {
	cctx, cancel := context.WithTimeout(ctx, fbConfirmWait)
	defer cancel()
	var tick *time.Timer
	for {
		if hit, ok := LookupFBOrder(cctx, apiBase, token, orderID, false); ok {
			return hit, true
		}
		if cctx.Err() != nil {
			return FBOrderHit{}, false
		}
		if tick == nil {
			tick = time.NewTimer(400 * time.Millisecond)
		} else {
			tick.Reset(400 * time.Millisecond)
		}
		select {
		case <-cctx.Done():
			tick.Stop()
			return FBOrderHit{}, false
		case <-tick.C:
		}
	}
}

type fbUserEnvelope struct {
	Code    int             `json:"code"`
	Success *bool           `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e fbUserEnvelope) reason() string {
	if msg := strings.TrimSpace(e.Message); msg != "" {
		return msg
	}
	return fmt.Sprintf("code %d", e.Code)
}

// FBLiveQuote 下单前实时报价里的销售状态和本金限额。
type FBLiveQuote struct {
	MarketID   int64
	Type       int
	SaleStatus int
	Odds       float64
	MinStake   float64
	MaxStake   float64
}

// FBUserSelectionQuotes 逐腿打实时报价，带回 ss / 赔率 / smin / smax。
func FBUserSelectionQuotes(ctx context.Context, apiBase, token string, selections []httpentity.FBSelection) ([]FBLiveQuote, error) {
	if len(selections) == 0 {
		return nil, nil
	}
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")
	token = strings.TrimSpace(token)
	if !fbUserBaseOK(apiBase) || token == "" {
		return nil, fmt.Errorf("fb user session is empty")
	}
	out := make([]FBLiveQuote, len(selections))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	// 同一 market 多选项一次性 batch 会 code=5，与 SendFBUser 一样逐腿报价，各腿并行。
	for i, sel := range selections {
		wg.Add(1)
		go func(i int, sel httpentity.FBSelection) {
			defer wg.Done()
			body := map[string]any{
				"betMatchMarketList": []map[string]any{{
					"matchId": sel.MatchID, "marketId": sel.MarketID, "type": sel.Type, "oddsType": 1,
				}},
				"languageType":   "CMN",
				"isSelectSeries": false,
			}
			quote, err := fbUserPost(ctx, apiBase, token, "/v1/order/batchBetMatchMarketOfJumpLine", body)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			if quote.Code != 0 || (quote.Success != nil && !*quote.Success) {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("fb quote rejected: %s", quote.reason())
				}
				mu.Unlock()
				return
			}
			out[i] = quote.liveQuote(sel)
		}(i, sel)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// FBUserSelectionsSaleOpen 批量报价：策略里每个 FB 选项都 ss==1 且赔率有效才算开盘。
func FBUserSelectionsSaleOpen(ctx context.Context, apiBase, token string, selections []httpentity.FBSelection) (bool, error) {
	rows, err := FBUserSelectionQuotes(ctx, apiBase, token, selections)
	if err != nil || len(selections) == 0 {
		return err == nil, err
	}
	for _, row := range rows {
		if row.SaleStatus != 1 || !(row.Odds > 1) {
			return false, nil
		}
	}
	return true, nil
}

func (e fbUserEnvelope) liveQuote(s httpentity.FBSelection) FBLiveQuote {
	row := FBLiveQuote{MarketID: s.MarketID, Type: s.Type}
	var data struct {
		BMS []struct {
			MID  int64           `json:"mid"`
			SS   *int            `json:"ss"`
			SMin json.RawMessage `json:"smin"`
			SMax json.RawMessage `json:"smax"`
			OP   *struct {
				TY int     `json:"ty"`
				OD float64 `json:"od"`
			} `json:"op"`
		} `json:"bms"`
	}
	if json.Unmarshal(e.Data, &data) != nil || len(data.BMS) == 0 {
		return row
	}
	item := data.BMS[0]
	if item.MID > 0 {
		row.MarketID = item.MID
	}
	if item.SS != nil {
		row.SaleStatus = *item.SS
	}
	if item.OP != nil {
		row.Odds = item.OP.OD
		if item.OP.TY > 0 {
			row.Type = item.OP.TY
		}
	}
	row.MinStake = rawJSONFloat(item.SMin)
	row.MaxStake = rawJSONFloat(item.SMax)
	return row
}

func rawJSONFloat(raw json.RawMessage) float64 {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return 0
	}
	if text[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0
		}
		f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
		return f
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil {
		return 0
	}
	return f
}

func (e fbUserEnvelope) firstOdds() (odds float64, saleStatus int) {
	var data struct {
		BMS []struct {
			SS *int `json:"ss"`
			OP *struct {
				OD float64 `json:"od"`
			} `json:"op"`
		} `json:"bms"`
	}
	if json.Unmarshal(e.Data, &data) != nil || len(data.BMS) == 0 {
		return 0, 0
	}
	row := data.BMS[0]
	if row.SS != nil {
		saleStatus = *row.SS
	}
	if row.OP != nil {
		odds = row.OP.OD
	}
	return odds, saleStatus
}

func (e fbUserEnvelope) firstOrder() (id string, st int, odds, stake float64) {
	var item map[string]any
	var list []map[string]any
	if unmarshalFB(e.Data, &list) == nil && len(list) > 0 {
		item = list[0]
	} else if unmarshalFB(e.Data, &item) != nil {
		return "", -1, 0, 0
	}
	id = stringField(item, "id", "orderId", "orderNo", "ticketId")
	st = intField(item, "st", "orderStatus", "status")
	odds = floatField(item, "od", "odds", "acceptedOdds")
	stake = floatField(item, "stAmount", "stake", "betAmount", "sat")
	if ops, ok := item["ops"].([]any); ok && len(ops) > 0 {
		if op, ok := ops[0].(map[string]any); ok && odds <= 1 {
			odds = floatField(op, "od")
		}
	}
	return id, st, odds, stake
}

func (e fbUserEnvelope) orderByID(orderID string) (FBOrderHit, bool) {
	var data struct {
		Records []map[string]any `json:"records"`
	}
	if unmarshalFB(e.Data, &data) != nil {
		return FBOrderHit{}, false
	}
	for _, row := range data.Records {
		if stringField(row, "id", "orderId", "orderNo", "ticketId") != orderID {
			continue
		}
		odds := floatField(row, "od", "odds")
		if ops, ok := row["ops"].([]any); ok && len(ops) > 0 {
			if op, ok := ops[0].(map[string]any); ok && odds <= 1 {
				odds = floatField(op, "od", "odds")
			}
		}
		return FBOrderHit{
			Status: intField(row, "st", "orderStatus", "status"),
			Odds:   odds,
			Reason: stringField(row, "rjs", "rjm", "rejectReason"),
			Stake:  floatField(row, "stAmount", "stake", "betAmount", "sat"),
		}, true
	}
	return FBOrderHit{}, false
}

func unmarshalFB(raw []byte, dest any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dest)
}

func stringField(m map[string]any, keys ...string) string {
	for _, key := range keys {
		switch v := m[key].(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		case json.Number:
			return v.String()
		case float64:
			return strconv.FormatFloat(v, 'f', 0, 64)
		}
	}
	return ""
}

func intField(m map[string]any, keys ...string) int {
	for _, key := range keys {
		switch v := m[key].(type) {
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				return n
			}
		case json.Number:
			n, err := v.Int64()
			if err == nil {
				return int(n)
			}
		case float64:
			return int(v)
		}
	}
	return -1
}

func floatField(m map[string]any, keys ...string) float64 {
	for _, key := range keys {
		switch v := m[key].(type) {
		case string:
			if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
				return n
			}
		case json.Number:
			n, err := v.Float64()
			if err == nil {
				return n
			}
		case float64:
			return v
		}
	}
	return 0
}

func fbUserBaseOK(base string) bool {
	if strings.HasPrefix(base, "https://") && len(base) > len("https://") {
		return true
	}
	return strings.HasPrefix(base, "http://127.0.0.1:") || strings.HasPrefix(base, "http://localhost:")
}

func fbUserPost(ctx context.Context, apiBase, token, path string, body any) (fbUserEnvelope, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return fbUserEnvelope{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+path, bytes.NewReader(raw))
	if err != nil {
		return fbUserEnvelope{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fbUserEnvelope{}, fmt.Errorf("fb user api: %s", path)
	}
	defer resp.Body.Close()
	buf, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fbUserEnvelope{}, fmt.Errorf("fb user api: %s", path)
	}
	var env fbUserEnvelope
	if json.Unmarshal(buf, &env) != nil {
		return fbUserEnvelope{}, fmt.Errorf("fb user api: %s http %d", path, resp.StatusCode)
	}
	if env.Message == "" {
		var alt struct {
			Msg string `json:"msg"`
		}
		_ = json.Unmarshal(buf, &alt)
		env.Message = alt.Msg
	}
	return env, nil
}
