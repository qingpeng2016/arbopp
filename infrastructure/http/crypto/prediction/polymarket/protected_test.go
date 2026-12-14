package polymarket

import (
	"encoding/hex"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

func TestProtectedSignedAmounts(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	p := newTestPolymarket()
	for _, sig := range []int{0, 3} {
		acc := entity.PolymarketAccount{SignatureType: sig, PrivateKey: hex.EncodeToString(crypto.FromECDSA(key)), EOAAddress: crypto.PubkeyToAddress(key.PublicKey).Hex(), ProxyAddress: "0x1111111111111111111111111111111111111111"}
		for _, tc := range []struct{ side, maker, taker string }{
			{"BUY", "6530000", "15920000"}, {"SELL", "15920000", "6527200"},
		} {
			data := map[string]any{"token_id": "123", "price": "0.4100", "size": "15.9200", "order_type": "FAK", "side": tc.side, "protected": true}
			signed, _, err := p.signOrder(t.Context(), data, acc, false, "v2")
			if err != nil || signed["makerAmount"] != tc.maker || signed["takerAmount"] != tc.taker {
				t.Fatalf("sig=%d %s maker=%v taker=%v err=%v", sig, tc.side, signed["makerAmount"], signed["takerAmount"], err)
			}
		}
	}
}
