package marketmap

import (
	"sort"
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

type fbFixtureMatchKey struct {
	start int64
	teams [2]string
}

// matchFBFixtures attaches each FB row to one legacy group.
// Kickoff must be the same instant. Team names match after folding and dropping
// club words, so "Celta Vigo" and "RC Celta de Vigo" are the same side.
// A fixture is kept only when exactly one FB row and exactly one group agree.
// groups may span competition_en buckets; the caller passes every league together.
func matchFBFixtures(rows []persistententity.Market, fbIdxs []int, groups map[fixtureGroupKey][]mapMember) map[fixtureGroupKey]mapMember {
	if len(fbIdxs) == 0 || len(groups) == 0 {
		return nil
	}
	rowsByID := make(map[uint]*persistententity.Market, len(rows))
	for i := range rows {
		rowsByID[rows[i].ID] = &rows[i]
	}
	byStart := make(map[int64][]fbLegacyCandidate)
	exactLegacy := make(map[fbFixtureMatchKey]map[fixtureGroupKey]struct{})
	for group, members := range groups {
		kept, _ := pickOneMarketPerPlatform(rows, members, group.fixtureID)
		for _, legacy := range kept {
			row := rowsByID[legacy.id]
			key, ok := fbMatchKey(row)
			if !ok {
				continue
			}
			byStart[key.start] = append(byStart[key.start], fbLegacyCandidate{group: group, row: row})
			if exactLegacy[key] == nil {
				exactLegacy[key] = make(map[fixtureGroupKey]struct{})
			}
			exactLegacy[key][group] = struct{}{}
		}
	}
	out := make(map[fixtureGroupKey]mapMember)
	matchedFB := make(map[uint]struct{})
	matchedGroup := make(map[fixtureGroupKey]struct{})
	// Exact team strings first, so an already-correct pair is not dropped when a looser name also overlaps.
	exactCandidates := make(map[fixtureGroupKey][]mapMember)
	for _, idx := range fbIdxs {
		row := &rows[idx]
		key, ok := fbMatchKey(row)
		if !ok {
			continue
		}
		for group := range exactLegacy[key] {
			exactCandidates[group] = append(exactCandidates[group], mapMember{id: row.ID, platform: appcommon.PlatformFB})
		}
	}
	for group, list := range exactCandidates {
		fb := list[0]
		key, _ := fbMatchKey(rowsByID[fb.id])
		if len(list) != 1 || len(exactLegacy[key]) != 1 {
			continue
		}
		out[group] = fb
		matchedFB[fb.id] = struct{}{}
		matchedGroup[group] = struct{}{}
	}
	groupFBs := make(map[fixtureGroupKey]map[uint]struct{})
	for _, idx := range fbIdxs {
		row := &rows[idx]
		if _, taken := matchedFB[row.ID]; taken {
			continue
		}
		key, ok := fbMatchKey(row)
		if !ok {
			continue
		}
		seen := make(map[fixtureGroupKey]struct{})
		for _, leg := range byStart[key.start] {
			if _, taken := matchedGroup[leg.group]; taken {
				continue
			}
			if !fbSameFixture(row, leg.row) {
				continue
			}
			seen[leg.group] = struct{}{}
		}
		if len(seen) != 1 {
			continue
		}
		var group fixtureGroupKey
		for group = range seen {
		}
		if groupFBs[group] == nil {
			groupFBs[group] = make(map[uint]struct{})
		}
		groupFBs[group][row.ID] = struct{}{}
	}
	for group, ids := range groupFBs {
		if len(ids) != 1 {
			continue
		}
		var id uint
		for id = range ids {
		}
		out[group] = mapMember{id: id, platform: appcommon.PlatformFB}
	}
	return out
}

type fbLegacyCandidate struct {
	group fixtureGroupKey
	row   *persistententity.Market
}

func fbMatchKey(m *persistententity.Market) (fbFixtureMatchKey, bool) {
	var key fbFixtureMatchKey
	if m == nil || m.Name == nil || m.EventStartTime == nil {
		return key, false
	}
	start, ok := parseMarketEventStart(*m.EventStartTime)
	if !ok {
		return key, false
	}
	parts := reFixtureVs.Split(foldFixtureName(*m.Name), -1)
	if len(parts) != 2 {
		return key, false
	}
	key.start = start.UnixNano()
	key.teams = [2]string{fbTeamName(parts[0]), fbTeamName(parts[1])}
	if key.teams[0] == "" || key.teams[1] == "" || key.teams[0] == key.teams[1] {
		return key, false
	}
	sort.Strings(key.teams[:])
	return key, true
}

func fbSameFixture(a, b *persistententity.Market) bool {
	ka, oka := fbMatchKey(a)
	kb, okb := fbMatchKey(b)
	if !oka || !okb || ka.start != kb.start {
		return false
	}
	direct := fbSideCompatible(ka.teams[0], kb.teams[0]) && fbSideCompatible(ka.teams[1], kb.teams[1])
	swap := fbSideCompatible(ka.teams[0], kb.teams[1]) && fbSideCompatible(ka.teams[1], kb.teams[0])
	return direct || swap
}

func fbSideCompatible(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	ta, tb := fbSideTokens(a), fbSideTokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	if tokenSetEqual(ta, tb) {
		return true
	}
	return tokenSoftSubset(ta, tb) || tokenSoftSubset(tb, ta)
}

func fbSideTokens(name string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, word := range strings.Fields(name) {
		word = fbTokenAlias(word)
		if word == "" || fbNoiseToken(word) {
			continue
		}
		out[word] = struct{}{}
	}
	return out
}

func fbTokenAlias(word string) string {
	switch word {
	case "prague":
		return "praha"
	case "kriviy", "kryvyi", "krivyi", "kryviy":
		return "kryvyi"
	case "alexandria", "iskandary", "iskandariya":
		return "alexandria"
	default:
		return word
	}
}

func fbNoiseToken(word string) bool {
	switch word {
	case "de", "da", "do", "of", "the", "and", "e",
		"rc", "rcd", "cd", "el", "al", "asd", "jk", "sl", "calcio", "us", "as",
		"fc", "cf", "sc", "afc", "ac", "fk", "club", "saudi":
		return true
	}
	if len(word) == 4 && word[0] == '1' && word[1] == '9' && allDigits(word) {
		return true
	}
	if len(word) == 4 && word[0] == '2' && word[1] == '0' && allDigits(word) {
		return true
	}
	return len(word) < 2 && word != "b"
}

func allDigits(word string) bool {
	for _, r := range word {
		if r < '0' || r > '9' {
			return false
		}
	}
	return word != ""
}

func tokenSetEqual(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for tok := range a {
		if _, ok := b[tok]; !ok {
			return false
		}
	}
	return true
}

// tokenSoftSubset is true when every token in short is in long, and every extra
// token on long is a club suffix or sponsor rather than a different club.
func tokenSoftSubset(short, long map[string]struct{}) bool {
	if len(short) == 0 || len(short) > len(long) {
		return false
	}
	for tok := range short {
		if _, ok := long[tok]; !ok {
			return false
		}
	}
	longEnough := false
	for tok := range short {
		if len(tok) >= 4 {
			longEnough = true
			break
		}
	}
	if !longEnough {
		return false
	}
	for tok := range long {
		if _, ok := short[tok]; ok {
			continue
		}
		if _, soft := fbSoftExtraTokens[tok]; !soft {
			return false
		}
	}
	return true
}

var fbSoftExtraTokens = map[string]struct{}{
	"barcelona": {}, "balompie": {}, "presisi": {}, "lampung": {},
	"roundglass": {}, "sport": {}, "lisboa": {},
	"montakhab": {}, "suez": {},
}

func fbTeamName(name string) string {
	words := strings.Fields(name)
	kept := words[:0]
	for _, word := range words {
		switch word {
		case "fc", "cf", "sc", "afc", "ac", "fk",
			"club", "saudi", "dsc", "usd", "mks", "deportivo", "faaliyetler":
			continue
		}
		kept = append(kept, word)
	}
	name = strings.Join(kept, " ")
	// Confirmed variants seen in the FB and other platforms' fixture rows.
	switch name {
	case "bayern munich":
		return "bayern munchen"
	case "north east united":
		return "northeast united"
	case "bayer 04 leverkusen":
		return "bayer leverkusen"
	case "nuremberg", "1 nurnberg":
		return "nurnberg"
	case "al ittihad jeddah":
		return "al ittihad"
	case "blooming santa cruz":
		return "blooming"
	default:
		return name
	}
}
