package legrepair

import (
	"math"
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
)

func TestRepairEmptyCandidateSkipsAcknowledgedPendingOrder(t *testing.T) {
	if repairEmptyCandidate(&entity.ArbBinaryOrder{Status: "PENDING", PlatformOrderID: "poly-order-1"}) {
		t.Fatal("an acknowledged pending exchange order must not be repaired")
	}
	if !repairEmptyCandidate(&entity.ArbBinaryOrder{Status: "PENDING"}) {
		t.Fatal("a local pending placeholder should remain eligible")
	}
	if repairEmptyCandidate(&entity.ArbBinaryOrder{Status: "NO_FILL", ErrMsg: "polymarket orderbook 404; leg repair cannot be placed for this token"}) {
		t.Fatal("a permanently unavailable polymarket token must not be retried")
	}
	if !repairEmptyCandidate(&entity.ArbBinaryOrder{Status: "NO_FILL"}) {
		t.Fatal("a terminal no-fill order should be eligible")
	}
}

func TestFloorToTickKeepsRepairPriceWithinThreshold(t *testing.T) {
	if got := floorToTick(0.6718840579710145, 0.01); got != 0.67 {
		t.Fatalf("floorToTick() = %v, want 0.67", got)
	}
	if got := floorToTick(0.6524, 0.001); got != 0.652 {
		t.Fatalf("floorToTick() = %v, want 0.652", got)
	}
}

func TestFloorQtyForTickKeepsEffectivePriceAligned(t *testing.T) {
	price := floorToTick(0.8096280087527352, 0.01)
	qty := floorQtyForTick(13.71232877, 0.01)
	if price != 0.8 || qty != 13.71 {
		t.Fatalf("aligned repair values = price %v qty %v, want 0.8 and 13.71", price, qty)
	}
	effective := decimal.NewFromFloat(price).Mul(decimal.NewFromFloat(qty)).Round(4).Div(decimal.NewFromFloat(qty))
	if effective.InexactFloat64() != price {
		t.Fatalf("effective price = %v, want %v", effective, price)
	}
}

func TestAlignPriceQtyForTickMatchesSignedCLOBPrice(t *testing.T) {
	price, qty := alignPriceQtyForTick(0.77, 14.9425, 0.01)
	if price != 0.77 || qty != 14 {
		t.Fatalf("aligned repair values = price %v qty %v, want 0.77 and 14", price, qty)
	}
	amountCents := math.Floor(price*qty*100 + 1e-9)
	effective := amountCents / 100 / qty
	if math.Abs(effective-price) > 1e-12 {
		t.Fatalf("signed effective price = %v, want %v", effective, price)
	}
}
