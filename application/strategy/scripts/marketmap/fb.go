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

// Attach FB after legacy matching. A fixture and its candidate group must be unique on both sides.
func matchFBFixtures(rows []persistententity.Market, fbIdxs []int, groups map[fixtureGroupKey][]mapMember) map[fixtureGroupKey]mapMember {
	if len(fbIdxs) == 0 || len(groups) == 0 {
		return nil
	}
	rowsByID := make(map[uint]*persistententity.Market, len(rows))
	for i := range rows {
		rowsByID[rows[i].ID] = &rows[i]
	}
	legacyByKey := make(map[fbFixtureMatchKey]map[fixtureGroupKey]struct{})
	for group, members := range groups {
		kept, _ := pickOneMarketPerPlatform(rows, members, group.fixtureID)
		for _, legacy := range kept {
			if key, ok := fbMatchKey(rowsByID[legacy.id]); ok {
				if legacyByKey[key] == nil {
					legacyByKey[key] = make(map[fixtureGroupKey]struct{})
				}
				legacyByKey[key][group] = struct{}{}
			}
		}
	}
	candidates := make(map[fixtureGroupKey][]mapMember)
	for _, idx := range fbIdxs {
		row := &rows[idx]
		key, ok := fbMatchKey(row)
		if !ok {
			continue
		}
		for group := range legacyByKey[key] {
			candidates[group] = append(candidates[group], mapMember{id: row.ID, platform: appcommon.PlatformFB})
		}
	}
	out := make(map[fixtureGroupKey]mapMember)
	for group, list := range candidates {
		fb := list[0]
		key, _ := fbMatchKey(rowsByID[fb.id])
		if len(list) == 1 && len(legacyByKey[key]) == 1 {
			out[group] = fb
		}
	}
	return out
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
