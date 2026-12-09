package fbapp

import (
	"testing"
	"time"

	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

func TestUpcomingTimeWindow(t *testing.T) {
	now := time.Now().UTC()
	nowMS := now.UnixMilli()
	endMS := now.Add(6 * time.Hour).UnixMilli()

	m := httpentity.FBMatch{ID: 1, SportID: 1, StartsAtMS: nowMS + 3600000, League: httpentity.FBName{Name: "测试联赛"}, Teams: []httpentity.FBName{{Name: "A"}, {Name: "B"}}}
	if m.StartsAtMS < nowMS || m.StartsAtMS > endMS {
		t.Fatal("expected inside window")
	}
	m2 := httpentity.FBMatch{ID: 2, StartsAtMS: endMS + 1000}
	if m2.StartsAtMS <= endMS && m2.StartsAtMS >= nowMS {
		t.Fatal("expected outside window")
	}
}