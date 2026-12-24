package marketmap

import (
	"testing"

	entity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestFBStrategyOutcomeKeyLooseNames(t *testing.T) {
	ptr := func(s string) *string { return &s }
	peer := func(name, slug, competition string) entity.MarketOutcome {
		return entity.MarketOutcome{
			Platform: "POLYMARKET", OutcomeType: "moneyline",
			OutcomeName: ptr(name), Slug: ptr(slug), Competition: ptr(competition),
		}
	}
	cases := []struct {
		fixture string
		mapKey  string
		peers   []entity.MarketOutcome
		home    string
		away    string
	}{
		{
			fixture: "Kasimpasa vs Fenerbahce",
			mapKey:  "v1|土超|tur-kas-fen-2026-12-18",
			peers: []entity.MarketOutcome{
				peer("Will Kasımpaşa SK win on 2026-12-18?", "tur-kas-fen-2026-12-18-kas", "土超"),
				peer("Will Kasımpaşa SK vs. Fenerbahçe SK end in a draw?", "tur-kas-fen-2026-12-18-draw", "土超"),
				peer("Will Fenerbahçe SK win on 2026-12-18?", "tur-kas-fen-2026-12-18-fen", "土超"),
			},
			home: "kasımpaşa_sk",
			away: "fenerbahçe_sk",
		},
		{
			fixture: "FC Nuremberg vs VfL 1899 Osnabruck",
			mapKey:  "v1|德乙|bl2-fcn-vfl-2026-12-18",
			peers: []entity.MarketOutcome{
				peer("Will 1. FC Nürnberg win on 2026-12-18?", "bl2-fcn-vfl-2026-12-18-fcn", "德乙"),
				peer("Will 1. FC Nürnberg vs. VfL Osnabrück end in a draw?", "bl2-fcn-vfl-2026-12-18-draw", "德乙"),
				peer("Will VfL Osnabrück win on 2026-12-18?", "bl2-fcn-vfl-2026-12-18-vfl", "德乙"),
			},
			home: "1_fc_nürnberg",
			away: "vfl_osnabrück",
		},
		{
			fixture: "Stade Reims vs FC Rouen",
			mapKey:  "v1|法国杯|cde-rei-fcr-2026-12-19",
			peers: []entity.MarketOutcome{
				peer("Will Stade de Reims win on 2026-12-19?", "cde-rei-fcr-2026-12-19-rei", "法国杯"),
				peer("Will Stade de Reims vs. FC Rouen end in a draw?", "cde-rei-fcr-2026-12-19-draw", "法国杯"),
				peer("Will FC Rouen win on 2026-12-19?", "cde-rei-fcr-2026-12-19-fcr", "法国杯"),
			},
			home: "stade_de_reims",
			away: "rouen",
		},
		{
			fixture: "FC CFR 1907 Cluj vs CS Hunedoara",
			mapKey:  "v1|罗马尼亚超|rou1-fcc-cor-2026-12-18",
			peers: []entity.MarketOutcome{
				peer("Will FC CFR 1907 Cluj win on 2026-12-18?", "rou1-fcc-cor-2026-12-18-fcc", "罗马尼亚超"),
				peer("Will FC CFR 1907 Cluj vs. FC Corvinul 1921 Hunedoara end in a draw?", "rou1-fcc-cor-2026-12-18-draw", "罗马尼亚超"),
				peer("Will FC Corvinul 1921 Hunedoara win on 2026-12-18?", "rou1-fcc-cor-2026-12-18-cor", "罗马尼亚超"),
			},
			home: "cfr_1907_cluj",
			away: "corvinul_1921_hunedoara",
		},
		{
			fixture: "Charlton Athletic (w) vs Arsenal FC (w)",
			mapKey:  "v1|英格兰女足超|wsl-cha-ars-2026-12-20",
			peers: []entity.MarketOutcome{
				peer("Will Charlton Athletic win on 2026-12-20?", "wsl-cha-ars-2026-12-20-cha", "英格兰女足超"),
				peer("Will Charlton Athletic vs. Arsenal WFC end in a draw?", "wsl-cha-ars-2026-12-20-draw", "英格兰女足超"),
				peer("Will Arsenal WFC win on 2026-12-20?", "wsl-cha-ars-2026-12-20-ars", "英格兰女足超"),
			},
			home: "charlton",
			away: "arsenal",
		},
		{
			fixture: "Arsenal FC vs Sunderland AFC",
			mapKey:  "v1|英超|epl-ars-sun-2026-11-21",
			peers: []entity.MarketOutcome{
				peer("Will Arsenal win?", "epl-ars-sun-2026-11-21-ars", "英超"),
				peer("Will the match end in a draw?", "epl-ars-sun-2026-11-21-draw", "英超"),
				peer("Will Sunderland win?", "epl-ars-sun-2026-11-21-sun", "英超"),
			},
			home: "arsenal",
			away: "sunderland",
		},
	}
	for _, tc := range cases {
		home := FBStrategyOutcomeKey(tc.fixture, tc.mapKey, 1, tc.peers)
		away := FBStrategyOutcomeKey(tc.fixture, tc.mapKey, 2, tc.peers)
		draw := FBStrategyOutcomeKey(tc.fixture, tc.mapKey, 3, tc.peers)
		if home != tc.mapKey+"|"+tc.home || away != tc.mapKey+"|"+tc.away || draw != tc.mapKey+"|draw" {
			t.Fatalf("%s keys home=%q away=%q draw=%q", tc.fixture, home, away, draw)
		}
		if home == away {
			t.Fatalf("%s home and away collapsed to %q", tc.fixture, home)
		}
	}
}

func TestFBStrategyOutcomeKeyNBAAbbreviatedNickname(t *testing.T) {
	ptr := func(s string) *string { return &s }
	peers := []entity.MarketOutcome{{
		Platform: "POLYMARKET", OutcomeType: "moneyline",
		OutcomeName: ptr("Mavericks vs. Kings"),
		Slug:        ptr("nba-dal-sac-2026-12-23"),
		Competition: ptr("NBA"),
	}}
	key := "v1|NBA|nba-dal-sac-2026-12-23"
	if got := FBStrategyOutcomeKey("Sacramento Kings vs Dallas Mavericks", key, 2, peers); got != key+"|mavericks" {
		t.Fatalf("NBA nickname key = %q", got)
	}
}

func TestFBStrategyOutcomeKeyRejectsWrongSide(t *testing.T) {
	ptr := func(s string) *string { return &s }
	peers := []entity.MarketOutcome{
		{Platform: "POLYMARKET", OutcomeType: "moneyline", OutcomeName: ptr("Will Galatasaray SK win on 2026-12-18?"), Slug: ptr("tur-gal-fen-2026-12-18-gal"), Competition: ptr("土超")},
		{Platform: "POLYMARKET", OutcomeType: "moneyline", OutcomeName: ptr("Will Galatasaray SK vs. Fenerbahçe SK end in a draw?"), Slug: ptr("tur-gal-fen-2026-12-18-draw"), Competition: ptr("土超")},
		{Platform: "POLYMARKET", OutcomeType: "moneyline", OutcomeName: ptr("Will Fenerbahçe SK win on 2026-12-18?"), Slug: ptr("tur-gal-fen-2026-12-18-fen"), Competition: ptr("土超")},
	}
	if got := FBStrategyOutcomeKey("Kasimpasa vs Fenerbahce", "v1|土超|tur-kas-fen-2026-12-18", 1, peers); got != "" {
		t.Fatalf("Kasimpasa must not take Galatasaray, got %q", got)
	}
	if got := FBStrategyOutcomeKey("Kasimpasa vs Fenerbahce", "v1|土超|tur-kas-fen-2026-12-18", 2, peers); got != "v1|土超|tur-kas-fen-2026-12-18|fenerbahçe_sk" {
		t.Fatalf("Fenerbahce away key = %q", got)
	}
}

func TestFBStrategyOutcomeKeyLeagueAlias(t *testing.T) {
	ptr := func(s string) *string { return &s }
	const key = "v1|阿联酋超|uae-hat-dub-2026-12-19"
	peers := []entity.MarketOutcome{
		{Platform: "POLYMARKET", OutcomeType: "moneyline",
			OutcomeName: ptr("Will Hatta SC win on 2026-12-19?"), Slug: ptr("uae-hat-dub-2026-12-19-hat"),
			Competition: ptr("阿联酋超"), CompetitionEn: ptr("UAE Pro League")},
		{Platform: "POLYMARKET", OutcomeType: "moneyline",
			OutcomeName: ptr("Will Dubai United FC win on 2026-12-19?"), Slug: ptr("uae-hat-dub-2026-12-19-dub"),
			Competition: ptr("阿联酋超"), CompetitionEn: ptr("UAE Pro League")},
	}
	home := FBStrategyOutcomeKey("Hatta SC vs United FC", key, 1, peers)
	away := FBStrategyOutcomeKey("Hatta SC vs United FC", key, 2, peers)
	if home != key+"|hatta" || away != key+"|dubai_united" {
		t.Fatalf("home=%q away=%q", home, away)
	}
	peers[1].CompetitionEn = ptr("Premier League")
	if got := FBStrategyOutcomeKey("Hatta SC vs United FC", key, 2, peers); got != "" {
		t.Fatalf("alias must not leak across leagues: %s", got)
	}
}
