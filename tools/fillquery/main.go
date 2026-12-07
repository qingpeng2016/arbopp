// fillquery: read-only window analysis for maker_arb fills (no secrets printed).
package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

func main() {
	since := "2026-12-07 03:38:49"
	if v := strings.TrimSpace(os.Getenv("SINCE")); v != "" {
		since = v
	}
	dsn := strings.TrimSpace(os.Getenv("MYSQL_DSN_54_170_28_253"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("MYSQL_DSN"))
	}
	if dsn == "" {
		fmt.Println("MYSQL_DSN required")
		os.Exit(1)
	}
	db, err := sql.Open("mysql", gormFixDSN(dsn))
	if err != nil {
		panic(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		panic(err)
	}

	fmt.Println("=== maker_arb_profit since", since, "UTC ===")
	rows, err := db.QueryContext(ctx, `
SELECT id, arb_opp_no, strategy_type, hedge_status, is_sim,
  min_profit_usdc, max_profit_usdc, matched_shares, cost_usdc, fee_usdc,
  sx_price, poly_price, map_key, filled_at, err_msg, limit_reason
FROM maker_arb_profit WHERE filled_at >= ? ORDER BY id`, since)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	var sumMin, sumMax float64
	var nFull, nPart, nFail int
	for rows.Next() {
		var id int64
		var opp, st, hs, mk, filled, errMsg, lim string
		var sim int
		var minP, maxP, match, cost, fee, sxP, polyP float64
		_ = rows.Scan(&id, &opp, &st, &hs, &sim, &minP, &maxP, &match, &cost, &fee, &sxP, &polyP, &mk, &filled, &errMsg, &lim)
		switch hs {
		case "FULL":
			nFull++
		case "PARTIAL":
			nPart++
		case "FAILED":
			nFail++
		}
		sumMin += minP
		sumMax += maxP
		fmt.Printf("id=%d %s %s %s sim=%d min=%.4f max=%.4f shares=%.2f cost=%.4f sx=%.4f poly=%.4f\n  mk=%s\n  at=%s lim=%s\n",
			id, opp, st, hs, sim, minP, maxP, match, cost, sxP, polyP, mk, filled, lim)
		if errMsg != "" {
			fmt.Printf("  err=%s\n", trim(errMsg, 120))
		}
	}
	fmt.Printf("\nTotals: rows=%d FULL=%d PARTIAL=%d FAILED=%d sum_min=%.4f sum_max=%.4f avg_min=%.4f\n",
		nFull+nPart+nFail, nFull, nPart, nFail, sumMin, sumMax, sumMin/float64(max(1, nFull+nPart+nFail)))

	fmt.Println("\n=== legs for FAILED/PARTIAL opps ===")
	r2, err := db.QueryContext(ctx, `
SELECT p.arb_opp_no, p.hedge_status, o.id, o.side_no, o.platform, o.status, o.price, o.trade_price, o.trade_qty, LEFT(o.err_msg,80)
FROM maker_arb_profit p
JOIN orders o ON o.arb_opp_no = p.arb_opp_no
WHERE p.filled_at >= ? AND p.hedge_status IN ('FAILED','PARTIAL')
ORDER BY p.id, o.side_no, o.id`, since)
	if err != nil {
		panic(err)
	}
	defer r2.Close()
	for r2.Next() {
		var opp, hs, plat, st, errm string
		var id, side int64
		var px, tpx, tqty float64
		_ = r2.Scan(&opp, &hs, &id, &side, &plat, &st, &px, &tpx, &tqty, &errm)
		fmt.Printf("%s [%s] leg id=%d #%d %s status=%s px=%.4f trade=%.4f x %.4f err=%s\n",
			opp, hs, id, side, plat, st, px, tpx, tqty, errm)
	}

	fmt.Println("\n=== fill timeline (per minute) ===")
	r3, err := db.QueryContext(ctx, `
SELECT DATE_FORMAT(filled_at,'%Y-%m-%d %H:%i'), COUNT(*), ROUND(SUM(min_profit_usdc),4)
FROM maker_arb_profit WHERE filled_at >= ? GROUP BY 1 ORDER BY 1`, since)
	if err != nil {
		panic(err)
	}
	defer r3.Close()
	for r3.Next() {
		var bucket string
		var cnt int
		var sm float64
		_ = r3.Scan(&bucket, &cnt, &sm)
		fmt.Printf("%s  n=%d  sum_min=%.4f\n", bucket, cnt, sm)
	}
}

func gormFixDSN(dsn string) string {
	if strings.Contains(dsn, "parseTime=false") {
		dsn = strings.ReplaceAll(dsn, "parseTime=false", "parseTime=true")
	} else if !strings.Contains(dsn, "parseTime=") {
		if strings.Contains(dsn, "?") {
			dsn += "&parseTime=true"
		} else {
			dsn += "?parseTime=true"
		}
	}
	return dsn
}

func trim(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}