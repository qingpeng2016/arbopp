package marketmap

import (
	"testing"

	entity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestFBTeamNamesMatchSameFixture(t *testing.T) {
	ptr := func(s string) *string { return &s }
	start := "2026-12-11 17:30:00"
	key := func(name string) (fbFixtureMatchKey, bool) {
		return fbMatchKey(&entity.Market{Name: ptr(name), EventStartTime: ptr(start)})
	}
	same := [][2]string{
		{"Al Kholood Club vs AL Hilal", "Al Kholood Saudi Club vs. Al Hilal Saudi Club"},
		{"Corum FK vs Amed Sportif Faaliyetler", "Çorum FK vs. Amed Sportif"},
		{"Arminia Bielefeld vs 1 FC Kaiserslautern", "DSC Arminia Bielefeld vs. 1. FC Kaiserslautern"},
		{"1. FC Magdeburg vs FC Nuremberg", "1. FC Magdeburg vs. 1. FC Nürnberg"},
		{"Al Ittihad Jeddah vs AL Ahli Saudi FC", "Al Ittihad Saudi Club vs. Al Ahli Saudi Club"},
		{"US Salernitana vs USD Audace Cerignola", "US Salernitana vs. Audace Cerignola"},
		{"Legia Warszawa vs MKS Pogon Szczecin", "Legia Warszawa vs. Pogon Szczecin"},
		{"The Strongest vs Club Deportivo Guabira", "Club The Strongest vs. Club Guabirá"},
		{"Club Aurora vs Blooming Santa Cruz", "Club Aurora vs. Club Blooming"},
	}
	for _, pair := range same {
		a, okA := key(pair[0])
		b, okB := key(pair[1])
		if !okA || !okB || a != b {
			t.Fatalf("want same fixture %q / %q got %#v %#v", pair[0], pair[1], a, b)
		}
	}
	different := [][2]string{
		{"Arminia Bielefeld vs 1 FC Kaiserslautern", "1. FC Magdeburg vs. 1. FC Nürnberg"},
		{"US Salernitana vs USD Audace Cerignola", "FC Crotone vs. Scafatese Calcio 1922"},
		{"Brentford FC vs Arsenal FC", "Brentford Town vs Arsenal FC"},
		{"Brentford FC vs Arsenal FC", "Brentford FC U21 vs Arsenal FC U21"},
		{"Club Aurora vs Blooming Santa Cruz", "The Strongest vs Club Deportivo Guabira"},
	}
	for _, pair := range different {
		a, okA := key(pair[0])
		b, okB := key(pair[1])
		if !okA || !okB || a == b {
			t.Fatalf("want different fixtures %q / %q", pair[0], pair[1])
		}
	}
}

func TestMatchFBFixtures(t *testing.T) {
	ptr := func(s string) *string { return &s }
	fb := entity.Market{ID: 3, Platform: "FB", Name: ptr("Brentford FC vs Arsenal FC"), EventStartTime: ptr("2026-12-02 20:15:00")}
	poly := entity.Market{ID: 1, Platform: "POLYMARKET", Name: ptr("Brentford FC vs. Arsenal FC"), EventStartTime: ptr("2026-12-02 20:15:00")}
	sx := entity.Market{ID: 2, Platform: "SXBET", Name: ptr("Arsenal vs Brentford"), EventStartTime: ptr("2026-12-02T15:15:00-05:00")}
	group := fixtureGroupKey{competition: "英超", competitionEn: "Premier League", fixtureID: "epl-bre-ars-2026-12-02"}
	other := fixtureGroupKey{competition: "英超", competitionEn: "Premier League", fixtureID: "other"}
	polyMember, sxMember := mapMember{1, "POLYMARKET"}, mapMember{2, "SXBET"}
	for _, tc := range []struct {
		name      string
		fbName    string
		fbStart   string
		ambiguous bool
		secondFB  bool
		want      bool
	}{
		{"matches existing canonical group with reordered teams and UTC equivalent", *fb.Name, *fb.EventStartTime, false, false, true},
		{"different kickoff", *fb.Name, "2026-12-02 20:16:00", false, false, false},
		{"missing kickoff", *fb.Name, "", false, false, false},
		{"different age category", "Brentford FC U21 vs Arsenal FC U21", *fb.EventStartTime, false, false, false},
		{"different team with shared name", "Brentford Town vs Arsenal FC", *fb.EventStartTime, false, false, false},
		{"two possible legacy fixture groups", *fb.Name, *fb.EventStartTime, true, false, false},
		{"two FB fixtures claim one group", *fb.Name, *fb.EventStartTime, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := fb
			one.Name, one.EventStartTime = ptr(tc.fbName), ptr(tc.fbStart)
			rows := []entity.Market{poly, sx, one}
			idxs := []int{2}
			groups := map[fixtureGroupKey][]mapMember{group: {polyMember, sxMember}}
			if tc.ambiguous {
				groups[group] = []mapMember{polyMember}
				groups[other] = []mapMember{sxMember}
			}
			if tc.secondFB {
				two := one
				two.ID = 4
				rows, idxs = append(rows, two), append(idxs, 3)
			}
			got := matchFBFixtures(rows, idxs, groups)
			if (got[group].id == fb.ID) != tc.want || (!tc.want && len(got) != 0) {
				t.Fatalf("matchFBFixtures = %v, want successful match: %v", got, tc.want)
			}
		})
	}
}
