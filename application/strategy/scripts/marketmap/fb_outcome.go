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
		} else if peer.Competition != nil {
			// Some synced Polymarket rows carry only the display competition.
			// It is still enough to classify NBA and other basketball rows.
			competition = *peer.Competition
		}
		polyName := fbScopedTeamName(fbTeamName(foldFixtureName(p.OutcomeTeam)), competition)
		matchWanted := fbOutcomeSideMatch(fbScopedTeamName(wanted, competition), wantedNorm, polyName, p.OutcomeTeam, p.OutcomeNorm, competition)
		matchOther := fbOutcomeSideMatch(fbScopedTeamName(other, competition), otherNorm, polyName, p.OutcomeTeam, p.OutcomeNorm, competition)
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
func fbOutcomeSideMatch(fbName, fbNorm, polyName, polyTeam, polyNorm, competition string) bool {
	if fbSideCompatible(fbName, polyName) {
		return true
	}
	// Basketball moneyline titles on Polymarket often abbreviate the team to
	// its nickname, for example "Mavericks vs. Kings" while FB uses
	// "Dallas Mavericks".  Treat a complete token suffix as the same side.
	// The boundary and four-character guard keep short generic fragments from
	// creating a false match.
	if isBasketballCompetition(competition) && teamNameSuffixMatch(fbName, polyName) {
		return true
	}
	if fbNorm == "" {
		return false
	}
	return fbNorm == polyNorm || fbNorm == canonicalOutcomeNorm(appcommon.PlatformFB, foldFixtureName(polyTeam), "")
}

func isBasketballCompetition(competition string) bool {
	c := strings.ToLower(strings.TrimSpace(competition))
	return strings.Contains(c, "nba") || strings.Contains(c, "wnba") || strings.Contains(c, "basketball") || strings.Contains(c, "ncaa") || strings.Contains(c, "euroleague")
}

func teamNameSuffixMatch(a, b string) bool {
	a = strings.TrimSpace(strings.ToLower(a))
	b = strings.TrimSpace(strings.ToLower(b))
	if len(a) < 4 || len(b) < 4 || a == b {
		return a == b && len(a) >= 4
	}
	return strings.HasSuffix(a, " "+b) || strings.HasSuffix(b, " "+a)
}
