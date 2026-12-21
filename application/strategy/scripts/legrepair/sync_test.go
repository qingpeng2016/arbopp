package legrepair

import (
	"testing"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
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
