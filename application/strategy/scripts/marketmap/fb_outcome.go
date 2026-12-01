package marketmap

import (
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// FBStrategyOutcomeKey matches a confirmed 1X2 selection to a legacy outcome within the same mapped fixture.
func FBStrategyOutcomeKey(fixtureName, mapKey string, selection int, peers []persistententity.MarketOutcome) string {
	if selection == 3 {
		return BuildOutcomeGroupKeyFromMapKey(mapKey, "draw")
	}
	if selection < 1 || selection > 2 {
		return ""
	}
	teams := reFixtureVs.Split(foldFixtureName(fixtureName), -1)
	if len(teams) != 2 {
		return ""
	}
	team := teams[selection-1]
	wanted := fbTeamName(team)
	other := fbTeamName(teams[2-selection])
	if wanted == "" || wanted == other {
		return ""
	}
	wantedNorm := canonicalOutcomeNorm(appcommon.PlatformFB, team, "")
	otherNorm := canonicalOutcomeNorm(appcommon.PlatformFB, teams[2-selection], "")
	var key string
	for i := range peers {
		peer := &peers[i]
		if peer.Platform == appcommon.PlatformFB || !strings.EqualFold(peer.OutcomeType, "moneyline") {
			continue
		}
		p := parseMarketRow(peer, nil)
		if !p.ParseOK || p.OutcomeNorm == "draw" || fbTeamName(foldFixtureName(p.OutcomeTeam)) == other ||
			(otherNorm != wantedNorm && p.OutcomeNorm == otherNorm) {
			continue
		}
		if fbTeamName(foldFixtureName(p.OutcomeTeam)) != wanted && (wantedNorm == otherNorm || wantedNorm != p.OutcomeNorm) &&
			canonicalOutcomeNorm(appcommon.PlatformFB, foldFixtureName(p.OutcomeTeam), "") != wantedNorm {
			continue
		}
		candidate := BuildOutcomeGroupKeyFromMapKey(mapKey, p.OutcomeNorm)
		if key != "" && candidate != key {
			return ""
		}
		key = candidate
	}
	return key
}
