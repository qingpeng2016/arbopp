package backtest

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func parseLevelPairs(raw string) ([]book.Level, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	var pairs [][]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &pairs); err != nil {
		return nil, err
	}
	out := make([]book.Level, 0, len(pairs))
	for _, pair := range pairs {
		if len(pair) < 2 {
			continue
		}
		price, err := parseLevelNumber(pair[0])
		if err != nil {
			return nil, err
		}
		size, err := parseLevelNumber(pair[1])
		if err != nil {
			return nil, err
		}
		if size <= 0 {
			continue
		}
		out = append(out, book.Level{Price: price, Size: size})
	}
	return out, nil
}

func parseLevelNumber(raw json.RawMessage) (float64, error) {
	var number float64
	if err := json.Unmarshal(raw, &number); err == nil {
		return number, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, err
	}
	number, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid order book level %q: %w", text, err)
	}
	return number, nil
}

func outcomeByID(outcomes []persistententity.MarketOutcome, id uint) *persistententity.MarketOutcome {
	for i := range outcomes {
		if outcomes[i].ID == id {
			return &outcomes[i]
		}
	}
	return nil
}

// applySnapshot 把一行历史 L2（各平台 YES 视角）写入内存；NO 由内存互补，与实盘 strategy_entry 一致。
func applySnapshot(w *watchgroup.Watch, row *persistententity.HistoryDataOrderBook, ts time.Time) error {
	if w == nil || row == nil || w.Books == nil {
		return fmt.Errorf("watch nil")
	}
	oc := outcomeByID(w.Outcomes, uint(row.MarketOutcomeID))
	if oc == nil {
		return fmt.Errorf("unknown market_outcome_id %d", row.MarketOutcomeID)
	}
	bids, err := parseLevelPairs(row.OrderBookBids)
	if err != nil {
		return err
	}
	asks, err := parseLevelPairs(row.OrderBookAsks)
	if err != nil {
		return err
	}
	plat := strings.ToUpper(strings.TrimSpace(oc.Platform))
	switch plat {
	case appcommon.PlatformPolymarket:
		yesTok := strings.TrimSpace(oc.YesTokenID)
		noTok := strings.TrimSpace(oc.NoTokenID)
		if yesTok == "" {
			return fmt.Errorf("polymarket missing yes token outcome=%d", oc.ID)
		}
		w.Books.ApplyPolyBook(yesTok, bids, asks, 0.01, 0, ts)
		if noTok != "" {
			noBids, noAsks := book.NoBookFromYesBook(bids, asks)
			w.Books.ApplyPolyBook(noTok, noBids, noAsks, 0.01, 0, ts)
		}
	case appcommon.PlatformPredict:
		id := strings.TrimSpace(oc.PlatformMarketOutcomeID)
		if id == "" {
			return fmt.Errorf("predict missing market id outcome=%d", oc.ID)
		}
		w.Books.ApplyPredictBook(id, bids, asks, ts)
	case appcommon.PlatformKalshi:
		id := strings.TrimSpace(oc.PlatformMarketOutcomeID)
		if id == "" {
			return fmt.Errorf("kalshi missing ticker outcome=%d", oc.ID)
		}
		w.Books.ApplyKalshiYesBook(id, bids, asks, ts)
	case appcommon.PlatformSxbet:
		id := strings.TrimSpace(oc.PlatformMarketOutcomeID)
		if id == "" {
			return fmt.Errorf("sxbet missing market hash outcome=%d", oc.ID)
		}
		w.Books.ApplySxbetBook(id, bids, asks, ts)
	default:
		return fmt.Errorf("unsupported platform %q", plat)
	}
	return nil
}

func groupSnapshotsByTs(rows []persistententity.HistoryDataOrderBook) []int64 {
	if len(rows) == 0 {
		return nil
	}
	var tsList []int64
	var last int64 = -1
	for i := range rows {
		t := rows[i].SnapshotAtMs
		if t != last {
			tsList = append(tsList, t)
			last = t
		}
	}
	return tsList
}

func rowsAtTs(rows []persistententity.HistoryDataOrderBook, tsMs int64) []*persistententity.HistoryDataOrderBook {
	var out []*persistententity.HistoryDataOrderBook
	for i := range rows {
		if rows[i].SnapshotAtMs == tsMs {
			out = append(out, &rows[i])
		}
	}
	return out
}
func convertWSRows(rows []persistententity.OrderBookWS, outcomes []persistententity.MarketOutcome) []persistententity.HistoryDataOrderBook {
	out := make([]persistententity.HistoryDataOrderBook, 0, len(rows))
	for _, row := range rows {
		oc := matchWSOutcome(row, outcomes)
		if oc == nil {
			continue
		}
		bids, asks := row.OrderBookBids, row.OrderBookAsks
		if strings.EqualFold(oc.Platform, appcommon.PlatformPolymarket) && strings.TrimSpace(row.TokenID) == strings.TrimSpace(oc.NoTokenID) {
			if yesBids, yesAsks, ok := invertPolyBook(bids, asks); ok {
				bids, asks = yesBids, yesAsks
			}
		}
		ts := row.SnapshotAtMs
		if ts <= 0 {
			ts = row.CreatedAt.UnixMilli()
		}
		out = append(out, persistententity.HistoryDataOrderBook{
			MapKey: derefString(oc.MapKey), MarketRowID: oc.MarketRowID, MarketOutcomeID: oc.ID,
			VenuePlatform: oc.Platform, VendorExchange: oc.Platform, VendorSymbol: oc.PlatformMarketOutcomeID,
			UTCDate: time.UnixMilli(ts).UTC().Format("2006-01-02"), DataType: "l2", Source: "market_order_book_ws",
			RecordKind: persistententity.HistoryRecordKindSnapshot, SnapshotAtMs: ts,
			OrderBookBids: bids, OrderBookAsks: asks, IngestStatus: persistententity.HistoryIngestOK,
		})
	}
	return out
}

func matchWSOutcome(row persistententity.OrderBookWS, outcomes []persistententity.MarketOutcome) *persistententity.MarketOutcome {
	for i := range outcomes {
		o := &outcomes[i]
		if o.MarketRowID != row.MarketRowID || !strings.EqualFold(o.Platform, row.Platform) {
			continue
		}
		if strings.EqualFold(o.Platform, appcommon.PlatformPolymarket) {
			if row.TokenID != "" && (row.TokenID == o.YesTokenID || row.TokenID == o.NoTokenID) {
				return o
			}
			continue
		}
		if row.PlatformMarketOutcomeID == o.PlatformMarketOutcomeID || (o.SelectionID != nil && row.SelectionID != nil && *o.SelectionID == *row.SelectionID) {
			return o
		}
	}
	return nil
}

func invertPolyBook(bidsJSON, asksJSON string) (string, string, bool) {
	bids, err1 := parseLevelPairs(bidsJSON)
	asks, err2 := parseLevelPairs(asksJSON)
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	yesBids, yesAsks := book.NoBookFromYesBook(bids, asks)
	return marshalLevelPairs(yesBids), marshalLevelPairs(yesAsks), true
}

func marshalLevelPairs(levels []book.Level) string {
	pairs := make([][2]float64, 0, len(levels))
	for _, l := range levels {
		pairs = append(pairs, [2]float64{l.Price, l.Size})
	}
	b, _ := json.Marshal(pairs)
	return string(b)
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
