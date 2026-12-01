package strategyentry

import (
	"context"
	"encoding/json"
	"strconv"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/marketmap"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	persistentrepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

func loadGroupOutcomes(ctx context.Context, repo persistentrepo.MarketOutcomeRepo, fixtures map[uint]persistententity.Market, keys map[string]struct{}) ([]persistententity.MarketOutcome, error) {
	legacy, fb := make([]uint, 0, len(fixtures)), []uint{}
	for id, fx := range fixtures {
		if _, ok := keys[deref(fx.MapKey)]; !ok {
			continue
		}
		if fx.Platform == appcommon.PlatformFB {
			fb = append(fb, id)
		} else {
			legacy = append(legacy, id)
		}
	}
	var rows []persistententity.MarketOutcome
	if len(legacy) > 0 {
		_, part, err := repo.List(ctx, nil, map[string]interface{}{"market_row_id IN ?": legacy}, "id asc", "")
		if err != nil {
			return nil, err
		}
		rows = part
	}
	if len(fb) > 0 {
		// FB sync stores all plays in fb_odds. Load only regular-time soccer 1X2 for the watch.
		const cfg = "IF(JSON_VALID(config), config, '{}')"
		_, part, err := repo.List(ctx, nil, map[string]interface{}{
			"market_row_id IN ?": fb, "platform = ?": appcommon.PlatformFB, "outcome_type = ?": "fb_odds",
			"JSON_EXTRACT(" + cfg + ", '$.market_type') = ?": 1005,
			"JSON_EXTRACT(" + cfg + ", '$.period') = ?":      1001,
		}, "id asc", "")
		if err != nil {
			return nil, err
		}
		rows = append(rows, part...)
	}
	return rows, nil
}

func fbSelection(oc *persistententity.MarketOutcome) (httpentity.FBSelection, bool) {
	if oc == nil || oc.Platform != appcommon.PlatformFB || oc.Config == nil {
		return httpentity.FBSelection{}, false
	}
	var c struct {
		MatchID           int64  `json:"match_id"`
		MarketID          int64  `json:"market_id"`
		MarketType        int    `json:"market_type"`
		Period            int    `json:"period"`
		Selection         int    `json:"selection_type"`
		Line              string `json:"line"`
		UnavailableReason string `json:"unavailable_reason"`
	}
	if json.Unmarshal([]byte(*oc.Config), &c) != nil || c.MatchID <= 0 || c.MarketID <= 0 ||
		c.MarketType != 1005 || c.Period != 1001 || c.Selection < 1 || c.Selection > 3 ||
		c.Line != "" || c.UnavailableReason == "missing_from_snapshot" {
		return httpentity.FBSelection{}, false
	}
	if oc.PlatformMarketID != strconv.FormatInt(c.MatchID, 10) ||
		oc.PlatformMarketOutcomeID != strconv.FormatInt(c.MarketID, 10)+":"+strconv.Itoa(c.Selection) {
		return httpentity.FBSelection{}, false
	}
	return httpentity.FBSelection{MatchID: c.MatchID, MarketID: c.MarketID, Type: c.Selection, OddsType: 1}, true
}

func prepareFBOutcomes(g *group) bool {
	var fb []persistententity.MarketOutcome
	for _, oc := range g.Outcomes {
		if oc.Platform == appcommon.PlatformFB {
			fb = append(fb, oc)
		}
	}
	if len(fb) == 0 {
		return false
	}
	legacy := make([]persistententity.MarketOutcome, 0, len(g.Outcomes))
	for _, oc := range g.Outcomes {
		if oc.Platform != appcommon.PlatformFB {
			legacy = append(legacy, oc)
		}
	}
	g.Outcomes = legacy
	var marketID int64
	selections := make(map[uint]httpentity.FBSelection, 3)
	for i := range fb {
		if selection, ok := fbSelection(&fb[i]); ok {
			if (marketID != 0 && marketID != selection.MarketID) || len(selections) == 3 {
				return true
			}
			marketID = selection.MarketID
			selections[fb[i].ID] = selection
		}
	}
	g.FBOutcomeKeys = make(map[uint]string, len(selections))
	for _, oc := range fb {
		selection, ok := selections[oc.ID]
		if !ok {
			continue
		}
		key := marketmap.FBStrategyOutcomeKey(deref(g.MarketsByRowID[oc.MarketRowID].Name), g.MapKey, selection.Type, legacy)
		if key == "" {
			continue
		}
		g.FBOutcomeKeys[oc.ID] = key
		// This in-memory view feeds the existing moneyline selectors. The stored raw type remains fb_odds.
		oc.OutcomeType = "moneyline"
		g.Outcomes = append(g.Outcomes, oc)
	}
	return true
}

func hasTwoOutcomePlatforms(outcomes []persistententity.MarketOutcome) bool {
	for i := 1; i < len(outcomes); i++ {
		if outcomes[i].Platform != outcomes[0].Platform {
			return true
		}
	}
	return false
}
