package orderfillsync

import (
	"strings"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

func TestBinaryFillRangeAlertLazio(t *testing.T) {
	orders := []*persistententity.ArbBinaryOrder{
		{
			Platform: "FB", Side: "YES",
			TradeQty:    decimal.RequireFromString("16.02333333"),
			TradeAmount: decimal.RequireFromString("6.62121212"),
		},
		{
			Platform: "POLYMARKET", Side: "NO",
			TradeQty:    decimal.RequireFromString("16.98"),
			TradeAmount: decimal.RequireFromString("8.49"),
		},
	}
	title, fields := binaryFillRangeAlert(orders)
	if title != "strategy_entry 套利盈亏" {
		t.Fatalf("title=%s", title)
	}
	got := fieldMap(fields)
	if got["YES赢"] != "FB YES  +0.9121 USDC" {
		t.Fatalf("YES赢=%s", got["YES赢"])
	}
	if got["NO赢"] != "POLYMARKET NO  +1.8688 USDC" {
		t.Fatalf("NO赢=%s", got["NO赢"])
	}
	if got["最大盈利"] != "1.8688 USDC  NO赢 POLYMARKET NO" {
		t.Fatalf("最大盈利=%s", got["最大盈利"])
	}
	if got["最小盈利"] != "0.9121 USDC  YES赢 FB YES" {
		t.Fatalf("最小盈利=%s", got["最小盈利"])
	}
	if got["最大亏损"] != "0" || got["最小亏损"] != "0" {
		t.Fatalf("亏损 max=%s min=%s", got["最大亏损"], got["最小亏损"])
	}
	for _, f := range fields {
		if strings.Contains(f.Key, "份额") || strings.Contains(f.Value, "份额") {
			t.Fatalf("alert still mentions share gap: %+v", f)
		}
	}
}

func TestBinaryFillRangeAlertLossSide(t *testing.T) {
	orders := []*persistententity.ArbBinaryOrder{
		{
			Platform: "FB", Side: "YES",
			TradeQty:    decimal.RequireFromString("10"),
			TradeAmount: decimal.RequireFromString("6"),
			Fee:         decimal.RequireFromString("0.1"),
		},
		{
			Platform: "POLYMARKET", Side: "NO",
			TradeQty:    decimal.RequireFromString("8"),
			TradeAmount: decimal.RequireFromString("4.5"),
		},
	}
	// cost=10.6; YES赢=-0.6; NO赢=-2.6
	title, fields := binaryFillRangeAlert(orders)
	if title != "strategy_entry 套利盈亏" {
		t.Fatalf("title=%s", title)
	}
	got := fieldMap(fields)
	if got["最大盈利"] != "0" || got["最小盈利"] != "0" {
		t.Fatalf("盈利 max=%s min=%s", got["最大盈利"], got["最小盈利"])
	}
	if got["最大亏损"] != "2.6000 USDC  NO赢 POLYMARKET NO" {
		t.Fatalf("最大亏损=%s", got["最大亏损"])
	}
	if got["最小亏损"] != "0.6000 USDC  YES赢 FB YES" {
		t.Fatalf("最小亏损=%s", got["最小亏损"])
	}
}

func TestRepairPnLFieldsBuy(t *testing.T) {
	pair := []*persistententity.ArbBinaryOrder{
		{Platform: "FB", Side: "YES", TradeQty: decimal.RequireFromString("16.02333333"), TradeAmount: decimal.RequireFromString("6.62121212")},
		{Platform: "POLYMARKET", Side: "NO", TradeQty: decimal.Zero, TradeAmount: decimal.Zero},
	}
	repair := &persistententity.ArbBinaryOrder{
		Platform: "POLYMARKET", Side: "NO", Action: "BUY",
		TradeQty: decimal.RequireFromString("16"), TradePrice: decimal.RequireFromString("0.50"),
		TradeAmount: decimal.RequireFromString("8"),
	}
	got := fieldMap(RepairPnLFields(pair, repair))
	if got["YES赢"] != "FB YES  +1.4021 USDC" {
		t.Fatalf("YES赢=%s", got["YES赢"])
	}
	if got["NO赢"] != "POLYMARKET NO  +1.3788 USDC" {
		t.Fatalf("NO赢=%s", got["NO赢"])
	}
}

func TestRepairPnLFieldsPartialBuy(t *testing.T) {
	pair := []*persistententity.ArbBinaryOrder{
		{Platform: "FB", Side: "YES", TradeQty: decimal.RequireFromString("10"), TradeAmount: decimal.RequireFromString("6")},
		{Platform: "POLYMARKET", Side: "NO", TradeQty: decimal.Zero, TradeAmount: decimal.Zero},
	}
	repair := &persistententity.ArbBinaryOrder{
		Platform: "POLYMARKET", Side: "NO", Action: "BUY",
		TradeQty: decimal.RequireFromString("4"), TradePrice: decimal.RequireFromString("0.5"),
		TradeAmount: decimal.RequireFromString("2"),
	}
	got := fieldMap(RepairPnLFields(pair, repair))
	if got["YES赢"] != "FB YES  +2.0000 USDC" {
		t.Fatalf("YES赢=%s", got["YES赢"])
	}
	if got["NO赢"] != "POLYMARKET NO  -4.0000 USDC" {
		t.Fatalf("NO赢=%s", got["NO赢"])
	}
	if got["最大盈利"] != "2.0000 USDC  YES赢 FB YES" {
		t.Fatalf("最大盈利=%s", got["最大盈利"])
	}
	if got["最大亏损"] != "4.0000 USDC  NO赢 POLYMARKET NO" {
		t.Fatalf("最大亏损=%s", got["最大亏损"])
	}
}

func TestRepairPnLFieldsPartialSell(t *testing.T) {
	pair := []*persistententity.ArbBinaryOrder{
		{Platform: "FB", Side: "YES", TradeQty: decimal.Zero, TradeAmount: decimal.Zero},
		{Platform: "POLYMARKET", Side: "NO", TradeQty: decimal.RequireFromString("10"), TradeAmount: decimal.RequireFromString("4")},
	}
	repair := &persistententity.ArbBinaryOrder{
		Platform: "POLYMARKET", Side: "NO", Action: "SELL",
		TradeQty: decimal.RequireFromString("4"), TradePrice: decimal.RequireFromString("0.4"),
		TradeAmount: decimal.RequireFromString("1.6"),
	}
	got := fieldMap(RepairPnLFields(pair, repair))
	if got["YES赢"] != "对手方  -2.4000 USDC" {
		t.Fatalf("YES赢=%s", got["YES赢"])
	}
	if got["NO赢"] != "POLYMARKET NO  +3.6000 USDC" {
		t.Fatalf("NO赢=%s", got["NO赢"])
	}
}

func fieldMap(fields []notification.FieldPair) map[string]string {
	out := make(map[string]string, len(fields))
	for _, f := range fields {
		out[f.Key] = f.Value
	}
	return out
}
