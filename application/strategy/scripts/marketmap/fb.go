package marketmap

import (
	"sort"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// FB kickoffs can differ from Polymarket by a few minutes, and by one second
// when a platform stores 19:45:01. Five minutes stays inside one fixture slot.
const fbKickoffSkew = 5 * time.Minute

type fbFixtureMatchKey struct {
	scope string
	start int64
	teams [2]string
}

// matchFBFixtures attaches each FB row to one legacy group.
// Kickoff must fall within fbKickoffSkew. Team names match after folding and dropping
// club words, so "Celta Vigo" and "RC Celta de Vigo" are the same side.
// A fixture is kept only when exactly one FB row and exactly one group agree.
// 只在已统一的运动和联赛范围内匹配，避免同名球队跨联赛、年龄组或男女组误配。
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
		for _, legacy := range members {
			row := rowsByID[legacy.id]
			key, ok := fbMatchKey(row)
			if !ok || key.scope == "" {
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
		if !ok || key.scope == "" {
			continue
		}
		for group := range exactLegacy[key] {
			exactCandidates[group] = append(exactCandidates[group], mapMember{id: row.ID, platform: appcommon.PlatformFB})
		}
	}
	for group, list := range exactCandidates {
		fb := list[0]
		key, _ := fbMatchKey(rowsByID[fb.id])
		if len(list) != 1 || len(exactLegacy[key]) != 1 || len(distinctPlatforms(groups[group])) != len(groups[group]) {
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
		if !ok || key.scope == "" || len(exactLegacy[key]) > 0 {
			continue // 有精确候选却未通过唯一性核验时，禁止降级匹配。
		}
		seen := make(map[fixtureGroupKey]struct{})
		for start, legs := range byStart {
			if !fbKickoffClose(key.start, start) {
				continue
			}
			for _, leg := range legs {
				if !fbSameFixture(row, leg.row) {
					continue
				}
				seen[leg.group] = struct{}{}
			}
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
		if _, taken := matchedGroup[group]; taken || len(ids) != 1 || len(distinctPlatforms(groups[group])) != len(groups[group]) {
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
	cat, sub := marketCategorySub(m)
	competition := ""
	if m.CompetitionEn != nil {
		competition = *m.CompetitionEn
	}
	key.scope = leagueBucketKey(cat, sub, competition)
	key.start = start.UnixNano()
	key.teams = [2]string{fbScopedTeamName(fbTeamName(parts[0]), competition), fbScopedTeamName(fbTeamName(parts[1]), competition)}
	if key.teams[0] == "" || key.teams[1] == "" || key.teams[0] == key.teams[1] {
		return key, false
	}
	sort.Strings(key.teams[:])
	return key, true
}

func fbSameFixture(a, b *persistententity.Market) bool {
	ka, oka := fbMatchKey(a)
	kb, okb := fbMatchKey(b)
	if !oka || !okb || ka.scope != kb.scope || !fbKickoffClose(ka.start, kb.start) {
		return false
	}
	direct := fbFixtureSideCompatible(ka.teams[0], kb.teams[0], a, b) && fbFixtureSideCompatible(ka.teams[1], kb.teams[1], a, b)
	swap := fbFixtureSideCompatible(ka.teams[0], kb.teams[1], a, b) && fbFixtureSideCompatible(ka.teams[1], kb.teams[0], a, b)
	return direct || swap
}

func fbFixtureSideCompatible(a, b string, left, right *persistententity.Market) bool {
	if fbSideCompatible(a, b) {
		return true
	}
	if left == nil || right == nil || left.SubCategory == nil || right.SubCategory == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(*left.SubCategory), "Basketball") ||
		!strings.EqualFold(strings.TrimSpace(*right.SubCategory), "Basketball") {
		return false
	}
	// Basketball feeds commonly use the nickname on Polymarket and the full
	// city-plus-nickname on FB, such as "Lakers" and "Los Angeles Lakers".
	return teamNameSuffixMatch(a, b)
}

func fbKickoffClose(a, b int64) bool {
	delta := a - b
	if delta < 0 {
		delta = -delta
	}
	return delta <= fbKickoffSkew.Nanoseconds()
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
	case "milano":
		return "milan"
	default:
		return word
	}
}

func fbNoiseToken(word string) bool {
	switch word {
	case "de", "da", "do", "of", "the", "and", "e",
		"rc", "rcd", "cd", "el", "al", "asd", "jk", "sl", "calcio", "us", "as",
		"fc", "cf", "sc", "afc", "ac", "fk", "club", "saudi",
		"sk", "ss", "sv", "sg", "cs", "spvgg", "bv", "uc", "ssd", "acs",
		"wfc", "lfc", "football":
		return true
	}
	if fbYearToken(word) || fbClubNumberToken(word) {
		return true
	}
	return len(word) < 2 && word != "b"
}

func fbYearToken(word string) bool {
	return len(word) == 4 && allDigits(word) && word >= "1800" && word <= "2099"
}

func fbClubNumberToken(word string) bool {
	return len(word) == 2 && allDigits(word)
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
	"corvinul": {}, "futbol": {}, "amsterdam": {}, "rotterdam": {},
	"eindhoven": {}, "nijmegen": {}, "alkmaar": {}, "glasgow": {},
	"leeuwarden": {}, "sporting": {}, "samarinda": {},
	"amadora": {}, "madeira": {}, "azores": {}, "guimaraes": {},
	"bucuresti": {}, "fotbal": {}, "spa": {}, "zagreb": {}, "belupo": {},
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
	name = strings.Join(collapseInitials(kept), " ")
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
	case "inter milan", "inter milano", "internazionale", "internazionale milano":
		return "inter"
	case "az alkmaar":
		return "az"
	case "nec nijmegen":
		return "nec"
	case "psv eindhoven":
		return "psv"
	case "ajax amsterdam":
		return "ajax"
	case "feyenoord rotterdam":
		return "feyenoord"
	case "celtic glasgow":
		return "celtic"
	case "glasgow rangers":
		return "rangers"
	case "holly hock", "mito holly hock":
		return "mito hollyhock"
	case "istanbul basaksehir", "rams basaksehir", "basaksehir":
		return "basaksehir"
	case "buyuksehir belediye erzurumspor":
		return "erzurumspor"
	case "real racing", "real racing club", "racing santander":
		return "racing santander"
	case "real sociedad de futbol", "real sociedad futbol", "real sociedad":
		return "real sociedad"
	case "real sociedad de futbol b", "real sociedad b":
		return "real sociedad b"
	case "sporting gijon", "real sporting de gijon", "real sporting gijon", "real sporting":
		return "sporting gijon"
	case "slaven", "slaven belupo":
		return "slaven belupo"
	case "rudes", "rudes zagreb":
		return "rudes"
	case "borneo", "borneo samarinda":
		return "borneo"
	case "sporting delhi", "sporting club delhi":
		return "delhi"
	case "rc a coruna", "rc la coruna", "deportivo a coruna", "deportivo la coruna":
		return "deportivo la coruna"
	case "sef torres sassari":
		return "sef torres"
	case "rayo vallecano", "rayo vallecano de madrid", "rayo vallecano madrid":
		return "rayo vallecano"
	case "alverca", "alverca futebol":
		return "alverca"
	case "estrela da amadora", "estrela amadora":
		return "estrela"
	case "maritimo madeira":
		return "maritimo"
	case "santa clara azores":
		return "santa clara"
	case "nacional madeira":
		return "nacional"
	case "vitoria guimaraes":
		return "vitoria"
	case "dinamo 1948", "dinamo bucuresti", "dinamo bucuresti 1948":
		return "dinamo bucuresti"
	case "rapid 1923", "rapid bucuresti", "rapid bucuresti 1923":
		return "rapid bucuresti"
	case "fcsb", "fotbal club fcsb", "fotbal fcsb":
		return "fcsb"
	case "sepsi osk", "sepsi osk sfantu gheorghe", "acs sepsi osk sfantu gheorghe":
		return "sepsi osk"
	case "yellow red kv mechelen", "yellow red mechelen":
		return "kv mechelen"
	case "stade rennais", "stade rennes":
		return "stade rennes"
	case "stade brestois", "stade brestois 29", "stade brest", "stade brest 29":
		return "stade brest"
	case "racing de france", "rc france", "rc france football":
		return "racing de france"
	case "orleans loiret", "us orleans loiret":
		return "orleans"
	case "sas epinal":
		return "epinal"
	case "pergolettese crema", "us pergolettese crema":
		return "pergolettese"
	default:
		return name
	}
}

func collapseInitials(words []string) []string {
	out := make([]string, 0, len(words))
	var initials strings.Builder
	flush := func() {
		if initials.Len() == 0 {
			return
		}
		out = append(out, initials.String())
		initials.Reset()
	}
	for _, word := range words {
		if len(word) == 1 && word != "b" {
			initials.WriteString(word)
			continue
		}
		flush()
		out = append(out, word)
	}
	flush()
	return out
}

// fbScopedTeamName 只替换已核对联赛内的完整队名，保留其他联赛和梯队的名称区别。
func fbScopedTeamName(name, competition string) string {
	if canonical, ok := fbLeagueTeamAliases[strings.ToLower(strings.TrimSpace(competition))][name]; ok {
		return canonical
	}
	return name
}

var fbLeagueTeamAliases = map[string]map[string]string{
	"saudi pro league": {
		"al shabab ksa": "al shabab",
	},
	"coupe de france": {
		"cosne usc football":    "us cosne",
		"limonest saint didier": "limonest",
		"racing de lens":        "rc lens",
		"us reipertswille":      "us reipertswiller",
		"sable sur sarthe":      "sable",
		"stade rennais 1901":    "stade rennes",
		"us pays de saint omer": "us saint omer",
		"st pryve st hilaire":   "saint pryve saint hilaire",
		"us orleans":            "orleans",
		"st ouen l aumone as":   "as saint ouen l aumone",
	},
	"laliga": {
		"athletic":            "athletic bilbao",
		"real betis balompie": "real betis",
	},
	"serie c": {
		"ssd citta di campobasso": "campobasso",
		"reggiana 1919":           "reggiana",
		"calcio desenzano":        "desenzano calvina",
	},
	"laliga2": {
		"celta fortuna b": "celta fortuna",
	},
	"liga portugal 2": {
		"sporting lisbon b": "sporting cp b",
		"portimonense sad":  "portimonense",
	},
	"uae pro league": {
		"united":            "dubai united",
		"al nasr dubai csc": "al nasr dubai",
	},
	"indonesia liga 1": {
		"garudayaksa": "garuda yaksa",
	},
	"egyptian premier league": {
		"sharkia enppi": "enppi",
		"abo qir semad": "abu qair semads",
	},
	"women's super league 2": {
		"sheffield united lfc": "sheffield united w",
		"sunderland":           "sunderland w",
	},
}
