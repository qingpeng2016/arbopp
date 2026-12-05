// 用库里的 FB market_outcome 打开 122 上对应的盘口页，停在下单前。
//
//	go run ./cmd/s122_open_market --run_conf=local --outcome_id=10245 --qty=8
//	go run ./cmd/s122_open_market --run_conf=local --yes_token=405169745:1 --qty=8
//	go run ./cmd/s122_open_market --health
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/boot"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/mysql"
	"gorm.io/gorm"
)

type fbOutcomeConfig struct {
	MatchID     int64       `json:"match_id"`
	LeagueID    int64       `json:"league_id"`
	MarketID    int64       `json:"market_id"`
	MarketType  int         `json:"market_type"`
	Period      int         `json:"period"`
	Selection   int         `json:"selection_type"`
	DecimalOdds json.Number `json:"decimal_odds"`
}

type openReq struct {
	OutcomeID     uint64  `json:"outcome_id"`
	YesToken      string  `json:"yes_token"`
	Shares        float64 `json:"shares"`
	LeagueID      int64   `json:"league_id"`
	MatchID       int64   `json:"match_id"`
	MarketID      int64   `json:"market_id"`
	MarketType    int     `json:"market_type"`
	Period        int     `json:"period"`
	SelectionType int     `json:"selection_type"`
	MatchName     string  `json:"match_name"`
	OutcomeName   string  `json:"outcome_name"`
	LeagueName    string  `json:"league_name"`
	ExpectedOdds  float64 `json:"expected_odds"`
	ForceResolve  bool    `json:"force_resolve"`
	LoginWaitMS   int64   `json:"login_wait_ms"`
}

func main() {
	outcomeID := flag.Uint64("outcome_id", 0, "market_outcome.id")
	yesToken := flag.String("yes_token", "", "yes_token_id；FB 同步没写这一列时，用 platform_market_outcome_id，形如 market_id:selection")
	leagueID := flag.Int64("league_id", 0, "不查库时的联赛 ID")
	leagueName := flag.String("league_name", "", "不查库时的联赛名")
	matchID := flag.Int64("match_id", 0, "不查库时的比赛 ID")
	matchName := flag.String("match_name", "", "不查库时的比赛名，主队 vs 客队")
	marketID := flag.Int64("market_id", 0, "不查库时的盘口 ID")
	marketType := flag.Int("market_type", 1005, "不查库时的玩法，1005 是独赢")
	period := flag.Int("period", 1001, "不查库时的时段，1001 是全场")
	selection := flag.Int("selection", 0, "不查库时的选项：1 主胜，3 和，2 客胜")
	outcomeName := flag.String("outcome_name", "", "不查库时的选项名")
	expectedOdds := flag.Float64("expected_odds", 0, "不查库时的参考赔率，只记录，不提交")
	qty := flag.Float64("qty", 0, "要买的份额。只带到打开结果里，这一步不填进注单、不提交")
	force := flag.Bool("force_resolve", false, "忽略缓存，从 122.com 重新选线")
	loginWait := flag.Int64("login_wait_ms", 600000, "没登录时等待人工登录的毫秒数")
	executorURL := flag.String("executor", envOr("S122_EXECUTOR_URL", "http://127.0.0.1:18081"), "s122_browser_executor 地址")
	healthOnly := flag.Bool("health", false, "只看执行器是否在听")
	flag.Parse()

	ctx := context.Background()
	if *healthOnly {
		raw, err := call(ctx, *executorURL, http.MethodGet, "/v1/s122/health", nil, 15*time.Second)
		if err != nil {
			fatalf("%v", err)
		}
		fmt.Println(string(raw))
		return
	}
	if *qty <= 0 {
		fatalf("要传 --qty，份额必须大于 0")
	}
	if *outcomeID == 0 && strings.TrimSpace(*yesToken) == "" {
		if *leagueID <= 0 || *matchID <= 0 || strings.TrimSpace(*matchName) == "" || *selection <= 0 {
			fatalf("要传 --outcome_id、--yes_token，或者 --league_id --match_id --match_name --selection")
		}
		req := openReq{
			YesToken: fmt.Sprintf("%d:%d", *marketID, *selection), Shares: *qty,
			LeagueID: *leagueID, MatchID: *matchID, MarketID: *marketID,
			MarketType: *marketType, Period: *period, SelectionType: *selection,
			MatchName: strings.TrimSpace(*matchName), OutcomeName: strings.TrimSpace(*outcomeName), LeagueName: strings.TrimSpace(*leagueName),
			ExpectedOdds: *expectedOdds, ForceResolve: *force, LoginWaitMS: *loginWait,
		}
		sendOpen(ctx, *executorURL, req)
		return
	}

	_ = conf.NewCfg()
	repo := mysql.NewMarketOutcomeImpl(boot.NewDBClient())
	oc, err := loadOutcome(ctx, repo, *outcomeID, strings.TrimSpace(*yesToken))
	if err != nil {
		fatalf("%v", err)
	}
	cfg, err := parseFBConfig(&oc)
	if err != nil {
		fatalf("market_outcome id=%d: %v", oc.ID, err)
	}
	odds, _ := cfg.DecimalOdds.Float64()
	token := strings.TrimSpace(oc.YesTokenID)
	if token == "" {
		token = strings.TrimSpace(oc.PlatformMarketOutcomeID)
	}
	req := openReq{
		OutcomeID: uint64(oc.ID), YesToken: token, Shares: *qty,
		LeagueID: cfg.LeagueID, MatchID: cfg.MatchID, MarketID: cfg.MarketID,
		MarketType: cfg.MarketType, Period: cfg.Period, SelectionType: cfg.Selection,
		MatchName: deref(oc.MarketName), OutcomeName: deref(oc.OutcomeName), LeagueName: deref(oc.Competition),
		ExpectedOdds: odds, ForceResolve: *force, LoginWaitMS: *loginWait,
	}
	if math.IsNaN(req.ExpectedOdds) {
		req.ExpectedOdds = 0
	}
	sendOpen(ctx, *executorURL, req)
}

func sendOpen(ctx context.Context, executorURL string, req openReq) {
	fmt.Printf("FB 盘口 → 122 页面: league=%d match=%d (%s) market=%d selection=%d token=%s qty=%.4f\n",
		req.LeagueID, req.MatchID, req.MatchName, req.MarketID, req.SelectionType, req.YesToken, req.Shares)
	wait := time.Duration(req.LoginWaitMS+30000) * time.Millisecond
	raw, err := call(ctx, executorURL, http.MethodPost, "/v1/s122/open", req, wait)
	if err != nil {
		fatalf("%v", err)
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, raw, "", "  ") == nil {
		fmt.Println(pretty.String())
	} else {
		fmt.Println(string(raw))
	}
}

func loadOutcome(ctx context.Context, repo interface {
	FindOne(context.Context, *gorm.DB, map[string]interface{}, string) (persistententity.MarketOutcome, error)
}, outcomeID uint64, yesToken string) (persistententity.MarketOutcome, error) {
	if outcomeID > 0 {
		oc, err := repo.FindOne(ctx, nil, map[string]interface{}{"id = ?": outcomeID}, "")
		if err != nil {
			return oc, fmt.Errorf("查询 market_outcome id=%d: %w", outcomeID, err)
		}
		if !strings.EqualFold(strings.TrimSpace(oc.Platform), appcommon.PlatformFB) {
			return oc, fmt.Errorf("market_outcome id=%d platform=%s，不是 FB", oc.ID, oc.Platform)
		}
		return oc, nil
	}
	oc, err := repo.FindOne(ctx, nil, map[string]interface{}{
		"platform = ?":     appcommon.PlatformFB,
		"yes_token_id = ?": yesToken,
	}, "")
	if err == nil {
		return oc, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return oc, err
	}
	oc, err = repo.FindOne(ctx, nil, map[string]interface{}{
		"platform = ?":                   appcommon.PlatformFB,
		"platform_market_outcome_id = ?": yesToken,
	}, "")
	if err != nil {
		return oc, fmt.Errorf("FB 盘口里没有 yes_token 或 platform_market_outcome_id=%s", yesToken)
	}
	return oc, nil
}

func parseFBConfig(oc *persistententity.MarketOutcome) (fbOutcomeConfig, error) {
	if oc.Config == nil || strings.TrimSpace(*oc.Config) == "" {
		return fbOutcomeConfig{}, fmt.Errorf("config 为空，没有 FB 的 match/league/market")
	}
	var cfg fbOutcomeConfig
	if err := json.Unmarshal([]byte(*oc.Config), &cfg); err != nil {
		return cfg, err
	}
	if cfg.MatchID <= 0 || cfg.LeagueID <= 0 || cfg.MarketID <= 0 || cfg.Selection <= 0 {
		return cfg, fmt.Errorf("config 缺少 match_id/league_id/market_id/selection_type")
	}
	return cfg, nil
}

func call(ctx context.Context, base, method, path string, body any, timeout time.Duration) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连不上 s122 执行器 %s ，先在 s122_browser_executor 里 npm run start: %w", base, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("执行器 %s: %s", resp.Status, string(raw))
	}
	return raw, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
