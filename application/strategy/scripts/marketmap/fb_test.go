package marketmap

import (
	"testing"

	entity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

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
