package onextwo

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/strategy/yesno"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/watchgroup"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
)

func TestGrabTripleSxbetPersistsWhenMapKeyLocked(t *testing.T) {
	t.Setenv("RUN_NODE", "ALL")
	synctest.Test(t, func(t *testing.T) {
		const poly, sx = appcommon.PlatformPolymarket, appcommon.PlatformSxbet
		const mapKey = "v1|英超|epl-ars-sun-2026-11-21"
		now := time.Now().UTC()
		start, mismatchedStart := "2026-11-21 16:00:00", "2026-11-21 17:00:00"
		books := book.NewStore()
		books.ApplySxbetBook("sx", nil, []book.Level{{Price: .2, Size: 80}}, now)
		books.ApplyPolyBook("a", nil, []book.Level{{Price: .3, Size: 80}}, .01, 1, now)
		books.ApplyPolyBook("b", nil, []book.Level{{Price: .4, Size: 80}}, .01, 1, now)
		repo := &captureOpportunityRepo{}
		w := &watchgroup.Watch{
			Ctx: t.Context(), MapKey: mapKey, Books: books,
			MarketsByRowID: map[uint]entity.Market{
				1: {EventStartTime: &mismatchedStart}, 2: {EventStartTime: &start},
			},
			Outcomes: []entity.MarketOutcome{
				{ID: 1, MarketRowID: 1, Platform: sx, OutcomeType: "moneyline", PlatformMarketOutcomeID: "sx"},
				{ID: 2, MarketRowID: 2, Platform: poly, OutcomeType: "moneyline", YesTokenID: "a"},
				{ID: 3, MarketRowID: 2, Platform: poly, OutcomeType: "moneyline", YesTokenID: "b"},
			},
			Ops: watchgroup.Ops{
				StrategyParams:       func() (float64, float64, float64) { return .94, 1.2, 1.2 },
				OneX2Limits:          func() (float64, float64) { return .94, 1.9 },
				CanTrade:             func(string) bool { return true },
				TryAcquireMapKeyFire: func(string) bool { return false },
				OppRepo:              func() repository.ArbBinaryOpportunityRepo { return repo },
				SendOnOutcome: func(int, bool, float64, float64, uint8) (watchgroup.SendResult, error) {
					t.Error("called send with a busy map_key lock")
					return watchgroup.SendResult{}, nil
				},
			},
		}
		r := Entry(w)
		for index, outcome := range []string{"draw", "arsenal", "sunderland"} {
			group := yesno.NewOutcomeGroup()
			group.Add(w.Outcomes[index].Platform, index)
			r.outcomeGroups[mapKey+"|"+outcome] = group
		}
		if picks := r.allTriplePicks(r.limits()); len(picks) != 0 {
			t.Fatal("found a candidate with different fixture start times")
		}
		w.MarketsByRowID[1] = entity.Market{EventStartTime: &start}
		r.OnBookUpdate(1, sx, now)
		synctest.Wait()
		if len(repo.rows) != 1 {
			t.Fatalf("opportunity rows = %d, want 1", len(repo.rows))
		}
		row := repo.rows[0]
		if row.OppKind != OppKindYesTriple || row.Leg1Platform == nil || *row.Leg1Platform != sx ||
			row.ExtData == nil || !strings.Contains(*row.ExtData, `"skip_order_reason":"map_key_lock_unavailable"`) {
			t.Fatalf("unexpected opportunity: %+v", row)
		}
	})
}
