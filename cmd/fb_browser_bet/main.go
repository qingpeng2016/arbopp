// 通过常驻浏览器脚本 (fb_browser_executor) 触发 FB 下单/干跑测试。
//
// 默认直连模式（不连数据库，直接使用已核对的 fb.vip 实时英超 1X2 盘口参数）：
//   go run ./cmd/fb_browser_bet --run_conf=local --outcome_id=10245 --stake=10 --dry_run=true
//   go run ./cmd/fb_browser_bet --stake=10 --selection=1 --dry_run=true
//   go run ./cmd/fb_browser_bet --health
//
// 如需后续切换为查数据库 market_outcome 表，加上 --use_db=true 即可：
//   go run ./cmd/fb_browser_bet --use_db=true --run_conf=local --outcome_id=10245 --stake=10 --dry_run=true
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/boot"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/http/crypto/prediction/fb"
	"github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/mysql"
)

// 当前直接从 fb.vip 探测到的实时可下注英超全场独赢（1X2）盘口默认值
const (
	defaultFBLeagueID     int64   = 11062
	defaultFBLeagueName   string  = "英格兰超级联赛"
	defaultFBMatchID      int64   = 6122892
	defaultFBMatchName    string  = "切尔西 vs 利物浦"
	defaultFBMarketID     int64   = 405169745
	defaultFBMarketType   int     = 1005
	defaultFBPeriod       int     = 1001
	defaultFBSelection    int     = 1 // 1=主(切尔西), 2=客(利物浦), 3=和
	defaultFBExpectedOdds float64 = 3.16
)

type fbOutcomeConfig struct {
	MatchID     int64       `json:"match_id"`
	LeagueID    int64       `json:"league_id"`
	MarketID    int64       `json:"market_id"`
	MarketType  int         `json:"market_type"`
	Period      int         `json:"period"`
	Selection   int         `json:"selection_type"`
	Line        string      `json:"line"`
	DecimalOdds json.Number `json:"decimal_odds"`
}

func main() {
	useDB := flag.Bool("use_db", false, "是否查数据库 market_outcome（默认 false：跳过 DB，直接用 FB 实时参数调通）")
	outcomeID := flag.Uint64("outcome_id", 0, "market_outcome 表 id（仅 --use_db=true 时使用）")

	leagueID := flag.Int64("league_id", defaultFBLeagueID, "FB 联赛 ID（默认英超 11062）")
	leagueName := flag.String("league_name", defaultFBLeagueName, "FB 联赛名")
	matchID := flag.Int64("match_id", defaultFBMatchID, "FB 赛事 ID（默认切尔西 vs 利物浦 6122892）")
	matchName := flag.String("match_name", defaultFBMatchName, "FB 赛事名（主队 vs 客队）")
	marketID := flag.Int64("market_id", defaultFBMarketID, "FB 盘口 ID")
	selection := flag.Int("selection", defaultFBSelection, "FB 1X2 选项：1=主胜 2=客胜 3=平局")
	expectedOdds := flag.Float64("expected_odds", 0, "预期欧赔（默认按 selection 自动取 3.16 / 2.05 / 4.12）")

	qty := flag.Float64("qty", 0, "策略目标份额（中奖总赔付额）；传入 >0 时自动按 stake=floor(qty/odds) 换算本金")
	stake := flag.Float64("stake", 10, "FB 下注本金（未传 --qty 时生效，默认 10）")
	minOdds := flag.Float64("min_odds", 0, "最低可接受欧赔（默认 0=按页面实时赔率放行，实盘可显式指定）")
	buyYes := flag.Bool("buy_yes", true, "FB 仅支持买该选项赢（必须为 true）")
	dryRun := flag.Bool("dry_run", true, "true=填完金额停住截屏不点提交；false=真实点击提交")
	deadlineMS := flag.Int64("deadline_ms", 35000, "浏览器单笔超时毫秒")
	executorURL := flag.String("executor", envOr("FB_EXECUTOR_URL", "http://127.0.0.1:18080"), "fb_browser_executor 地址")
	secret := flag.String("secret", os.Getenv("FB_EXECUTOR_SECRET"), "X-FB-Secret 鉴权密钥")
	clientOrderID := flag.String("client_order_id", "", "自定义幂等单号（默认自动生成）")
	healthOnly := flag.Bool("health", false, "仅检查浏览器执行器健康状态与登录态")
	flag.Parse()

	execClient, err := fb.NewExecutorClient(*executorURL, *secret, &http.Client{
		Timeout: time.Duration(*deadlineMS+20000) * time.Millisecond,
	})
	if err != nil {
		fatalf("init executor client: %v", err)
	}

	ctx := context.Background()

	if *healthOnly {
		h, err := execClient.Health(ctx)
		if err != nil {
			fatalf("health check failed: %v", err)
		}
		printJSON("FB Executor Health", h)
		return
	}

	if !*buyYes {
		fatalf("FB 庄家盘口仅支持单向买该选项赢（buy_yes=true），不支持买 NO")
	}

	effExpectedOdds := *expectedOdds
	if effExpectedOdds <= 1 {
		effExpectedOdds = defaultOddsForSelection(*selection)
	}
	effStake := *stake
	if *qty > 0 {
		effStake = math.Floor(*qty / effExpectedOdds)
		if effStake <= 0 {
			fatalf("按 qty=%.2f / odds=%.2f 换算的本金 stake=%.2f 无效（FB 最低限额通常为 10）", *qty, effExpectedOdds, effStake)
		}
		fmt.Printf("[份额换算] qty=%.2f 份 / odds=%.2f → FB 实投本金 stake=%.0f（预计中奖返还 ≈ %.2f）\n",
			*qty, effExpectedOdds, effStake, effStake*effExpectedOdds)
	}
	if effStake <= 0 {
		fatalf("--stake 或 --qty 换算后的本金必须 > 0")
	}

	cid := strings.TrimSpace(*clientOrderID)
	if cid == "" {
		cid = "fbbet" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}

	var req httpentity.FBPlaceBetReq
	if *useDB {
		if *outcomeID == 0 {
			fatalf("--use_db=true 时必须传 --outcome_id")
		}
		req = buildReqFromDB(ctx, *outcomeID, cid, effStake, *qty, *minOdds, *deadlineMS, *dryRun)
	} else {
		outcomeLabel := selectionLabel(*selection, *matchName)
		req = httpentity.FBPlaceBetReq{
			ClientOrderID:    cid,
			LeagueID:         *leagueID,
			MatchID:          *matchID,
			MarketID:         *marketID,
			MarketType:       defaultFBMarketType,
			Period:           defaultFBPeriod,
			SelectionType:    *selection,
			Stake:            effStake,
			ExpectedOdds:     effExpectedOdds,
			MinOdds:          *minOdds,
			OddsAcceptPolicy: "HIGHER_ONLY",
			DeadlineMS:       *deadlineMS,
			DryRun:           *dryRun,
			MatchName:        *matchName,
			OutcomeName:      outcomeLabel,
			LeagueName:       *leagueName,
		}
		fmt.Printf("[直连模式] 跳过数据库，直接基于 FB 实时盘口参数触发: %s | %s (%s) | stake=%.2f | dry_run=%v\n",
			req.LeagueName, req.MatchName, outcomeLabel, req.Stake, req.DryRun)
	}

	printJSON("Sending FB Browser Bet Request", req)

	resp, err := execClient.PlaceBet(ctx, req)
	if err != nil {
		fatalf("调用 fb_browser_executor 失败: %v", err)
	}

	printJSON("FB Browser Bet Response", resp)
	if resp.ScreenshotPath != "" {
		fmt.Printf("\n截图已保存: %s\n", resp.ScreenshotPath)
	}
	if resp.ForensicsPath != "" {
		fmt.Printf("审计 JSON:  %s\n", resp.ForensicsPath)
	}
}

func defaultOddsForSelection(sel int) float64 {
	switch sel {
	case 1:
		return 3.16
	case 2:
		return 2.05
	case 3:
		return 4.12
	default:
		return defaultFBExpectedOdds
	}
}

func buildReqFromDB(ctx context.Context, outcomeID uint64, cid string, stake, qty, minOdds float64, deadlineMS int64, dryRun bool) httpentity.FBPlaceBetReq {
	_ = conf.NewCfg()
	db := boot.NewDBClient()
	outcomeRepo := mysql.NewMarketOutcomeImpl(db)

	oc, err := outcomeRepo.FindOne(ctx, nil, map[string]interface{}{"id = ?": outcomeID}, "")
	if err != nil {
		fatalf("查询 market_outcome id=%d 失败: %v", outcomeID, err)
	}
	if !strings.EqualFold(strings.TrimSpace(oc.Platform), appcommon.PlatformFB) {
		fatalf("market_outcome id=%d 的 platform=%q，不是 FB", oc.ID, oc.Platform)
	}
	fbCfg, err := parseFBConfig(&oc)
	if err != nil {
		fatalf("解析 market_outcome id=%d config 失败: %v", oc.ID, err)
	}
	expectedOdds, _ := fbCfg.DecimalOdds.Float64()
	if qty > 0 && expectedOdds > 1 {
		stake = math.Floor(qty / expectedOdds)
		if stake <= 0 {
			fatalf("按 qty=%.2f / odds=%.2f 换算的本金 stake=%.2f 无效", qty, expectedOdds, stake)
		}
	}
	effectiveMinOdds := minOdds
	if effectiveMinOdds <= 0 && expectedOdds > 1 {
		effectiveMinOdds = math.Floor(expectedOdds*0.98*100) / 100
	}
	return httpentity.FBPlaceBetReq{
		ClientOrderID:    cid,
		MapKey:           deref(oc.MapKey),
		LeagueID:         fbCfg.LeagueID,
		MatchID:          fbCfg.MatchID,
		MarketID:         fbCfg.MarketID,
		MarketType:       fbCfg.MarketType,
		Period:           fbCfg.Period,
		SelectionType:    fbCfg.Selection,
		Stake:            stake,
		ExpectedOdds:     expectedOdds,
		MinOdds:          effectiveMinOdds,
		OddsAcceptPolicy: "HIGHER_ONLY",
		DeadlineMS:       deadlineMS,
		DryRun:           dryRun,
		MatchName:        deref(oc.MarketName),
		OutcomeName:      deref(oc.OutcomeName),
		LeagueName:       deref(oc.Competition),
	}
}

func selectionLabel(sel int, matchName string) string {
	parts := strings.Split(matchName, " vs ")
	switch sel {
	case 1:
		if len(parts) == 2 {
			return strings.TrimSpace(parts[0]) + "(主胜)"
		}
		return "主胜"
	case 2:
		if len(parts) == 2 {
			return strings.TrimSpace(parts[1]) + "(客胜)"
		}
		return "客胜"
	case 3:
		return "和局(平)"
	default:
		return strconv.Itoa(sel)
	}
}

func parseFBConfig(oc *persistententity.MarketOutcome) (fbOutcomeConfig, error) {
	if oc == nil || oc.Config == nil || strings.TrimSpace(*oc.Config) == "" {
		return fbOutcomeConfig{}, fmt.Errorf("config 字段为空")
	}
	var cfg fbOutcomeConfig
	if err := json.Unmarshal([]byte(*oc.Config), &cfg); err != nil {
		return fbOutcomeConfig{}, err
	}
	if cfg.MatchID <= 0 || cfg.MarketID <= 0 || cfg.Selection <= 0 {
		return fbOutcomeConfig{}, fmt.Errorf("config 缺少有效 match_id/market_id/selection_type: %s", *oc.Config)
	}
	return cfg, nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func printJSON(title string, v any) {
	fmt.Printf("=== %s ===\n", title)
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
