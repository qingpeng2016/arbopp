package makerarb

import (
	"math"
	"testing"
	"time"
)

func TestParseSXOrderEventAndFillEvent(t *testing.T) {
	orderPayload := []byte(`{
		"order": {
			"id": "0xbc9c298f",
			"marketHash": "0xbf06c637",
			"isBettingOutcomeOne": true,
			"percentageOdds": "51500000000000000000",
			"totalBetSize": "10000000",
			"remainingSize": "0",
			"status": "INACTIVE",
			"inactiveReason": "MARKET_HALTED",
			"eventId": "L12003787",
			"clientOrderId": "mk1"
		}
	}`)
	oev, ok, err := ParseSXOrderEvent(orderPayload)
	if err != nil || !ok {
		t.Fatalf("ParseSXOrderEvent failed: ok=%v err=%v", ok, err)
	}
	if oev.OrderID != "0xbc9c298f" || oev.Status != "INACTIVE" || oev.InactiveReason != "MARKET_HALTED" {
		t.Fatalf("unexpected order event: %+v", oev)
	}
	if math.Abs(oev.Odds-0.515) > 1e-9 || math.Abs(oev.TotalBetUSDC-10.0) > 1e-9 {
		t.Fatalf("unexpected odds/size: %+v", oev)
	}

	// Fill 事件（优先 netReturnAmount）
	fillPayload := []byte(`{
		"fill": {
			"id": "m1:o1:h1",
			"matchId": "m1",
			"orderId": "0xbc9c298f",
			"tradeId": "t1",
			"marketHash": "0xbf06c637",
			"isBettingOutcomeOne": true,
			"isMaker": true,
			"status": "MATCHED",
			"fillAmount": "10300000",
			"fillOdds": "51500000000000000000",
			"returnAmount": "20000000",
			"netReturnAmount": "20000000",
			"ceRefundFeeAmount": "0",
			"clientOrderId": "mk1"
		}
	}`)
	now := time.Now().UTC()
	fev, ok, err := ParseSXFillEvent(fillPayload, now)
	if err != nil || !ok {
		t.Fatalf("ParseSXFillEvent failed: ok=%v err=%v", ok, err)
	}
	if !fev.IsMaker || fev.Status != "MATCHED" || fev.FillID != "m1:o1:h1" {
		t.Fatalf("unexpected fill event: %+v", fev)
	}
	if math.Abs(fev.StakeUSDC-10.3) > 1e-6 || math.Abs(fev.NetShares-20.0) > 1e-6 || math.Abs(fev.AvgPrice-0.515) > 1e-6 {
		t.Fatalf("unexpected fill math: %+v", fev)
	}

	// Fallback：没有 netReturnAmount/returnAmount 时按 stake/odds 换算
	fallbackPayload := []byte(`{
		"fill": {
			"id": "m2:o2:h2",
			"orderId": "o2",
			"marketHash": "h2",
			"isBettingOutcomeOne": false,
			"isMaker": true,
			"status": "LOCKED",
			"fillAmount": "5000000",
			"fillOdds": "50000000000000000000"
		}
	}`)
	fev2, ok, err := ParseSXFillEvent(fallbackPayload, now)
	if err != nil || !ok || math.Abs(fev2.NetShares-10.0) > 1e-6 {
		t.Fatalf("fallback net shares failed: %+v err=%v", fev2, err)
	}
}

func TestFormatSXPrivateChannels(t *testing.T) {
	// 小写地址应自动转 EIP-55 Checksummed 并带 `#`
	ordersCh, fillsCh, err := FormatSXPrivateChannels("0xbcc6d643e4159a75ed1db4e13330230b82f2aee5")
	if err != nil {
		t.Fatalf("FormatSXPrivateChannels err: %v", err)
	}
	if ordersCh != "account:orders_v3_#0xbcc6D643e4159A75ED1dB4e13330230B82F2AEe5" {
		t.Fatalf("unexpected orders channel: %s", ordersCh)
	}
	if fillsCh != "account:fills_v3_#0xbcc6D643e4159A75ED1dB4e13330230B82F2AEe5" {
		t.Fatalf("unexpected fills channel: %s", fillsCh)
	}
	if _, _, err := FormatSXPrivateChannels("not-an-address"); err == nil {
		t.Fatalf("expected error for invalid address")
	}
}
