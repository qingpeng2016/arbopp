package mysql

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/shopspring/decimal"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// Opt-in integration test. Only a disposable local Unix socket is used.
func TestClaimRepairsAndStrategyLockMySQL(t *testing.T) {
	sock := os.Getenv("ARBOPP_REPAIR_TEST_SOCKET")
	if sock == "" {
		t.Skip("requires disposable local repair_test database")
	}
	db, err := gorm.Open(mysql.Open("root@unix("+sock+")/repair_test?parseTime=true"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ddl, err := os.ReadFile("../../docs/sql/install_database_all.sql")
	check(err)
	for _, table := range []string{"orders", "config_strategy_threshold"} {
		start := "CREATE TABLE IF NOT EXISTS " + string(rune(96)) + table + string(rune(96)) + " ("
		_, tail, found := strings.Cut(string(ddl), start)
		if !found {
			t.Fatalf("missing %s schema", table)
		}
		body, _, _ := strings.Cut(tail, ";\n")
		check(db.Exec(start + body).Error)
	}
	ctx := t.Context()
	r := &ArbBinaryOrderImpl{db}
	mk := fmt.Sprintf("offline-%d", time.Now().UnixNano())
	kind := entity.StrategyTypeOneX2YesTriple
	source := []*entity.ArbBinaryOrder{}
	for i, platform := range []string{"POLYMARKET", "FB", "POLYMARKET"} {
		o := &entity.ArbBinaryOrder{StrategyType: kind, StrategyMode: "WS_TAKER", MapKey: mk, ArbOppNo: mk, SideNo: uint8(i + 1), OrderTrigger: "LOCAL", Platform: platform,
			TimeList: entity.WithRepairVersion("{}"), Action: "BUY", Side: "YES", TokenID: fmt.Sprint(i), Price: decimal.NewFromFloat(.25), Qty: decimal.NewFromInt(20), SentAt: time.Now(), Status: "NO_FILL"}
		if i == 1 {
			o.Status = "FILLED"
			o.TradeQty = o.Qty
			o.TradePrice = o.Price
			o.TradeAmount = decimal.NewFromInt(5)
		}
		if i == 2 {
			o.Status = "PARTIAL"
			o.TradeQty = decimal.NewFromInt(6)
			o.TradePrice = o.Price
			o.TradeAmount = decimal.NewFromFloat(1.5)
		}
		source = append(source, o)
	}
	check(r.BatchCreate(ctx, nil, source))
	fetched, err := r.ListRepairSources(ctx)
	check(err)
	count := 0
	for _, o := range fetched {
		if o.ArbOppNo == mk {
			count++
		}
	}
	if count != 3 {
		t.Fatalf("source selection returned %d legs", count)
	}
	assertLock := func(k string, want bool) {
		t.Helper()
		got, err := r.HasNonTerminalByStrategyKey(ctx, mk, k)
		check(err)
		if got != want {
			t.Fatalf("strategy %s locked=%v want %v", k, got, want)
		}
	}
	assertLock(kind, true)
	assertLock(entity.StrategyTypeBinaryYesNo, false)
	makeBatch := func() []*entity.ArbBinaryOrder {
		var batch []*entity.ArbBinaryOrder
		for _, o := range source {
			if o.Status == "FILLED" {
				continue
			}
			cp := *o
			cp.ID = 0
			cp.StrategyType = entity.StrategyTypeLegRepair
			cp.ArbOppNo = mk
			cp.ClientOrderID = entity.RepairOrderNo(o.ID)
			cp.TimeList = fmt.Sprintf(`{"source_arb_opp_no":"%s","source_order_id":%d,"repair_order_no":"%s"}`, mk, o.ID, entity.RepairOrderNo(o.ID))
			cp.Qty = cp.Qty.Sub(cp.TradeQty)
			cp.TradeQty = decimal.Zero
			cp.TradeAmount = decimal.Zero
			cp.TradePrice = decimal.Zero
			cp.Status = "PENDING"
			batch = append(batch, &cp)
		}
		return batch
	}
	stale := *source[2]
	stale.TradeQty = decimal.NewFromInt(3)
	claimed, err := r.ClaimRepairs(ctx, []*entity.ArbBinaryOrder{source[0], source[1], &stale}, makeBatch())
	check(err)
	if claimed {
		t.Fatal("stale fill claimed")
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := r.ClaimRepairs(ctx, source, makeBatch())
			if err != nil {
				t.Error(err)
			}
			if ok {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("winners=%d", winners.Load())
	}
	rows, err := r.ListRepairs(ctx, mk)
	check(err)
	if len(rows) != 2 {
		t.Fatalf("repair rows=%d", len(rows))
	}
	for _, o := range rows {
		assertLock(kind, true)
		check(r.UpdateFill(ctx, o.ID, o.Qty.InexactFloat64(), 0, .25, "FILLED", ""))
	}
	assertLock(kind, false)
	check(r.UpdateFill(ctx, rows[0].ID, 1, 0, .25, "PARTIAL", ""))
	assertLock(kind, true)
}
