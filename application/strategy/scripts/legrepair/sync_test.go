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
	if !repairEmptyCandidate(&entity.ArbBinaryOrder{Status: "NO_FILL"}) {
		t.Fatal("a terminal no-fill order should be eligible")
	}
}
