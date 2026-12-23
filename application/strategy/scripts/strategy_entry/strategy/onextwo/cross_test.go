package onextwo

import (
	"encoding/json"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"testing"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

func TestCrossPicksCoverAllHalfSpreadDirections(t *testing.T) {
	for _, tc := range []struct {
		name     string
		yesLabel string
		noLabel  string
		want     map[string][][]bool
	}{
		{
			name:     "minus line",
			yesLabel: "Home -0.5",
			noLabel:  "Away +0.5",
			want: map[string][][]bool{
				"ONE_X2_VS_HALF_SPREAD_2LEG":    {{true, false}, {false, true}},
				"ONE_X2_VS_HALF_SPREAD_3LEG":    {{true, true, true}},
				"ONE_X2_NO_VS_HALF_SPREAD_3LEG": {{false, false, false}},
			},
		},
		{
			name:     "plus line",
			yesLabel: "Home +0.5",
			noLabel:  "Away -0.5",
			want: map[string][][]bool{
				"ONE_X2_VS_HALF_SPREAD_2LEG":    {{false, false}, {true, true}},
				"ONE_X2_VS_HALF_SPREAD_3LEG":    {{false, true, true}},
				"ONE_X2_NO_VS_HALF_SPREAD_3LEG": {{true, false, false}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := crossTestRunner(t, tc.yesLabel, tc.noLabel)
			picks := r.crossPicks()
			if len(picks) != 4 {
				t.Fatalf("picks=%d want 4: %+v", len(picks), picks)
			}
			seen := make(map[string][][]bool)
			for _, p := range picks {
				flags := make([]bool, p.count())
				for i := range flags {
					flags[i] = p.buyYesAt(i)
				}
				seen[p.Kind] = append(seen[p.Kind], flags)
				if p.Per >= 0.94 || p.Qty <= 0 || !p.SizeCheckOK {
					t.Fatalf("invalid pick cost/size: %+v", p)
				}
			}
			for kind, want := range tc.want {
				got := seen[kind]
				if len(got) != len(want) {
					t.Fatalf("%s got %v want %v", kind, got, want)
				}
				for _, expected := range want {
					found := false
					for _, actual := range got {
						if sameBools(actual, expected) {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("%s missing %v in %v", kind, expected, got)
					}
				}
			}
		})
	}
}

func TestCrossPicksAllowDrawAtOutcomeIndexZero(t *testing.T) {
	r := crossTestRunnerWithDrawFirst(t, "Home -0.5", "Away +0.5")
	if len(r.crossPicks()) != 4 {
		t.Fatal("draw at index zero must still build §5.3 picks")
	}
}

func crossTestRunner(t *testing.T, yesLabel, noLabel string) *Runner {
	t.Helper()
	return crossTestRunnerWithOutcomes(t, []entity.MarketOutcome{
		crossPolyOutcome(1, "Home", "home"),
		crossPolyOutcome(2, "Draw", "draw"),
		crossPolyOutcome(3, "Away", "away"),
		crossHandicapOutcome(4, yesLabel, noLabel),
	})
}

func crossTestRunnerWithDrawFirst(t *testing.T, yesLabel, noLabel string) *Runner {
	t.Helper()
	return crossTestRunnerWithOutcomes(t, []entity.MarketOutcome{
		crossPolyOutcome(1, "Draw", "draw"),
		crossPolyOutcome(2, "Home", "home"),
		crossPolyOutcome(3, "Away", "away"),
		crossHandicapOutcome(4, yesLabel, noLabel),
	})
}

func crossTestRunnerWithOutcomes(t *testing.T, outcomes []entity.MarketOutcome) *Runner {
	t.Helper()
	const mk = "v1|test|home-away-2026-12-21"
	now := time.Now().UTC()
	store := book.NewStore()
	for _, oc := range outcomes {
		if oc.Platform == appcommon.PlatformPolymarket {
			store.ApplyPolyBook(oc.YesTokenID, nil, []book.Level{{Price: .20, Size: 100}}, .01, 1, now)
			store.ApplyPolyBook(oc.NoTokenID, nil, []book.Level{{Price: .20, Size: 100}}, .01, 1, now)
		} else {
			store.ApplySxbetBook(oc.PlatformMarketOutcomeID, nil, []book.Level{{Price: .20, Size: 100}}, now)
			store.ApplySxbetNotAsksBook(oc.PlatformMarketOutcomeID, []book.Level{{Price: .20, Size: 100}}, now)
		}
	}
	keys := map[uint]string{}
	for i := range outcomes {
		if i == len(outcomes)-1 {
			continue
		}
		norm := []string{"home", "draw", "away"}[i]
		keys[outcomes[i].ID] = mk + "|" + norm
	}
	for i := range outcomes {
		outcomes[i].MapKey = strPtrCross(mk)
	}
	w := &watchgroup.Watch{Ctx: t.Context(), MapKey: mk, Outcomes: outcomes, OutcomeKeys: keys, Books: store, BySxbet: map[string]int{}, Ops: watchgroup.Ops{
		StrategyParams: func() (float64, float64) { return .94, 100 },
		OneX2Limits:    func() (float64, float64) { return .94, 1.9 },
	}}
	return Entry(w)
}

func crossPolyOutcome(id uint, name, token string) entity.MarketOutcome {
	return entity.MarketOutcome{ID: id, Platform: appcommon.PlatformPolymarket, OutcomeType: "moneyline", OutcomeName: strPtrCross(name), YesTokenID: "yes-" + token, NoTokenID: "no-" + token}
}

func crossHandicapOutcome(id uint, yesLabel, noLabel string) entity.MarketOutcome {
	cfg, _ := json.Marshal(map[string]string{"yes_label": yesLabel, "no_label": noLabel})
	config := string(cfg)
	return entity.MarketOutcome{ID: id, Platform: appcommon.PlatformSxbet, OutcomeType: "handicap", OutcomeName: strPtrCross(yesLabel + " vs " + noLabel), PlatformMarketOutcomeID: "sx-handicap", Config: &config}
}

func strPtrCross(s string) *string { return &s }

func sameBools(a, b []bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCrossDirectionsSurviveSourcePersistence(t *testing.T) {
	for _, sides := range [][2]string{{"Home -0.5", "Away +0.5"}, {"Home +0.5", "Away -0.5"}} {
		r := crossTestRunner(t, sides[0], sides[1])
		picks := r.crossPicks()
		if len(picks) != 4 {
			t.Fatalf("directions=%d", len(picks))
		}
		for _, p := range picks {
			h := GrabHit{Pick: p, Legs: r.snapTripleLegs(p), Limits: r.limits()}
			if buildOppBacktest(persistDeps{}, r.w.MapKey, h) == nil {
				t.Fatalf("%s rejected on save", p.Kind)
			}
			rows := liveOrdersForHit(yesno.PersistGrab{}, p.Kind, r.w.MapKey, "offline", "{}", h, time.Now())
			if len(rows) != p.count() {
				t.Fatalf("%s lost leg", p.Kind)
			}
			for i, o := range rows {
				o.ID = uint(i + 1)
				var timeline struct {
					LegNo  uint8 `json:"leg_no"`
					Timing struct {
						Pre int64 `json:"pre_api_ms"`
					} `json:"leg_timing"`
				}
				if json.Unmarshal([]byte(o.TimeList), &timeline) != nil || timeline.LegNo != uint8(i+1) {
					t.Fatalf("missing per-leg timeline %s", o.TimeList)
				}
				if !o.RepairSource() || o.SideNo != uint8(i+1) || (o.Side == "YES") != p.buyYesAt(i) {
					t.Fatalf("bad source %s leg %d", p.Kind, i)
				}
				if o.Platform == "POLYMARKET" {
					token := p.Legs[i].YesToken
					if !p.buyYesAt(i) {
						token = p.Legs[i].NoToken
					}
					if o.TokenID != token || token == "" {
						t.Fatalf("wrong token for %s leg %d", p.Kind, i)
					}
				}
			}
		}
	}
}

func TestCrossHandicapConfigWithoutDisplayName(t *testing.T) {
	oc := crossHandicapOutcome(12, "Home -0.5", "Away +0.5")
	oc.OutcomeName = nil
	h, ok := parseCrossHandicap(&oc)
	if !ok || h.yesTeam != "Home" || h.yesLine != -.5 || h.noTeam != "Away" || h.noLine != .5 {
		t.Fatalf("wrong config labels %+v", h)
	}
}
