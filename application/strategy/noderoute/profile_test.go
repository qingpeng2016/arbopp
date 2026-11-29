package noderoute

import (
	"testing"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
)

func TestProfile_MayInitiateArb(t *testing.T) {
	polyPassive := &Profile{
		LocalPlatform:    appcommon.PlatformPolymarket,
		arbInitiatorSeen: true,
		arbInitiator:     false,
	}
	if polyPassive.MayInitiateArb(appcommon.PlatformPolymarket) {
		t.Fatal("POLY passive should not initiate")
	}

	predActive := &Profile{
		LocalPlatform:    appcommon.PlatformPredict,
		arbInitiatorSeen: true,
		arbInitiator:     true,
	}
	if !predActive.MayInitiateArb(appcommon.PlatformPredict) {
		t.Fatal("PRED should initiate on local WS")
	}
	if predActive.MayInitiateArb(appcommon.PlatformPolymarket) {
		t.Fatal("should not initiate on mirror platform label")
	}

	legacy := &Profile{LocalPlatform: appcommon.PlatformPolymarket, arbInitiatorSeen: false}
	if !legacy.MayInitiateArb(appcommon.PlatformPolymarket) {
		t.Fatal("legacy without flag should still initiate")
	}
}