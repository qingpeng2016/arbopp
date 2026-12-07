// Command inspect: arbopp 全系统巡检、数据分析、问题自动定级与 Lark 群汇报引擎。
//
// 用法：
//
//	# 完整巡检 + 输出 JSON/MD 报告 + 发送 Lark 群卡片
//	go run ./aiagent/scripts/inspect -ip 54.170.28.253 -interval 300 -round 1 \
//	    -host-json aiagent/state/host_54.170.28.253.json \
//	    -report-json aiagent/state/latest_report_54.170.28.253.json \
//	    -report-md aiagent/state/latest_report_54.170.28.253.md -send-lark
//
//	# 发送闭环阶段通知（分析/修复/推送/部署）到同一个 Lark 群
//	go run ./aiagent/scripts/inspect -ip 54.170.28.253 -notify-stage "代码修复并已部署" \
//	    -notify-level SUCCESS -notify-body "修复 xxx，go test -race 通过，已部署至 54.170.28.253"
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// RemoteHostBundle 由 collect_remote.sh 通过只读 SSH 采集的远端主机、进程、日志与全内存快照。
type RemoteHostBundle struct {
	IP                  string                 `json:"ip"`
	SSHOK               bool                   `json:"ssh_ok"`
	SSHError            string                 `json:"ssh_error,omitempty"`
	CollectedAt         string                 `json:"collected_at"`
	Hostname            string                 `json:"hostname"`
	GitBranch           string                 `json:"git_branch"`
	GitCommit           string                 `json:"git_commit"`
	Uptime              string                 `json:"uptime"`
	LoadAvg             string                 `json:"load_avg"`
	MemSummary          string                 `json:"mem_summary"`
	DiskSummary         string                 `json:"disk_summary"`
	DiskUsedPct         int                    `json:"disk_used_pct"`
	BotPIDFile          string                 `json:"bot_pid_file"`
	BotPIDAlive         bool                   `json:"bot_pid_alive"`
	APIPIDFile          string                 `json:"api_pid_file"`
	APIPIDAlive         bool                   `json:"api_pid_alive"`
	Processes           []RemoteProc           `json:"processes"`
	LogErrorCount       int                    `json:"log_error_count"`
	LogPanicCount       int                    `json:"log_panic_count"`
	LogReconnectCount   int                    `json:"log_reconnect_count"`
	LogRecentErrors     []string               `json:"log_recent_errors"`
	SnapshotExists      bool                   `json:"snapshot_exists"`
	SnapshotAgeSec      int64                  `json:"snapshot_age_sec"`
	RuntimeSnapshotRaw  json.RawMessage        `json:"runtime_snapshot,omitempty"`
	RuntimeSnapshot     *ParsedRuntimeSnapshot `json:"-"`
}

type RemoteProc struct {
	PID     string `json:"pid"`
	CPU     string `json:"cpu"`
	Mem     string `json:"mem"`
	Elapsed string `json:"elapsed"`
	Role    string `json:"role"`
	Cmd     string `json:"cmd"`
}

// ParsedRuntimeSnapshot 与 maker_arb/runtime_snapshot.go 结构对齐的只读解析视图。
type ParsedRuntimeSnapshot struct {
	GeneratedAt  string `json:"generated_at"`
	HealthChecks []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	} `json:"health_checks"`
	Summary struct {
		Mode                 string  `json:"mode"`
		PairsCount           int     `json:"pairs_count"`
		MapKeysCount         int     `json:"map_keys_count"`
		LivePairsCount       int     `json:"live_pairs_count"`
		TotalSlots           int     `json:"total_slots"`
		ActiveQuotes         int     `json:"active_quotes"`
		ActivePre            int     `json:"active_pre"`
		ActiveLive           int     `json:"active_live"`
		ClampedQuotes        int     `json:"clamped_quotes"`
		MultiLevelQuotes     int     `json:"multi_level_quotes"`
		RealOrderCount       int64   `json:"real_order_count"`
		SimOrderCount        int64   `json:"sim_order_count"`
		TotalExposureUSDC    float64 `json:"total_exposure_usdc"`
		ConsecutiveHedgeFail int     `json:"consecutive_hedge_fail"`
		GlobalTripped        bool    `json:"global_tripped"`
		GlobalTripReason     string  `json:"global_trip_reason"`
		HaltedTokensCount    int     `json:"halted_tokens_count"`
		CooldownMarketsCount int     `json:"cooldown_markets_count"`
		OrdersWritten        int64   `json:"orders_written"`
		OrdersDropped        int64   `json:"orders_dropped"`
		Config               struct {
			Enabled             bool `json:"enabled"`
			SimOrdersEnabled    bool `json:"sim_orders_enabled"`
			DynamicSizing       bool `json:"dynamic_sizing"`
			EnableHalfHandicap  bool `json:"enable_half_handicap"`
			EnableHalfTotal     bool `json:"enable_half_total"`
			EnableCrossMarket   bool `json:"enable_cross_market"`
			LiveMaxPolyDelaySec int  `json:"live_max_poly_delay_sec"`
		} `json:"config"`
	} `json:"summary"`
	WS struct {
		PolyTokensSubscribed int `json:"poly_tokens_subscribed"`
		SXMarketsSubscribed  int `json:"sx_markets_subscribed"`
		PolyWS               struct {
			Healthy     bool  `json:"healthy"`
			RxCount     int64 `json:"rx_count"`
			LastRxAgeMs int64 `json:"last_rx_age_ms"`
		} `json:"poly_ws"`
		SXPublicWS struct {
			Healthy     bool  `json:"healthy"`
			RxCount     int64 `json:"rx_count"`
			LastRxAgeMs int64 `json:"last_rx_age_ms"`
		} `json:"sx_public_ws"`
		SXPrivateWant bool `json:"sx_private_want"`
		SXPrivateWS   struct {
			Healthy     bool  `json:"healthy"`
			RxCount     int64 `json:"rx_count"`
			LastRxAgeMs int64 `json:"last_rx_age_ms"`
		} `json:"sx_private_ws"`
	} `json:"ws"`
	FeeCache struct {
		MonitoredTokens int `json:"monitored_tokens"`
		CachedTokens    int `json:"cached_tokens"`
		ZeroFeeTokens   int `json:"zero_fee_tokens"`
		PaidFeeTokens   int `json:"paid_fee_tokens"`
		FallbackTokens  int `json:"fallback_tokens"`
	} `json:"fee_cache"`
	Ledger struct {
		Enabled             bool    `json:"enabled"`
		RestingSX           float64 `json:"resting_sx"`
		ActiveQuoteStakeSum float64 `json:"active_quote_stake_sum"`
		RestingVsActiveDiff float64 `json:"resting_vs_active_diff"`
		PendingHedgeSX      float64 `json:"pending_hedge_sx"`
		NormalFreeSXUSDC    float64 `json:"normal_free_sx_usdc"`
		NormalFreePolyUSDC  float64 `json:"normal_free_poly_usdc"`
	} `json:"ledger"`
	StrategyMatrix []struct {
		StrategyType        string `json:"strategy_type"`
		MonitoredPairs      int    `json:"monitored_pairs"`
		RouteSlotsAvailable int    `json:"route_slots_available"`
		ActiveQuotes        int    `json:"active_quotes"`
		ActivePre           int    `json:"active_pre"`
		ActiveLive          int    `json:"active_live"`
	} `json:"strategy_matrix"`
	UnquotedReasons     map[string]int `json:"unquoted_reasons"`
	QuoteCompetitiveness *struct {
		WithSXAsk     int     `json:"with_sx_ask"`
		SXAskUnknown  int     `json:"sx_ask_unknown"`
		GapLE1Pct     int     `json:"gap_le_1pct"`
		Gap1To3Pct    int     `json:"gap_1_to_3pct"`
		GapGT3Pct     int     `json:"gap_gt_3pct"`
		MinGap        float64 `json:"min_gap"`
		MedianGap     float64 `json:"median_gap"`
		MaxGap        float64 `json:"max_gap"`
		AvgROI        float64 `json:"avg_roi"`
		NearestQuotes []struct {
			MapKey   string  `json:"map_key"`
			Outcome  string  `json:"outcome"`
			Side     string  `json:"side"`
			Strategy string  `json:"strategy"`
			Price    float64 `json:"price"`
			SXAsk    float64 `json:"sx_ask"`
			Gap      float64 `json:"gap"`
			ROI      float64 `json:"roi"`
		} `json:"nearest_quotes"`
	} `json:"quote_competitiveness,omitempty"`
}

type ScheduleTaskView struct {
	Module          string  `json:"module"`
	TaskName        string  `json:"task_name"`
	IntervalSeconds float64 `json:"interval_seconds"`
	IsEnabled       bool    `json:"is_enabled"`
	StrategyEnabled bool    `json:"strategy_enabled"`
	LastLiveTime    string  `json:"last_live_time"`
	AgeSec          int64   `json:"age_sec"`
	Stale           bool    `json:"stale"`
}

type OrderStatRow struct {
	StrategyMode string `json:"strategy_mode"`
	StrategyType string `json:"strategy_type"`
	Status       string `json:"status"`
	Rows         int    `json:"rows"`
	Opps         int    `json:"opps"`
	SimRows      int    `json:"sim_rows"`
}

type ProfitSummary struct {
	Count24h      int     `json:"count_24h"`
	Full24h       int     `json:"full_24h"`
	Partial24h    int     `json:"partial_24h"`
	Failed24h     int     `json:"failed_24h"`
	MinProfit24h  float64 `json:"min_profit_24h"`
	MaxProfit24h  float64 `json:"max_profit_24h"`
	TotalCountAll int     `json:"total_count_all"`
	MinProfitAll  float64 `json:"min_profit_all"`
	ByStrategy    []struct {
		StrategyMode string  `json:"strategy_mode"`
		StrategyType string  `json:"strategy_type"`
		Count        int     `json:"count"`
		MinProfit    float64 `json:"min_profit"`
		MaxProfit    float64 `json:"max_profit"`
	} `json:"by_strategy"`
}

type DBInspection struct {
	Connected       bool               `json:"connected"`
	Error           string             `json:"error,omitempty"`
	DBNow           string             `json:"db_now"`
	ScheduleTasks   []ScheduleTaskView `json:"schedule_tasks"`
	ActiveConfigs   map[string]string  `json:"active_configs"`
	MaxOrderID      int64              `json:"max_order_id"`
	NewOpps         []string           `json:"new_opps"`
	OrderStats24h   []OrderStatRow     `json:"order_stats_24h"`
	Unhedged24h     int                `json:"unhedged_24h"`
	Profit          ProfitSummary      `json:"profit"`
	WSRows10m       int                `json:"ws_rows_10m"`
	WSRows30m       int                `json:"ws_rows_30m"`
	WSLastCreated   string             `json:"ws_last_created"`
	WSAgeSec        int64              `json:"ws_age_sec"`
	MarketsUpdated1h int               `json:"markets_updated_1h"`
	FootballPipeline *FootballPipelineAuditView `json:"football_pipeline,omitempty"`
}

type Finding struct {
	Severity  string `json:"severity"` // P0 / P1 / P2
	Component string `json:"component"`
	Message   string `json:"message"`
	Action    string `json:"action"`
}

type NoFillAnalysis struct {
	Triggered     bool     `json:"triggered"`
	Verdict       string   `json:"verdict"` // 合理 / 需关注(瓶颈) / 疑似异常
	Summary       string   `json:"summary"`
	Reasons       []string `json:"reasons"`
	NearestDetail []string `json:"nearest_detail,omitempty"`
}

type FullInspectionReport struct {
	IP               string            `json:"ip"`
	Round            int               `json:"round"`
	IntervalSec      int               `json:"interval_sec"`
	AlertIntervalSec int               `json:"alert_interval_sec"`
	NextIntervalSec  int               `json:"next_interval_sec"`
	SinceUTC         string            `json:"since_utc"`
	InspectedAt      string            `json:"inspected_at"`
	OverallSeverity  string            `json:"overall_severity"` // OK / P2 / P1 / P0
	NeedsAgentWake   bool              `json:"needs_agent_wake"`
	WakeReasons      []string          `json:"wake_reasons"`
	Findings         []Finding         `json:"findings"`
	NoFillAnalysis   *NoFillAnalysis   `json:"no_fill_analysis,omitempty"`
	Host             *RemoteHostBundle `json:"host,omitempty"`
	DB               *DBInspection     `json:"db,omitempty"`
}

func main() {
	var (
		ip               = flag.String("ip", "", "Target server IP to inspect")
		round            = flag.Int("round", 1, "Inspection round number")
		intervalSec      = flag.Int("interval", 300, "Normal inspection interval in seconds")
		alertIntervalSec = flag.Int("alert-interval", 60, "Fast re-check interval in seconds when issue detected")
		sinceRaw         = flag.String("since", "", "Analysis start time (UTC 'YYYY-MM-DD HH:MM:SS', RFC3339, or 'now'; empty=last 24h)")
		hostJSON         = flag.String("host-json", "", "Path to remote host JSON collected by collect_remote.sh")
		lastOrderID = flag.Int64("last-order-id", 0, "Previous max orders.id for detecting new opps")
		reportJSON  = flag.String("report-json", "", "Output path for full JSON report")
		reportMD    = flag.String("report-md", "", "Output path for compact Markdown report")
		sendLark    = flag.Bool("send-lark", false, "Send Lark card to LARK_WEBHOOK_URL")

		notifyStage = flag.String("notify-stage", "", "Standalone Lark stage notification title")
		notifyLevel = flag.String("notify-level", "INFO", "Stage notification level: INFO|SUCCESS|WARN|ERROR")
		notifyBody  = flag.String("notify-body", "", "Stage notification markdown body (or @filepath)")
	)
	flag.Parse()

	webhookURL := strings.TrimSpace(os.Getenv("LARK_WEBHOOK_URL"))

	// 独立阶段通知模式（供 Agent 在排查/修改/推送/部署各阶段主动汇报到 Lark 群）
	if strings.TrimSpace(*notifyStage) != "" {
		body := *notifyBody
		if strings.HasPrefix(body, "@") {
			raw, err := os.ReadFile(strings.TrimPrefix(body, "@"))
			if err == nil {
				body = string(raw)
			}
		} else {
			body = strings.ReplaceAll(body, `\n`, "\n")
		}
		title := strings.TrimSpace(*notifyStage)
		if *ip != "" && !strings.Contains(title, *ip) {
			title = fmt.Sprintf("[%s] %s", *ip, title)
		}
		if err := sendLarkCard(webhookURL, title, levelToTemplate(*notifyLevel), sanitizeText(body)); err != nil {
			fmt.Fprintf(os.Stderr, "lark_notify_err: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("LARK_STAGE_SENT=OK")
		return
	}

	targetIP := strings.TrimSpace(*ip)
	if targetIP == "" {
		fmt.Fprintln(os.Stderr, "error: -ip is required")
		os.Exit(2)
	}

	now := time.Now().UTC()
	sinceTime, sinceStr := resolveSinceTime(*sinceRaw, now)
	alertIv := *alertIntervalSec
	if alertIv <= 0 {
		alertIv = *intervalSec
	}
	report := &FullInspectionReport{
		IP:               targetIP,
		Round:            *round,
		IntervalSec:      *intervalSec,
		AlertIntervalSec: alertIv,
		NextIntervalSec:  *intervalSec,
		SinceUTC:         sinceStr,
		InspectedAt:      now.Format(time.RFC3339),
		OverallSeverity:  "OK",
		WakeReasons:      []string{},
	}

	// 1. 解析远端主机与进程、快照
	if strings.TrimSpace(*hostJSON) != "" {
		if raw, err := os.ReadFile(*hostJSON); err == nil {
			var hb RemoteHostBundle
			if jerr := json.Unmarshal(raw, &hb); jerr == nil {
				if len(hb.RuntimeSnapshotRaw) > 2 && string(hb.RuntimeSnapshotRaw) != "null" {
					var rs ParsedRuntimeSnapshot
					if rerr := json.Unmarshal(hb.RuntimeSnapshotRaw, &rs); rerr == nil {
						hb.RuntimeSnapshot = &rs
					}
				}
				report.Host = &hb
			} else {
				report.Findings = append(report.Findings, Finding{
					Severity:  "P1",
					Component: "remote_collector",
					Message:   fmt.Sprintf("远端采集 JSON 解析失败: %v", jerr),
					Action:    "检查 collect_remote.sh 输出",
				})
			}
		}
	}

	// 2. 全库巡检（支持按 IP 自动选择专属 DSN，回退 MYSQL_DSN；所有订单/盈亏/数据严格从 sinceTime 起统计）
	dsn := resolveDSNForIP(targetIP)
	report.DB = inspectDB(dsn, *lastOrderID, sinceTime, sinceStr, now)

	// 3. 综合诊断定级（P0 / P1 / P2 / OK）、无成交合理性分析与下次巡检间隔判定
	diagnose(report)
	analyzeNoFill(report)
	if report.NeedsAgentWake || report.OverallSeverity != "OK" {
		report.NextIntervalSec = report.AlertIntervalSec
	} else {
		report.NextIntervalSec = report.IntervalSec
	}

	// 4. 写出 JSON & Markdown 报告
	if *reportJSON != "" {
		writeFileAtomic(*reportJSON, mustMarshalIndent(report))
	}
	md := renderMarkdownReport(report)
	if *reportMD != "" {
		writeFileAtomic(*reportMD, []byte(md))
	}

	// 5. 发送全流程 Lark 卡片
	if *sendLark {
		if webhookURL == "" {
			fmt.Fprintln(os.Stderr, "warn: -send-lark set but LARK_WEBHOOK_URL is empty")
		} else {
			title := fmt.Sprintf("【%s】arbopp 全流程巡检 #%d | %s", report.IP, report.Round, severityBadge(report.OverallSeverity))
			cardBody := renderLarkMarkdown(report)
			if err := sendLarkCard(webhookURL, title, severityToTemplate(report.OverallSeverity), cardBody); err != nil {
				fmt.Fprintf(os.Stderr, "lark_send_err: %v\n", err)
			} else {
				fmt.Println("LARK_SENT=OK")
			}
		}
	}

	// 6. 输出机器可读结果行供 run_agent.sh 使用
	fmt.Printf("OVERALL_SEVERITY=%s\n", report.OverallSeverity)
	fmt.Printf("NEEDS_WAKE=%v\n", report.NeedsAgentWake)
	if report.DB != nil {
		fmt.Printf("MAX_ORDER_ID=%d\n", report.DB.MaxOrderID)
		oppsJSON, _ := json.Marshal(report.DB.NewOpps)
		fmt.Printf("NEW_OPPS=%s\n", string(oppsJSON))
	} else {
		fmt.Println("MAX_ORDER_ID=0")
		fmt.Println("NEW_OPPS=[]")
	}
	reasonsJSON, _ := json.Marshal(report.WakeReasons)
	fmt.Printf("WAKE_REASONS=%s\n", string(reasonsJSON))
}

func resolveDSNForIP(ip string) string {
	key := "MYSQL_DSN_" + strings.ReplaceAll(strings.TrimSpace(ip), ".", "_")
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("MYSQL_DSN"))
}

func resolveSinceTime(raw string, now time.Time) (time.Time, string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		t := now.UTC().Add(-24 * time.Hour)
		return t, t.Format("2006-01-02 15:04:05")
	}
	if strings.EqualFold(s, "now") {
		t := now.UTC()
		return t, t.Format("2006-01-02 15:04:05")
	}
	// 支持相对时间如 -30m / -2h / 30m
	if d, err := time.ParseDuration(s); err == nil {
		if d > 0 {
			d = -d
		}
		t := now.UTC().Add(d)
		return t, t.Format("2006-01-02 15:04:05")
	}
	if t, ok := parseFlexibleTime(s); ok {
		u := t.UTC()
		return u, u.Format("2006-01-02 15:04:05")
	}
	t := now.UTC().Add(-24 * time.Hour)
	return t, t.Format("2006-01-02 15:04:05")
}

func inspectDB(dsn string, lastOrderID int64, sinceTime time.Time, sinceStr string, now time.Time) *DBInspection {
	res := &DBInspection{
		ActiveConfigs: make(map[string]string),
		NewOpps:       []string{},
		WSAgeSec:      -1,
	}
	if dsn == "" {
		res.Error = "MYSQL_DSN 未配置"
		return res
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		res.Error = "db open failed"
		return res
	}
	defer db.Close()
	db.SetConnMaxLifetime(30 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var pingErr error
	for attempt := 0; attempt < 2; attempt++ {
		if pingErr = db.PingContext(ctx); pingErr == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if pingErr != nil {
		res.Error = "db ping failed: " + sanitizeText(pingErr.Error())
		return res
	}
	res.Connected = true

	var dbNowStr string
	if err := db.QueryRowContext(ctx, `SELECT NOW()`).Scan(&dbNowStr); err == nil {
		res.DBNow = dbNowStr
	}
	dbNow := now
	if parsed, perr := time.Parse("2006-01-02 15:04:05", dbNowStr); perr == nil {
		dbNow = parsed
	}

	// 1. bot_schedule_config 全系统脚本调度表
	if rows, err := db.QueryContext(ctx, `
SELECT module, task_name, interval_seconds, is_enabled, COALESCE(is_strategy_enabled,1), COALESCE(last_live_time,'')
FROM bot_schedule_config ORDER BY is_enabled DESC, task_name`); err == nil {
		for rows.Next() {
			var mod, name, last string
			var iv float64
			var en, stEn int
			if err := rows.Scan(&mod, &name, &iv, &en, &stEn, &last); err == nil {
				v := ScheduleTaskView{
					Module:          mod,
					TaskName:        name,
					IntervalSeconds: iv,
					IsEnabled:       en != 0,
					StrategyEnabled: stEn != 0,
					LastLiveTime:    last,
					AgeSec:          -1,
				}
				if t, ok := parseFlexibleTime(last); ok {
					age := int64(dbNow.Sub(t).Seconds())
					if age < 0 {
						age = 0
					}
					v.AgeSec = age
					staleLimit := int64(math.Max(iv*6, 600))
					if v.IsEnabled && v.StrategyEnabled && age > staleLimit {
						v.Stale = true
					}
				}
				res.ScheduleTasks = append(res.ScheduleTasks, v)
			}
		}
		rows.Close()
	}

	// 2. config_strategy_marker 关键配置
	if rows, err := db.QueryContext(ctx, `
SELECT config_key, config_value FROM config_strategy_marker WHERE status = 1 ORDER BY id`); err == nil {
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err == nil {
				res.ActiveConfigs[k] = v
			}
		}
		rows.Close()
	}

	// 3. orders 最大 ID + 新成交 opp 检测（严格限定 created_at >= sinceStr）
	var maxID sql.NullInt64
	_ = db.QueryRowContext(ctx, `SELECT MAX(id) FROM orders`).Scan(&maxID)
	if maxID.Valid {
		res.MaxOrderID = maxID.Int64
	}
	if res.MaxOrderID > lastOrderID {
		if rows, err := db.QueryContext(ctx, `
SELECT DISTINCT arb_opp_no FROM orders WHERE id > ? AND created_at >= ? AND arb_opp_no != '' ORDER BY id ASC LIMIT 50`, lastOrderID, sinceStr); err == nil {
			for rows.Next() {
				var opp string
				if err := rows.Scan(&opp); err == nil && opp != "" {
					res.NewOpps = append(res.NewOpps, opp)
				}
			}
			rows.Close()
		}
	}

	// 4. orders 窗口聚合（严格 created_at >= sinceStr，按 strategy_mode × strategy_type × status）
	if rows, err := db.QueryContext(ctx, `
SELECT COALESCE(strategy_mode,''), COALESCE(strategy_type,''), status, COUNT(*), COUNT(DISTINCT arb_opp_no), SUM(is_sim)
FROM orders WHERE created_at >= ?
GROUP BY strategy_mode, strategy_type, status ORDER BY COUNT(*) DESC`, sinceStr); err == nil {
		for rows.Next() {
			var r OrderStatRow
			if err := rows.Scan(&r.StrategyMode, &r.StrategyType, &r.Status, &r.Rows, &r.Opps, &r.SimRows); err == nil {
				res.OrderStats24h = append(res.OrderStats24h, r)
				if r.Status == "NO_FILL" || r.Status == "PARTIAL" || r.Status == "FAILED" {
					res.Unhedged24h += r.Rows
				}
			}
		}
		rows.Close()
	}

	// 5. maker_arb_profit 窗口盈亏（严格 filled_at >= sinceStr）与历史累计参照
	_ = db.QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(SUM(CASE WHEN hedge_status='FULL' THEN 1 ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN hedge_status='PARTIAL' THEN 1 ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN hedge_status IN ('FAILED','UNHEDGED') THEN 1 ELSE 0 END),0),
       COALESCE(SUM(min_profit_usdc),0),
       COALESCE(SUM(max_profit_usdc),0)
FROM maker_arb_profit WHERE filled_at >= ?`, sinceStr).Scan(
		&res.Profit.Count24h, &res.Profit.Full24h, &res.Profit.Partial24h, &res.Profit.Failed24h,
		&res.Profit.MinProfit24h, &res.Profit.MaxProfit24h,
	)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(min_profit_usdc),0) FROM maker_arb_profit`).Scan(
		&res.Profit.TotalCountAll, &res.Profit.MinProfitAll,
	)
	if rows, err := db.QueryContext(ctx, `
SELECT COALESCE(strategy_mode,'MAKER_ARB'), COALESCE(strategy_type,''), COUNT(*),
       COALESCE(SUM(min_profit_usdc),0), COALESCE(SUM(max_profit_usdc),0)
FROM maker_arb_profit WHERE filled_at >= ?
GROUP BY strategy_mode, strategy_type ORDER BY COUNT(*) DESC`, sinceStr); err == nil {
		for rows.Next() {
			var s struct {
				StrategyMode string  `json:"strategy_mode"`
				StrategyType string  `json:"strategy_type"`
				Count        int     `json:"count"`
				MinProfit    float64 `json:"min_profit"`
				MaxProfit    float64 `json:"max_profit"`
			}
			if err := rows.Scan(&s.StrategyMode, &s.StrategyType, &s.Count, &s.MinProfit, &s.MaxProfit); err == nil {
				res.Profit.ByStrategy = append(res.Profit.ByStrategy, s)
			}
		}
		rows.Close()
	}

	// 6. market_order_book_ws 写入活跃度（ORDER BY id DESC LIMIT 1 走主键 1ms 返回）
	var wsLast sql.NullString
	_ = db.QueryRowContext(ctx, `SELECT created_at FROM market_order_book_ws ORDER BY id DESC LIMIT 1`).Scan(&wsLast)
	if wsLast.Valid {
		res.WSLastCreated = wsLast.String
		if t, ok := parseFlexibleTime(wsLast.String); ok {
			age := int64(dbNow.Sub(t).Seconds())
			if age < 0 {
				age = 0
			}
			res.WSAgeSec = age
		}
	}
	wsWindowStart := dbNow.Add(-10 * time.Minute)
	if sinceTime.After(wsWindowStart) {
		wsWindowStart = sinceTime
	}
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM market_order_book_ws WHERE created_at >= ?`, wsWindowStart.Format("2006-01-02 15:04:05")).Scan(&res.WSRows10m)

	// 7. market 表窗口内刷新数（核对 marketSync）
	mktWindowStart := dbNow.Add(-1 * time.Hour)
	if sinceTime.After(mktWindowStart) {
		mktWindowStart = sinceTime
	}
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM market WHERE updated_at >= ?`, mktWindowStart.Format("2006-01-02 15:04:05")).Scan(&res.MarketsUpdated1h)

	res.FootballPipeline = inspectFootballPipeline(dsn, now)

	return res
}

func diagnose(r *FullInspectionReport) {
	add := func(sev, comp, msg, act string) {
		r.Findings = append(r.Findings, Finding{Severity: sev, Component: comp, Message: msg, Action: act})
		if severityRank(sev) > severityRank(r.OverallSeverity) {
			r.OverallSeverity = sev
		}
		if sev == "P0" || sev == "P1" {
			r.NeedsAgentWake = true
			r.WakeReasons = append(r.WakeReasons, fmt.Sprintf("%s:%s:%s", sev, comp, msg))
		}
	}

	// A. 远端主机与进程检查
	if r.Host == nil {
		add("P1", "ssh_collector", "未收到远端主机采集数据", "检查 collect_remote.sh 与 SSH 密钥")
	} else if !r.Host.SSHOK {
		add("P0", "ssh", fmt.Sprintf("SSH 连接目标机 %s 失败: %s", r.IP, r.Host.SSHError), "检查服务器网络与 SSH 密钥")
	} else {
		if !r.Host.BotPIDAlive {
			add("P0", "arbopp_bot", "核心进程 arbopp-bot 未存活", "检查 logs/arbopp-bot-nohup.log 定位崩溃原因并修复/重启")
		}
		if r.Host.DiskUsedPct >= 90 {
			add("P0", "disk", fmt.Sprintf("服务器磁盘使用率过高: %d%% (%s)", r.Host.DiskUsedPct, r.Host.DiskSummary), "清理旧日志防止写盘失败")
		} else if r.Host.DiskUsedPct >= 80 {
			add("P2", "disk", fmt.Sprintf("服务器磁盘使用率偏高: %d%%", r.Host.DiskUsedPct), "留意日志轮转")
		}
		if r.Host.LogPanicCount > 0 {
			add("P0", "bot_log", fmt.Sprintf("最近日志出现 %d 次 panic/fatal", r.Host.LogPanicCount), "立即排查堆栈并修复代码")
		} else if r.Host.LogErrorCount >= 20 {
			add("P1", "bot_log", fmt.Sprintf("最近 500 行日志出现 %d 条 ERROR", r.Host.LogErrorCount), "排查高频报错根因")
		}

		// 检查全内存快照 maker_arb_runtime_snapshot.json
		if !r.Host.SnapshotExists {
			add("P2", "runtime_snapshot", "远端尚无 maker_arb_runtime_snapshot.json（可能尚未部署新版代码）", "部署新版 v3 后自动启用每 10s 全内存体检")
		} else if r.Host.SnapshotAgeSec > 120 {
			add("P1", "runtime_snapshot", fmt.Sprintf("全内存快照已 %ds 未更新（可能进程卡死）", r.Host.SnapshotAgeSec), "检查 goroutine/主循环是否阻塞")
		} else if rs := r.Host.RuntimeSnapshot; rs != nil {
			for _, hc := range rs.HealthChecks {
				switch hc.Status {
				case "FAIL":
					add("P0", "snapshot."+hc.Name, hc.Detail, "立即定位内存状态异常并修复")
				case "WARN":
					// 区分严重度：arb_math_safety / ledger_conservation / ws_streams 算 P1，其余 P2
					sev := "P2"
					if hc.Name == "arb_math_safety" || hc.Name == "ledger_conservation" || hc.Name == "ws_streams" {
						sev = "P1"
					}
					add(sev, "snapshot."+hc.Name, hc.Detail, "核对参数/盘口/代码逻辑")
				}
			}
			if rs.Summary.GlobalTripped {
				add("P0", "maker_arb_trip", "全局熔断已触发: "+rs.Summary.GlobalTripReason, "审计连续对冲失败订单并修复")
			}
			if rs.Summary.OrdersDropped > 0 {
				add("P1", "async_recorder", fmt.Sprintf("异步订单落库通道丢单 %d 条", rs.Summary.OrdersDropped), "排查 DB 写入慢或扩大队列")
			}
		}
	}

	// B. 数据库与全系统脚本健康检查
	if r.DB == nil || !r.DB.Connected {
		msg := "数据库连接失败"
		if r.DB != nil && r.DB.Error != "" {
			msg += ": " + r.DB.Error
		}
		add("P0", "mysql", msg, "检查 aiagent/.env 中 MYSQL_DSN 与 DB 服务")
	} else {
		for _, t := range r.DB.ScheduleTasks {
			if t.Stale {
				add("P1", "schedule."+t.TaskName,
					fmt.Sprintf("已启用脚本 %s 已 %ds 未活跃（配置间隔 %.0fs，上次 %s）", t.TaskName, t.AgeSec, t.IntervalSeconds, t.LastLiveTime),
					"检查该脚本 goroutine 或异常退出日志")
			}
		}
		if r.DB.WSAgeSec > 300 {
			add("P1", "ws_book_flush", fmt.Sprintf("market_order_book_ws 已 %ds 无新写入（10m=%d）", r.DB.WSAgeSec, r.DB.WSRows10m), "检查 ws_book_flush 与 Redis 队列")
		}
		if r.DB.Profit.Failed24h > 0 {
			add("P1", "maker_arb_profit", fmt.Sprintf("自 %s 起出现 %d 笔对冲失败单（窗口最小利润累计 $%.4f）", r.SinceUTC, r.DB.Profit.Failed24h, r.DB.Profit.MinProfit24h), "审计失败单根因并修复")
		}
		if len(r.DB.NewOpps) > 0 {
			r.NeedsAgentWake = true
			r.WakeReasons = append(r.WakeReasons, fmt.Sprintf("NEW_OPPS:%d(%s)", len(r.DB.NewOpps), strings.Join(r.DB.NewOpps, ",")))
		}
		if fp := r.DB.FootballPipeline; fp != nil && fp.EnableCrossMarket {
			if fp.FootballWatchMapKeys > 0 && fp.Ready53Keys == 0 {
				add("P2", "football_53_pipeline",
					fmt.Sprintf("监控窗口内足球 %d 场，§5.3 数据就绪 0 场（Poly三路齐 %d / SX±0.5让分 %d）；§5.1 可合成 %d 场",
						fp.FootballWatchMapKeys, fp.Poly1X2CompleteKeys, fp.SXHalf05LineKeys, fp.Ready51Keys),
					"核查 market_sync 是否拉全足球 moneyline+handicap、market_map 是否同 map_key；样本缺三路: "+strings.Join(fp.SampleIncompleteKeys, ", "))
			} else if fp.FootballWatchMapKeys > 0 && fp.Poly1X2CompleteKeys*2 < fp.FootballWatchMapKeys {
				add("P2", "football_1x2_poly",
					fmt.Sprintf("足球场次 %d 中仅 %d 场 Poly 主/平/客三路齐（§5.1/§5.3 依赖）",
						fp.FootballWatchMapKeys, fp.Poly1X2CompleteKeys),
					"检查 Polymarket 足球 sync 与 market_map 对平局盘的 map_key")
			}
		}
	}
}

func analyzeNoFill(r *FullInspectionReport) {
	// 只要本轮无新成交且起点后尚无成交（或本轮无新成交），均执行一次“为什么没成交 & 是否合理”诊断
	hasNewOpps := r.DB != nil && len(r.DB.NewOpps) > 0
	if hasNewOpps {
		return
	}
	nf := &NoFillAnalysis{
		Triggered: true,
		Verdict:   "合理（市场正常等待吃单）",
	}
	if r.Host == nil || r.Host.RuntimeSnapshot == nil {
		nf.Verdict = "无法判断（缺少全内存快照）"
		nf.Summary = "远端尚无 maker_arb_runtime_snapshot.json，无法评估在挂单距卖一价差与阻塞原因"
		r.NoFillAnalysis = nf
		return
	}
	rs := r.Host.RuntimeSnapshot

	// 1. 盘口与挂单基础情况
	if rs.Summary.PairsCount == 0 {
		nf.Verdict = "疑似异常（0 监控盘口）"
		nf.Reasons = append(nf.Reasons, "当前监控盘口为 0，无任何配对可供挂单，需核查 market_map / 筛选条件")
	} else if rs.Summary.ActiveQuotes == 0 {
		cd := rs.UnquotedReasons["market_in_cooldown"]
		totalUnquoted := 0
		for _, v := range rs.UnquotedReasons {
			totalUnquoted += v
		}
		if cd > 0 && cd >= totalUnquoted*9/10 && rs.Summary.Config.SimOrdersEnabled {
			nf.Verdict = "滚球防毒流冷静期占主导（模拟盘）"
			nf.Reasons = append(nf.Reasons, fmt.Sprintf(
				"监控 %d 个盘口、%d 槽位几乎全部处于 market_in_cooldown（滚球 Poly 跳价/SX 急跌触发）；模拟盘改版后冷静期不再阻塞重新挂单",
				rs.Summary.PairsCount, cd))
		} else {
			nf.Verdict = "疑似异常（有盘口但 0 挂单）"
			nf.Reasons = append(nf.Reasons, fmt.Sprintf("监控 %d 个盘口但当前 0 挂单，主要拒绝原因：%s",
				rs.Summary.PairsCount, formatTopMap(rs.UnquotedReasons, 4)))
		}
	}

	// 2. 在挂单盘口竞争力（距 SX 卖一价差）
	if qc := rs.QuoteCompetitiveness; qc != nil && rs.Summary.ActiveQuotes > 0 {
		if qc.WithSXAsk > 0 {
			nf.Reasons = append(nf.Reasons, fmt.Sprintf(
				"在挂 %d 单（有 SX 卖一参考 %d 单）：距卖一 <=1%% 有 %d 单、1%%~3%% 有 %d 单、>3%% 有 %d 单（最近 %.2f%% / 中位 %.2f%%，均值理论ROI %.2f%%）",
				rs.Summary.ActiveQuotes, qc.WithSXAsk, qc.GapLE1Pct, qc.Gap1To3Pct, qc.GapGT3Pct,
				qc.MinGap*100, qc.MedianGap*100, qc.AvgROI*100))
			for _, nq := range qc.NearestQuotes {
				nf.NearestDetail = append(nf.NearestDetail, fmt.Sprintf(
					"%s [%s %s] 挂%.4f vs SX卖一%.4f (差%.2f%%, ROI %.2f%%)",
					nq.Outcome, nq.Side, nq.Strategy, nq.Price, nq.SXAsk, nq.Gap*100, nq.ROI*100))
			}
			if qc.GapLE1Pct == 0 && qc.Gap1To3Pct == 0 {
				nf.Verdict = "需关注（所有挂单均离 SX 卖一 >3%，极难成交）"
				nf.Reasons = append(nf.Reasons, "所有在挂单距离 SX 卖一均超过 3%，可能是 target_margin/费率保守或当前盘口价差本身不足，需评估是否合理")
			} else if qc.GapLE1Pct == 0 && qc.MinGap > 0.015 {
				nf.Verdict = "需关注（暂无贴近卖一 <=1% 的高竞争力挂单）"
			}
		} else {
			nf.Reasons = append(nf.Reasons, fmt.Sprintf("在挂 %d 单均暂无 SX 卖一对手盘报价（盘口较冷清，等待对手挂单/扫单）", rs.Summary.ActiveQuotes))
		}
	}

	// 3. 资金占用瓶颈检测（例如 poly_cash_low 占大头且 FreePoly 枯竭）
	polyCashLow := rs.UnquotedReasons["poly_cash_low"]
	if polyCashLow > 0 && rs.Ledger.Enabled && rs.Ledger.NormalFreePolyUSDC < 10 {
		if nf.Verdict == "合理（市场正常等待吃单）" {
			nf.Verdict = "需关注（Poly 可用余额占满，大量槽位挂不上去）"
		}
		nf.Reasons = append(nf.Reasons, fmt.Sprintf(
			"资金瓶颈：poly_cash_low 阻塞 %d 个槽位（FreePoly=$%.2f, RestingSX=$%.2f），高成交概率盘口可能因资金被远价单占满而挂不上去",
			polyCashLow, rs.Ledger.NormalFreePolyUSDC, rs.Ledger.RestingSX))
	}

	// 4. 滚球延迟防毒流过滤统计
	liveDelayBlocked := 0
	for k, v := range rs.UnquotedReasons {
		if strings.HasPrefix(k, "live_poly_delay") {
			liveDelayBlocked += v
		}
	}
	if liveDelayBlocked > 0 {
		nf.Reasons = append(nf.Reasons, fmt.Sprintf(
			"防毒流策略生效：滚球延迟过滤 %d 个槽位（当前滚球 %d 挂单 / 赛前 %d 挂单），属主动避险而非故障",
			liveDelayBlocked, rs.Summary.ActiveLive, rs.Summary.ActivePre))
	}

	// 5. 策略矩阵中“有路由但 0 挂单”说明
	var zeroQuotingWithRoutes []string
	for _, sm := range rs.StrategyMatrix {
		if sm.RouteSlotsAvailable > 0 && sm.ActiveQuotes == 0 {
			zeroQuotingWithRoutes = append(zeroQuotingWithRoutes, fmt.Sprintf("%s(路%d)", sm.StrategyType, sm.RouteSlotsAvailable))
		}
	}
	if len(zeroQuotingWithRoutes) > 0 {
		nf.Reasons = append(nf.Reasons, "已配出路由但当前未胜出报价的策略："+strings.Join(zeroQuotingWithRoutes, ", ")+"（2腿单边报价更优或3腿合计成本未优于目标利润）")
	}

	if len(nf.Reasons) == 0 {
		nf.Reasons = append(nf.Reasons, "挂单、盘口与资金均健康，当前属于正常做市挂单等待对手盘吃单阶段")
	}
	nf.Summary = nf.Verdict
	r.NoFillAnalysis = nf
}

func renderLarkMarkdown(r *FullInspectionReport) string {
	var b strings.Builder

	fmt.Fprintf(&b, "**巡检时间**: `%s` | **分析起点(UTC)**: `%s` | **周期**: 正常`%ds` / 异常`%ds` | **结论**: **%s**\n",
		r.InspectedAt, r.SinceUTC, r.IntervalSec, r.AlertIntervalSec, severityBadge(r.OverallSeverity))

	// 1. 发现的问题（放最顶，一眼看清！）
	if len(r.Findings) == 0 {
		b.WriteString("\n✅ **问题诊断**: 全链路正常，无 P0/P1/P2 异常\n")
	} else {
		fmt.Fprintf(&b, "\n🚨 **发现问题 (%d 项)**\n", len(r.Findings))
		for i, f := range r.Findings {
			if i >= 10 {
				fmt.Fprintf(&b, "- ... 其余 %d 项见本地报告\n", len(r.Findings)-10)
				break
			}
			fmt.Fprintf(&b, "- `[%s]` **%s**: %s\n", f.Severity, f.Component, sanitizeText(f.Message))
		}
	}

	// 2. 服务器 & 所有在跑脚本/进程
	b.WriteString("\n**🖥️ 服务器与在跑进程**\n")
	if r.Host == nil || !r.Host.SSHOK {
		errMsg := "未采集"
		if r.Host != nil && r.Host.SSHError != "" {
			errMsg = r.Host.SSHError
		}
		fmt.Fprintf(&b, "- SSH 状态: ❌ %s\n", sanitizeText(errMsg))
	} else {
		botSt := "✅ 运行中"
		if !r.Host.BotPIDAlive {
			botSt = "❌ 未运行"
		}
		apiSt := "运行中"
		if !r.Host.APIPIDAlive {
			apiSt = "未启动"
		}
		fmt.Fprintf(&b, "- 代码版本: `%s@%s` | 负载: `%s` | 内存: `%s` | 磁盘: `%s`\n",
			r.Host.GitBranch, r.Host.GitCommit, r.Host.LoadAvg, r.Host.MemSummary, r.Host.DiskSummary)
		fmt.Fprintf(&b, "- 核心服务: `arbopp-bot` %s (PID:%s) | `arbopp-api` %s (PID:%s)\n",
			botSt, emptyDash(r.Host.BotPIDFile), apiSt, emptyDash(r.Host.APIPIDFile))
		fmt.Fprintf(&b, "- 进程数: `%d` | 起点后日志: `ERR=%d` `PANIC=%d` `RECONN=%d`\n",
			len(r.Host.Processes), r.Host.LogErrorCount, r.Host.LogPanicCount, r.Host.LogReconnectCount)
		for i, p := range r.Host.Processes {
			if i >= 6 {
				break
			}
			fmt.Fprintf(&b, "  - `%s` pid=`%s` cpu=`%s%%` mem=`%s%%` up=`%s`\n", p.Role, p.PID, p.CPU, p.Mem, p.Elapsed)
		}
	}

	// 3. 全内存实时运行态（maker_arb_runtime_snapshot.json）
	if r.Host != nil && r.Host.RuntimeSnapshot != nil {
		rs := r.Host.RuntimeSnapshot
		b.WriteString("\n**🧠 maker_arb 全内存实时体检**\n")
		fmt.Fprintf(&b, "- 模式: `%s` | 快照延迟: `%ds` | 监控: `%d盘口 / %d比赛` (滚球 `%d`) | 在挂槽位: **`%d/%d`** (赛前 `%d` / 滚球 `%d`)\n",
			rs.Summary.Mode, r.Host.SnapshotAgeSec, rs.Summary.PairsCount, rs.Summary.MapKeysCount,
			rs.Summary.LivePairsCount, rs.Summary.ActiveQuotes, rs.Summary.TotalSlots, rs.Summary.ActivePre, rs.Summary.ActiveLive)
		fmt.Fprintf(&b, "- WS 3路: Poly(`ok=%v rx=%d age=%dms`) | SX公(`ok=%v rx=%d age=%dms`) | SX私(`want=%v ok=%v rx=%d`)\n",
			rs.WS.PolyWS.Healthy, rs.WS.PolyWS.RxCount, rs.WS.PolyWS.LastRxAgeMs,
			rs.WS.SXPublicWS.Healthy, rs.WS.SXPublicWS.RxCount, rs.WS.SXPublicWS.LastRxAgeMs,
			rs.WS.SXPrivateWant, rs.WS.SXPrivateWS.Healthy, rs.WS.SXPrivateWS.RxCount)
		fmt.Fprintf(&b, "- 费率缓存: `%d/%d` (零费 `%d` / 收费 `%d` / 回退 `%d`) | 账本: `RestSX=$%.2f` `FreeSX=$%.2f` `FreePoly=$%.2f`\n",
			rs.FeeCache.CachedTokens, rs.FeeCache.MonitoredTokens, rs.FeeCache.ZeroFeeTokens, rs.FeeCache.PaidFeeTokens, rs.FeeCache.FallbackTokens,
			rs.Ledger.RestingSX, rs.Ledger.NormalFreeSXUSDC, rs.Ledger.NormalFreePolyUSDC)

		// 策略矩阵（紧凑一行列出所有有盘口或路由的策略）
		var stratParts []string
		for _, sm := range rs.StrategyMatrix {
			if sm.MonitoredPairs > 0 || sm.RouteSlotsAvailable > 0 || sm.ActiveQuotes > 0 {
				stratParts = append(stratParts, fmt.Sprintf("`%s`(盘%d/路%d/挂%d)", sm.StrategyType, sm.MonitoredPairs, sm.RouteSlotsAvailable, sm.ActiveQuotes))
			}
		}
		if len(stratParts) > 0 {
			fmt.Fprintf(&b, "- 策略矩阵: %s\n", strings.Join(stratParts, " · "))
		}
		if len(rs.UnquotedReasons) > 0 {
			fmt.Fprintf(&b, "- 未挂Top原因: `%s`\n", formatTopMap(rs.UnquotedReasons, 4))
		}
	}

	// 4. 数据库全系统脚本 & 订单 & 盈亏 & WS
	if r.DB != nil && r.DB.Connected {
		b.WriteString("\n**🗄️ 数据库策略脚本 & 交易盈亏**\n")
		enabledTasks, staleTasks := 0, 0
		var taskList []string
		for _, t := range r.DB.ScheduleTasks {
			if t.IsEnabled && t.StrategyEnabled {
				enabledTasks++
				mark := "✅"
				if t.Stale {
					mark = "⚠️"
					staleTasks++
				}
				taskList = append(taskList, fmt.Sprintf("%s%s(%.0fs)", mark, t.TaskName, t.IntervalSeconds))
			}
		}
		fmt.Fprintf(&b, "- 调度脚本: 启用 `%d` / 超时 `%d` → %s\n", enabledTasks, staleTasks, strings.Join(taskList, ", "))
		fmt.Fprintf(&b, "- 起点后盈亏: `%d单` (`FULL=%d PARTIAL=%d FAIL=%d`) | 最小锁利 **`$%.4f`** / 最大 `$%.4f` | 历史累计 `%d单`\n",
			r.DB.Profit.Count24h, r.DB.Profit.Full24h, r.DB.Profit.Partial24h, r.DB.Profit.Failed24h,
			r.DB.Profit.MinProfit24h, r.DB.Profit.MaxProfit24h, r.DB.Profit.TotalCountAll)
		fmt.Fprintf(&b, "- WS 落库: 近10m `%d` 条 (最新 `%s`, `%ds`前) | 市场1h更新 `%d`\n",
			r.DB.WSRows10m, emptyDash(r.DB.WSLastCreated), r.DB.WSAgeSec, r.DB.MarketsUpdated1h)
		if len(r.DB.NewOpps) > 0 {
			fmt.Fprintf(&b, "- 🆕 新成交套利单 (%d): `%s`\n", len(r.DB.NewOpps), strings.Join(r.DB.NewOpps, ", "))
		}
		if fp := r.DB.FootballPipeline; fp != nil && fp.SummaryLine != "" {
			b.WriteString("\n**⚽ 足球 §5.1 / §5.3 数据管道（market_sync + market_map → maker_arb）**\n")
			fmt.Fprintf(&b, "- cross_market=%v | %s\n", fp.EnableCrossMarket, fp.SummaryLine)
			if len(fp.SampleIncompleteKeys) > 0 {
				fmt.Fprintf(&b, "- 缺 Poly 三路样本: `%s`\n", strings.Join(fp.SampleIncompleteKeys, "`, `"))
			}
		}
	}

	// 5. 若本轮无新成交，展示“为什么没成交 & 是否合理”思考结论
	if r.NoFillAnalysis != nil && r.NoFillAnalysis.Triggered {
		b.WriteString("\n**🤔 无成交原因与合理性思考**\n")
		fmt.Fprintf(&b, "- 初步结论: **%s**\n", r.NoFillAnalysis.Verdict)
		for _, reason := range r.NoFillAnalysis.Reasons {
			fmt.Fprintf(&b, "- %s\n", reason)
		}
		if len(r.NoFillAnalysis.NearestDetail) > 0 {
			b.WriteString("- 离成交最近的挂单 Top3:\n")
			for _, d := range r.NoFillAnalysis.NearestDetail {
				fmt.Fprintf(&b, "  - `%s`\n", d)
			}
		}
	}

	if r.NeedsAgentWake {
		fmt.Fprintf(&b, "\n⚡ **闭环状态**: 已输出异常唤醒信号 (`%d` 项原因，需在 Cursor 会话内运行 `/loop` 才会自动改代码/推送/部署至 `%s`)；`%ds` 后进入快速复检\n",
			len(r.WakeReasons), r.IP, r.NextIntervalSec)
	} else if r.OverallSeverity != "OK" {
		fmt.Fprintf(&b, "\n🟡 **闭环状态**: 发现关注项 (`%s`)，暂不改代码，`%ds` 后进入快速复检\n",
			r.OverallSeverity, r.NextIntervalSec)
	} else {
		fmt.Fprintf(&b, "\n🔄 **闭环状态**: 全链路正常无需改动代码，`%ds` 后进入下一轮巡检\n", r.NextIntervalSec)
	}

	return b.String()
}

func renderMarkdownReport(r *FullInspectionReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# arbopp 全流程巡检报告 (IP=%s, Round=%d)\n\n", r.IP, r.Round)
	b.WriteString(renderLarkMarkdown(r))
	if r.Host != nil && len(r.Host.LogRecentErrors) > 0 {
		b.WriteString("\n## 最近关键错误日志（脱敏）\n")
		for _, line := range r.Host.LogRecentErrors {
			fmt.Fprintf(&b, "- `%s`\n", sanitizeText(line))
		}
	}
	if r.DB != nil && len(r.DB.OrderStats24h) > 0 {
		fmt.Fprintf(&b, "\n## 自 %s 起订单按模式/策略/状态分布\n", r.SinceUTC)
		for _, s := range r.DB.OrderStats24h {
			fmt.Fprintf(&b, "- mode=%s strategy=%s status=%s rows=%d opps=%d sim=%d\n",
				s.StrategyMode, s.StrategyType, s.Status, s.Rows, s.Opps, s.SimRows)
		}
	}
	return b.String()
}

func sendLarkCard(webhookURL, title, template, markdown string) error {
	if strings.TrimSpace(webhookURL) == "" {
		return fmt.Errorf("LARK_WEBHOOK_URL is empty")
	}
	payload := map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"config": map[string]any{"wide_screen_mode": true},
			"header": map[string]any{
				"title":    map[string]any{"tag": "plain_text", "content": title},
				"template": template,
			},
			"elements": []any{
				map[string]any{
					"tag":     "markdown",
					"content": markdown,
				},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("http %d: %s", resp.StatusCode, string(respBody))
	}
	var larkResp struct {
		Code       int    `json:"code"`
		StatusCode int    `json:"StatusCode"`
		Msg        string `json:"msg"`
	}
	if err := json.Unmarshal(respBody, &larkResp); err == nil {
		if larkResp.Code != 0 || larkResp.StatusCode != 0 {
			return fmt.Errorf("lark error code=%d status=%d msg=%s", larkResp.Code, larkResp.StatusCode, larkResp.Msg)
		}
	}
	return nil
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(password|passwd|secret|private_key|api_key|token|dsn)\s*[:=]\s*\S+`),
	regexp.MustCompile(`0x[0-9a-fA-F]{64}`),
}

func sanitizeText(s string) string {
	out := strings.TrimSpace(s)
	for _, re := range secretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED]")
	}
	if len([]rune(out)) > 260 {
		out = string([]rune(out)[:260]) + "..."
	}
	return out
}

func parseFlexibleTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func severityRank(s string) int {
	switch s {
	case "P0":
		return 3
	case "P1":
		return 2
	case "P2":
		return 1
	default:
		return 0
	}
}

func severityBadge(s string) string {
	switch s {
	case "P0":
		return "🔴 P0 严重异常"
	case "P1":
		return "🟠 P1 需排查修复"
	case "P2":
		return "🟡 P2 关注项"
	default:
		return "🟢 全链路正常"
	}
}

func severityToTemplate(s string) string {
	switch s {
	case "P0":
		return "red"
	case "P1":
		return "orange"
	case "P2":
		return "yellow"
	default:
		return "green"
	}
}

func levelToTemplate(lvl string) string {
	switch strings.ToUpper(strings.TrimSpace(lvl)) {
	case "ERROR", "P0", "FAIL":
		return "red"
	case "WARN", "P1":
		return "orange"
	case "SUCCESS", "OK":
		return "green"
	default:
		return "blue"
	}
}

func formatTopMap(m map[string]int, limit int) string {
	type kv struct {
		k string
		v int
	}
	list := make([]kv, 0, len(m))
	for k, v := range m {
		list = append(list, kv{k: k, v: v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].v != list[j].v {
			return list[i].v > list[j].v
		}
		return list[i].k < list[j].k
	})
	if len(list) > limit {
		list = list[:limit]
	}
	parts := make([]string, 0, len(list))
	for _, it := range list {
		parts = append(parts, fmt.Sprintf("%s=%d", it.k, it.v))
	}
	return strings.Join(parts, ", ")
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func mustMarshalIndent(v any) []byte {
	b, _ := json.MarshalIndent(v, "", "  ")
	return b
}

func writeFileAtomic(path string, data []byte) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}
