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
		if !p.ParseOK || p.OutcomeNorm == "draw" {
			continue
		}
		competition := ""
		if peer.CompetitionEn != nil {
			competition = *peer.CompetitionEn
		}
		polyName := fbScopedTeamName(fbTeamName(foldFixtureName(p.OutcomeTeam)), competition)
		matchWanted := fbOutcomeSideMatch(fbScopedTeamName(wanted, competition), wantedNorm, polyName, p.OutcomeTeam, p.OutcomeNorm)
		matchOther := fbOutcomeSideMatch(fbScopedTeamName(other, competition), otherNorm, polyName, p.OutcomeTeam, p.OutcomeNorm)
		if matchWanted && matchOther {
			return ""
		}
		if !matchWanted || matchOther {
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

// fbOutcomeSideMatch uses the same loose team rule as fixture mapping, and keeps
// the old exact-norm fallback so already aligned names stay aligned.
func fbOutcomeSideMatch(fbName, fbNorm, polyName, polyTeam, polyNorm string) bool {
	if fbSideCompatible(fbName, polyName) {
		return true
	}
	if fbNorm == "" {
		return false
	}
	return fbNorm == polyNorm || fbNorm == canonicalOutcomeNorm(appcommon.PlatformFB, foldFixtureName(polyTeam), "")
}
