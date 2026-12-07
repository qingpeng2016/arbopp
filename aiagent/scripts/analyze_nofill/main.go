// analyze_nofill: 区分「代码/配置挡板」与「盘口无交叉」——Maker 模拟成交需 SX 卖一 <= 我们的买价。
//
// Usage:
//   source aiagent/.env && go run ./aiagent/scripts/analyze_nofill/ -since "2026-12-06 15:03:32" -hours 12
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

func main() {
	sinceFlag := flag.String("since", "", "UTC start time 2006-01-02 15:04:05 (empty = now-hours)")
	hours := flag.Float64("hours", 12, "lookback hours if -since empty")
	liveMargin := flag.Float64("live_margin", 0.04, "live_target_margin")
	slip := flag.Float64("slip", 0.005, "slippage_buffer")
	polyFee := flag.Float64("poly_fee", 0.05, "poly taker fee coef fallback")
	sampleN := flag.Int("sample_map_keys", 15, "max map_keys to sample from recent WS")
	wsHours := flag.Float64("ws_hours", 3, "only scan WS rows in last N hours (faster)")
	flag.Parse()

	dsn := os.Getenv("MYSQL_DSN_54_170_28_253")
	if dsn == "" {
		dsn = os.Getenv("MYSQL_DSN")
	}
	if dsn == "" {
		fmt.Println("ERROR: MYSQL_DSN not set")
		os.Exit(1)
	}

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		panic(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		panic(err)
	}

	since := strings.TrimSpace(*sinceFlag)
	if since == "" {
		since = time.Now().UTC().Add(-time.Duration(*hours * float64(time.Hour))).Format("2006-01-02 15:04:05")
	}

	fmt.Println("=== maker_arb 无成交归因分析 ===")
	fmt.Printf("窗口起点(UTC): %s\n", since)
	fmt.Printf("假设参数: live_margin=%.3f slip=%.3f poly_fee_coef=%.2f\n", *liveMargin, *slip, *polyFee)

	// 1) 订单 / 盈亏事实
	var orderN, filledN int
	_ = db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(status='FILLED'),0)
FROM orders WHERE strategy_mode='MAKER_ARB' AND created_at >= ?`, since).Scan(&orderN, &filledN)
	var profitN, fullN, partN int
	var minP, maxP float64
	_ = db.QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(SUM(hedge_status='FULL'),0),
       COALESCE(SUM(hedge_status='PARTIAL'),0),
       COALESCE(MIN(min_profit_usdc),0),
       COALESCE(MAX(max_profit_usdc),0)
FROM maker_arb_profit WHERE filled_at >= ?`, since).Scan(&profitN, &fullN, &partN, &minP, &maxP)
	fmt.Printf("\n[事实] orders=%d (filled_legs=%d) | profit_rows=%d FULL=%d PARTIAL=%d min=$%.4f max=$%.4f\n",
		orderN, filledN, profitN, fullN, partN, minP, maxP)

	// 2) 最近有 WS 的 map_key（maker 监控池近似）
	wsSince := time.Now().UTC().Add(-time.Duration(*wsHours * float64(time.Hour))).Format("2006-01-02 15:04:05")
	rows, err := db.QueryContext(ctx, `
SELECT DISTINCT map_key FROM market_order_book_ws
WHERE map_key != '' AND created_at >= ? AND platform IN ('POLYMARKET','SXBET')
ORDER BY id DESC LIMIT ?`, wsSince, *sampleN)
	if err != nil {
		panic(err)
	}
	var mapKeys []string
	for rows.Next() {
		var mk string
		if rows.Scan(&mk) == nil && mk != "" {
			mapKeys = append(mapKeys, mk)
		}
	}
	rows.Close()
	if len(mapKeys) == 0 {
		fmt.Println("\n[盘口] 窗口内无 WS 落库，无法做交叉统计")
		return
	}
	fmt.Printf("\n[盘口] 抽样 %d 个 map_key 做 SX/Poly 卖一交叉统计…\n", len(mapKeys))

	type sideStat struct {
		snapshots int
		crossable int // SX卖一 <= 理论最高买价（若在挂则模拟可成交）
		posMargin int // 1 - sx_ask - poly_eff > live_margin（存在正毛利结构）
		sumGap    float64
	}
	stats := sideStat{}
	placeholders := strings.Repeat("?,", len(mapKeys))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(mapKeys)+1)
	args = append(args, since)
	for _, mk := range mapKeys {
		args = append(args, mk)
	}

	q := fmt.Sprintf(`
SELECT w.map_key, w.platform, w.token_id, w.order_book_asks, w.created_at
FROM market_order_book_ws w
INNER JOIN (
  SELECT map_key, platform, token_id, MAX(id) AS max_id
  FROM market_order_book_ws
  WHERE created_at >= ? AND map_key IN (%s) AND platform IN ('POLYMARKET','SXBET')
  GROUP BY map_key, platform, token_id
) t ON w.id = t.max_id`, placeholders)

	bookRows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		panic(err)
	}
	type book struct {
		ask float64
		at  time.Time
	}
	byMK := map[string]map[string]book{} // map_key -> platform+token -> book
	for bookRows.Next() {
		var mk, platform, token, asksJSON string
		var at time.Time
		if bookRows.Scan(&mk, &platform, &token, &asksJSON, &at) != nil {
			continue
		}
		ask := firstAsk(asksJSON)
		if ask <= 0 || ask >= 1 {
			continue
		}
		if byMK[mk] == nil {
			byMK[mk] = map[string]book{}
		}
		byMK[mk][platform+"|"+token] = book{ask: ask, at: at}
	}
	bookRows.Close()

	// 对每个 map_key：找 POLY 与 SX 同场二元边的最小 poly 对冲成本 vs sx 卖一（简化：各 token 最新卖一）
	for mk, books := range byMK {
		var polyAsks, sxAsks []float64
		for k, b := range books {
			if strings.HasPrefix(k, "POLYMARKET|") {
				polyAsks = append(polyAsks, b.ask)
			}
			if strings.HasPrefix(k, "SXBET|") {
				sxAsks = append(sxAsks, b.ask)
			}
		}
		if len(polyAsks) == 0 || len(sxAsks) == 0 {
			continue
		}
		// 保守：用 poly 最高卖一（对冲最贵腿）与 sx 最低卖一（最容易被扫一侧）
		polyWorst := maxF(polyAsks)
		sxBest := minF(sxAsks)
		polyEff := polyWorst + polyTakerFeePerShare(polyWorst, *polyFee) + *slip
		maxBid := 1 - polyEff - *liveMargin
		maxBid = floorTick(maxBid, 0.0025)
		if maxBid < 0.02 {
			continue
		}
		stats.snapshots++
		gap := sxBest - maxBid
		stats.sumGap += gap
		if 1-sxBest-polyEff > *liveMargin {
			stats.posMargin++
		}
		if sxBest <= maxBid+1e-9 {
			stats.crossable++
		}
		_ = mk
	}

	if stats.snapshots == 0 {
		fmt.Println("无完整 SX+Poly 成对最新卖一，跳过")
		return
	}
	avgGap := stats.sumGap / float64(stats.snapshots)
	fmt.Printf("[结构] 有成对盘口的 map_key=%d\n", stats.snapshots)
	fmt.Printf("  正毛利结构(简化): %d/%d (%.1f%%)\n", stats.posMargin, stats.snapshots, 100*float64(stats.posMargin)/float64(stats.snapshots))
	fmt.Printf("  若按目标价挂买，SX卖一已触及可模拟成交: %d/%d (%.1f%%)\n",
		stats.crossable, stats.snapshots, 100*float64(stats.crossable)/float64(stats.snapshots))
	fmt.Printf("  平均 SX卖一 − 理论最高买价 = %.4f (%.2f 点)；>0.03 则巡检会标「离卖一>3%%」\n", avgGap, avgGap*100)

	fmt.Println("\n[结论提示]")
	if profitN == 0 && orderN == 0 {
		fmt.Println("  · 窗口内 DB 无新成交：先查「在挂时间」是否被 delay/cooldown 吃掉，再看盘口交叉率。")
	}
	if stats.crossable == 0 && stats.posMargin > 0 {
		fmt.Println("  · 有正毛利结构但 SX 卖一从未碰到目标买价 → 属「挂单离卖一太远 / 等对手砸盘」，不是撮合代码坏了。")
	}
	if stats.posMargin == 0 {
		fmt.Println("  · 简化结构下多数盘口连目标毛利都难满足 → 属「市场价差不足」，降 margin 才有单。")
	}
	if stats.crossable > 0 {
		fmt.Println("  · 出现过可交叉快照却没成交 → 优先查当时是否在挂、是否冷静期/延迟挡板、或进程重启。")
	}
}

func firstAsk(raw string) float64 {
	var levels [][]float64
	if json.Unmarshal([]byte(raw), &levels) != nil {
		return 0
	}
	for _, lv := range levels {
		if len(lv) < 2 || lv[1] <= 0 {
			continue
		}
		p := lv[0]
		if p > 0 && p < 1 {
			return p
		}
	}
	return 0
}

func polyTakerFeePerShare(ask, coef float64) float64 {
	if coef <= 0 || ask <= 0 || ask >= 1 {
		return 0
	}
	return coef * ask * (1 - ask)
}

func floorTick(x, step float64) float64 {
	if step <= 0 {
		return x
	}
	return math.Floor(x/step) * step
}

func minF(a []float64) float64 {
	m := a[0]
	for _, v := range a[1:] {
		if v < m {
			m = v
		}
	}
	return m
}

func maxF(a []float64) float64 {
	m := a[0]
	for _, v := range a[1:] {
		if v > m {
			m = v
		}
	}
	return m
}