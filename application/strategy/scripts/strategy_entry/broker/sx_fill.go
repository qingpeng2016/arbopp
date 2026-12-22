package broker

import (
	"strings"

	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
)

// SXOrderTerminal requires the fills endpoint to catch up to the order's
// stake. NetPayoutQty, not the stake, is comparable to the other legs.
func SXOrderTerminal(o, f *httprepo.SxbetOrderFill) bool {
	if o == nil || f == nil || o.FillQty > f.FillQty+1e-7 || (f.FillQty > 0 && (f.NetPayoutQty <= 0 || f.AvgPrice <= 0)) {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(o.Status)) {
	case "FILLED", "MATCHED":
		return f.NetPayoutQty > 0
	case "INACTIVE", "CANCELLED", "CANCELED", "EXPIRED", "FAILED", "REJECTED", "POST_ONLY_WOULD_CROSS", "MARKET_HALTED":
		return true
	}
	return false
}
