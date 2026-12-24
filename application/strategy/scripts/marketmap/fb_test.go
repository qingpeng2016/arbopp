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

func TestFBSameFixtureLooseNames(t *testing.T) {
	ptr := func(s string) *string { return &s }
	start := "2026-12-14 20:00:00"
	row := func(name string) *entity.Market {
		return &entity.Market{Name: ptr(name), EventStartTime: ptr(start)}
	}
	same := [][2]string{
		{"RCD Espanyol vs Celta Vigo", "RCD Espanyol de Barcelona vs. RC Celta de Vigo"},
		{"SL Benfica vs SC Braga", "Sport Lisboa e Benfica vs. SC Braga"},
		{"Zamora CF vs Real Betis", "Zamora CF vs. Real Betis Balompié"},
		{"Kerala Blasters FC vs RoundGlass Punjab FC", "Kerala Blasters FC vs. Punjab FC"},
		{"Barletta Calcio vs Sorrento Calcio", "Barletta Calcio vs. ASD Sorrento 1945"},
		{"US Latina Calcio 1932 vs AS Livorno", "Latina Calcio vs. US Livorno 1915"},
		{"Karpaty Lviv vs FC Kryvbas Kriviy Rih", "FK Karpaty Lviv vs. FK Kryvbas Kryvyi Rih"},
		{"Manchester City FC vs Bradford City", "Manchester City FC vs. Bradford City AFC"},
		{"Gaziantep FK vs Besiktas JK", "Gaziantep FK vs. Beşiktaş JK"},
		{"Persita Tangerang vs Bhayangkara FC", "Persita Tangerang vs. Bhayangkara Presisi Lampung FC"},
		{"FK Teplice vs AC Sparta Prague", "FK Teplice vs. AC Sparta Praha"},
		{"AL Ahly SC vs Asyut Petroleum", "El Ahly SC vs. Asyut Petroleum SC"},
		{"Pyramids FC vs National Bank of Egypt SC", "Pyramids FC vs. National Bank of Egypt Club"},
		{"Smouha SC vs Zamalek SC", "Smouha SC vs. Zamalek SC"},
		{"Zed FC vs Petrojet FC", "ZED FC vs. Montakhab Suez Petrojet"},
		{"Club Deportivo Eldense vs FC Andorra", "CD Eldense vs. FC Andorra"},
		{"FC Sochaux Montbeliard vs Montpellier HSC", "FC Sochaux-Montbéliard vs. Montpellier HSC"},
		{"ASC Otelul Galati vs FC Petrolul Ploiesti", "ASC Oțelul Galați vs. FC Petrolul Ploieşti"},
		{"Bologna FC vs Palermo FC", "Bologna FC 1909 vs. Palermo FC"},
		{"El Qanah vs Al Ittihad Alexandria", "El Qanah SC vs. El Ittihad SC El Iskandary"},
		{"Wadi Degla SC vs Ceramica Cleopatra", "Wadi Degla SC vs. Ceramica Cleopatra Club"},
		{"Kasimpasa vs Fenerbahce", "Kasımpaşa SK vs. Fenerbahçe SK"},
		{"FC Nuremberg vs VfL 1899 Osnabruck", "1. FC Nürnberg vs. VfL Osnabrück"},
		{"Frosinone Calcio vs Lazio", "Frosinone Calcio vs. SS Lazio"},
		{"Bayern Munich vs Werder Bremen", "FC Bayern München vs. SV Werder Bremen"},
		{"US Lecce vs Inter Milan", "US Lecce vs. FC Internazionale Milano"},
		{"Karlsruher SC vs Dynamo Dresden", "Karlsruher SC vs. SG Dynamo Dresden"},
		{"FC Heidenheim 1846 vs Eintracht Braunschweig", "1. FC Heidenheim vs. Eintracht Braunschweig"},
		{"SV Darmstadt 98 vs Greuther Furth", "SV Darmstadt 98 vs. SpVgg Greuther Fürth"},
		{"Istanbul Basaksehir vs Buyuksehir Belediye Erzurumspor", "Rams Başakşehir FK vs. Erzurumspor FK"},
		{"FC CFR 1907 Cluj vs CS Hunedoara", "FC CFR 1907 Cluj vs. FC Corvinul 1921 Hunedoara"},
		{"FC Augsburg vs SC Paderborn", "FC Augsburg vs. SC Paderborn 07"},
		{"FSV Mainz vs FC Koln", "1. FSV Mainz 05 vs. 1. FC Köln"},
		{"RB Leipzig vs Borussia Dortmund", "RB Leipzig vs. BV Borussia 09 Dortmund"},
		{"Union Berlin vs TSG Hoffenheim", "1. FC Union Berlin vs. TSG 1899 Hoffenheim"},
		{"TSG 1899 Hoffenheim II vs SV Wehen Wiesbaden", "TSG Hoffenheim II vs. SV Wehen Wiesbaden"},
		{"SC Cambuur vs FC Groningen", "SC Cambuur-Leeuwarden vs. FC Groningen"},
		{"SBV Excelsior vs AZ Alkmaar", "SBV Excelsior vs. AZ"},
		{"Feyenoord vs FC Twente", "Feyenoord Rotterdam vs. FC Twente"},
		{"Go Ahead Eagles vs Ajax Amsterdam", "Go Ahead Eagles vs. AFC Ajax"},
		{"NEC Nijmegen vs ADO Den Haag", "NEC vs. ADO Den Haag"},
		{"PSV Eindhoven vs PEC Zwolle", "PSV vs. PEC Zwolle"},
		{"Aberdeen FC vs Celtic Glasgow", "Aberdeen FC vs. Celtic FC"},
		{"Glasgow Rangers vs Heart of Midlothian FC", "Rangers FC vs. Heart of Midlothian FC"},
		{"Mito Hollyhock vs FC Tokyo", "FC Mito Holly Hock vs. FC Tōkyō"},
		{"LR Vicenza vs FC Sudtirol", "L.R. Vicenza vs. FC Südtirol"},
		{"Sevilla FC vs Racing Santander", "Sevilla FC vs. Real Racing Club"},
		{"RC Deportivo La Coruna vs Real Madrid", "RC Deportivo A Coruña vs. Real Madrid CF"},
		{"Real Sociedad B vs Cordoba CF", "Real Sociedad de Fútbol B vs. Córdoba CF"},
		{"Sporting Gijon vs CD Leganes", "Real Sporting de Gijón vs. CD Leganés"},
		{"FC Barcelona vs Real Sociedad", "FC Barcelona vs. Real Sociedad de Fútbol"},
		{"Aston Villa FC (w) vs London City Lionesses (w)", "Aston Villa WFC vs. London City Lionesses"},
	}
	for _, pair := range same {
		if !fbSameFixture(row(pair[0]), row(pair[1])) {
			t.Fatalf("want same fixture %q / %q", pair[0], pair[1])
		}
	}
	different := [][2]string{
		{"Brentford FC vs Arsenal FC", "Brentford Town vs Arsenal FC"},
		{"Brentford FC vs Arsenal FC", "Brentford FC U21 vs Arsenal FC U21"},
		{"RCD Espanyol vs Celta Vigo", "FC Barcelona vs RC Celta de Vigo"},
		{"RCD Espanyol de Barcelona vs Celta Vigo", "FC Barcelona vs RC Celta de Vigo"},
		{"Kasimpasa vs Fenerbahce", "Galatasaray SK vs. Fenerbahçe SK"},
		{"Frosinone Calcio vs Lazio", "Frosinone Calcio vs. SS Roma"},
		{"US Lecce vs Inter Milan", "US Lecce vs. AC Milan"},
		{"Aberdeen FC vs Celtic Glasgow", "Aberdeen FC vs. Rangers FC"},
	}
	for _, pair := range different {
		if fbSameFixture(row(pair[0]), row(pair[1])) {
			t.Fatalf("want different fixtures %q / %q", pair[0], pair[1])
		}
	}
}

func TestFBSameFixtureBasketballNicknames(t *testing.T) {
	ptr := func(s string) *string { return &s }
	row := func(platform, name string) *entity.Market {
		return &entity.Market{
			Platform: platform, Name: ptr(name), EventStartTime: ptr("2026-12-24 03:00:00"),
			Category: ptr("Sports"), SubCategory: ptr("Basketball"), CompetitionEn: ptr("NBA"),
		}
	}
	for _, pair := range [][2]string{
		{"Los Angeles Lakers vs Denver Nuggets", "Nuggets vs. Lakers"},
		{"LA Clippers vs Golden State Warriors", "Warriors vs. Clippers"},
		{"Sacramento Kings vs Dallas Mavericks", "Mavericks vs. Kings"},
	} {
		if !fbSameFixture(row("FB", pair[0]), row("POLYMARKET", pair[1])) {
			t.Fatalf("NBA nicknames did not match %q / %q", pair[0], pair[1])
		}
	}
}

func TestMatchFBFixturesWithinAlignedLeague(t *testing.T) {
	ptr := func(s string) *string { return &s }
	start := "2026-12-15 20:00:00"
	poly := entity.Market{ID: 1, Platform: "POLYMARKET", Name: ptr("Manchester City FC vs. Bradford City AFC"),
		EventStartTime: ptr(start), Category: ptr("Sports"), SubCategory: ptr("Football"), CompetitionEn: ptr("EFL CUP")}
	fb := poly
	fb.ID, fb.Platform, fb.Name = 3, "FB", ptr("Manchester City FC vs Bradford City")
	other := poly
	other.ID, other.CompetitionEn = 2, ptr("England League Cup")
	efl := fixtureGroupKey{competition: "英格兰联赛杯", competitionEn: "EFL CUP", fixtureID: "efl-mac-bra"}
	otherLeague := fixtureGroupKey{competition: "England League Cup", competitionEn: "England League Cup", fixtureID: "other"}
	rows := []entity.Market{poly, other, fb}
	groups := map[fixtureGroupKey][]mapMember{
		efl:         {{id: 1, platform: "POLYMARKET"}},
		otherLeague: {{id: 2, platform: "POLYMARKET"}},
	}
	got := matchFBFixtures(rows, []int{2}, groups)
	if got[efl].id != fb.ID || len(got) != 1 {
		t.Fatalf("matchFBFixtures = %v", got)
	}
	delete(groups, efl)
	if got := matchFBFixtures(rows, []int{2}, groups); len(got) != 0 {
		t.Fatalf("different league must not match: %v", got)
	}
}

func TestMatchFBFixtures(t *testing.T) {
	ptr := func(s string) *string { return &s }
	fb := entity.Market{ID: 3, Platform: "FB", Name: ptr("Brentford FC vs Arsenal FC"), EventStartTime: ptr("2026-12-02 20:15:00")}
	poly := entity.Market{ID: 1, Platform: "POLYMARKET", Name: ptr("Brentford FC vs. Arsenal FC"), EventStartTime: ptr("2026-12-02 20:15:00")}
	sx := entity.Market{ID: 2, Platform: "SXBET", Name: ptr("Arsenal vs Brentford"), EventStartTime: ptr("2026-12-02T15:15:00-05:00")}
	group := fixtureGroupKey{competition: "英超", competitionEn: "Premier League", fixtureID: "epl-bre-ars-2026-12-02"}
	other := fixtureGroupKey{competition: "英超", competitionEn: "Premier League", fixtureID: "other"}
	for _, row := range []*entity.Market{&fb, &poly, &sx} {
		row.Category, row.SubCategory, row.CompetitionEn = ptr("Sports"), ptr("Football"), ptr("Premier League")
	}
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
		{"kickoff one second apart", *fb.Name, "2026-12-02 20:15:01", false, false, true},
		{"kickoff four minutes apart", *fb.Name, "2026-12-02 20:19:00", false, false, true},
		{"different kickoff", *fb.Name, "2026-12-02 20:21:00", false, false, false},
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

func TestFBConfirmedLeagueAliases(t *testing.T) {
	ptr := func(s string) *string { return &s }
	cases := []struct{ league, fb, poly string }{
		{"Saudi Pro League", "Al Ittihad Jeddah vs AL Shabab FC (KSA)", "Al Ittihad Saudi Club vs. Al Shabab Saudi Club"},
		{"Coupe de France", "US Cosne vs AJ Auxerre", "Cosne USC Football vs. AJ Auxerre"},
		{"Coupe de France", "Limonest FC vs Annecy FC", "FC Limonest Saint-Didier vs. FC Annecy"},
		{"Coupe de France", "RC Lens vs US Reipertswille", "Racing Club de Lens vs. US Reipertswiller"},
		{"Coupe de France", "Sable sur Sarthe vs Stade Rennes", "Sablé FC vs. Stade Rennais FC 1901"},
		{"Coupe de France", "US Saint Omer vs Racing Besancon", "US Pays de Saint-Omer vs. Racing Besançon"},
		{"Coupe de France", "St Pryve St Hilaire FC vs US Orleans", "Saint-Pryvé Saint-Hilaire FC vs. US Orléans Loiret"},
		{"Coupe de France", "CO Les Ulis vs St Ouen L Aumone AS", "CO Les Ulis vs. AS Saint-Ouen-l'Aumône"},
		{"LaLiga", "Athletic Bilbao vs Real Betis", "Athletic Club vs. Real Betis Balompié"},
		{"Serie C", "SSD Citta Di Campobasso vs AC Reggiana", "Campobasso FC vs. Reggiana 1919"},
		{"Serie C", "Desenzano Calvina vs AS Cittadella", "Calcio Desenzano vs. AS Cittadella"},
		{"Women's Super League 2", "Sheffield United FC (w) vs Sunderland AFC (w)", "Sheffield United LFC vs. Sunderland AFC"},
		{"LaLiga2", "Celta Fortuna B vs Club Deportivo Eldense", "Celta Fortuna vs. CD Eldense"},
		{"Liga Portugal 2", "FC Porto B vs Sporting Lisbon B", "FC Porto B vs. Sporting CP B"},
		{"Egyptian Premier League", "Abu Qair Semads vs Wadi Degla SC", "Abo Qir Semad SC vs. Wadi Degla SC"},
		{"Liga Portugal 2", "Portimonense SC vs Lusitania FC Lourosa", "Portimonense SAD vs. Lusitania FC Lourosa"},
		{"UAE Pro League", "Hatta SC vs United FC", "Hatta SC vs. Dubai United FC"},
		{"Egyptian Premier League", "Asyut Petroleum vs Enppi Club", "Asyut Petroleum SC vs. Sharkia ENPPI"},
		{"UAE Pro League", "Al Nasr Dubai SC vs Khor Fakkan Club", "Al-Nasr Dubai CSC vs. Khor Fakkan Club"},
		{"Indonesia Liga 1", "PSIM Yogyakarta vs Garudayaksa FC", "Psim Yogyakarta vs. Garuda Yaksa"},
	}
	for _, tc := range cases {
		t.Run(tc.fb, func(t *testing.T) {
			row := func(name, league string) *entity.Market {
				return &entity.Market{Name: ptr(name), EventStartTime: ptr("2026-12-19 20:00:00"),
					Category: ptr("Sports"), SubCategory: ptr("Football"), CompetitionEn: ptr(league)}
			}
			if !fbSameFixture(row(tc.fb, tc.league), row(tc.poly, tc.league)) {
				t.Fatalf("confirmed fixture did not match: %s", tc.poly)
			}
			if fbSameFixture(row(tc.fb, tc.league), row(tc.poly, "different league")) {
				t.Fatal("matched across different leagues")
			}
		})
	}
	if got := fbScopedTeamName("celta fortuna b", "LaLiga"); got != "celta fortuna b" {
		t.Fatalf("reserve alias leaked across leagues: %s", got)
	}
	if got := fbScopedTeamName("united", "Premier League"); got != "united" {
		t.Fatalf("United alias leaked across leagues: %s", got)
	}
}
