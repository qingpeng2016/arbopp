package strategyentry

import (
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// PlatformBookWireID 与内存簿键 / BOOK.ID 一致，跨节点 relay 专用（不用 DB market_outcome.id）。
func PlatformBookWireID(platform string, oc *persistententity.MarketOutcome, buyYes bool) string {
	if oc == nil {
		return ""
	}
	platform = strings.ToUpper(strings.TrimSpace(platform))
	switch platform {
	case appcommon.PlatformPolymarket:
		if buyYes {
			return strings.TrimSpace(oc.YesTokenID)
		}
		return strings.TrimSpace(oc.NoTokenID)
	default:
		return strings.TrimSpace(oc.PlatformMarketOutcomeID)
	}
}

func relayLegTokenForWire(platform string, oc *persistententity.MarketOutcome, buyYes bool) string {
	if oc == nil {
		return ""
	}
	platform = strings.ToUpper(strings.TrimSpace(platform))
	if platform != appcommon.PlatformPolymarket {
		return ""
	}
	return PlatformBookWireID(platform, oc, buyYes)
}

// ResolveHedgeOutcomeIndex 仅用平台 ID + map 已锁定的 outcomes 匹配腿。
func ResolveHedgeOutcomeIndex(outcomes []persistententity.MarketOutcome, cmd noderelay.HedgeCmd) int {
	plat := strings.ToUpper(strings.TrimSpace(cmd.Platform))
	bookID := strings.TrimSpace(cmd.BookID)
	legTok := strings.TrimSpace(cmd.LegTokenID)
	pmo := strings.TrimSpace(cmd.PlatformMarketOutcomeID)
	for i := range outcomes {
		oc := &outcomes[i]
		if !strings.EqualFold(oc.Platform, plat) {
			continue
		}
		if bookID != "" {
			if bookID == PlatformBookWireID(plat, oc, cmd.BuyYes) {
				return i
			}
			if bookID == strings.TrimSpace(oc.YesTokenID) || bookID == strings.TrimSpace(oc.NoTokenID) {
				return i
			}
			if bookID == strings.TrimSpace(oc.PlatformMarketOutcomeID) {
				return i
			}
		}
		if legTok != "" && (legTok == strings.TrimSpace(oc.YesTokenID) || legTok == strings.TrimSpace(oc.NoTokenID)) {
			return i
		}
		if pmo != "" && pmo == strings.TrimSpace(oc.PlatformMarketOutcomeID) {
			return i
		}
	}
	return -1
}

func (w *watch) platformMarketOutcomeIDForBook(platform, bookID string) string {
	if w == nil {
		return ""
	}
	bookID = strings.TrimSpace(bookID)
	if bookID == "" {
		return ""
	}
	platform = strings.ToUpper(strings.TrimSpace(platform))
	for i := range w.Outcomes {
		oc := &w.Outcomes[i]
		if !strings.EqualFold(oc.Platform, platform) {
			continue
		}
		if bookID == strings.TrimSpace(oc.YesTokenID) || bookID == strings.TrimSpace(oc.NoTokenID) {
			return strings.TrimSpace(oc.PlatformMarketOutcomeID)
		}
		if bookID == strings.TrimSpace(oc.PlatformMarketOutcomeID) {
			return bookID
		}
	}
	return ""
}