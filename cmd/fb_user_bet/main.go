// 用 platform.user_token 走策略同一条 FB 下单（报价后 singlePass），不打开浏览器。
//
//	go run ./cmd/fb_user_bet --run_conf=test --match_id=6050701 --market_id=400740057 --selection=1 --qty=5 --odds=2.33
//
// selection：1 主，2 客，3 和。qty 是和 Poly 相同的美元兑付份数，人民币本金 = qty × 6.6 / 赔率。这是真实下单。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/broker"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/mysql"
	"gorm.io/gorm"
)

func main() {
	dbHost := flag.String("db_host", "54.95.66.116", "platform 库地址")
	matchID := flag.Int64("match_id", 0, "FB 赛事 ID")
	marketID := flag.Int64("market_id", 0, "FB 胜平负盘口 ID")
	selection := flag.Int("selection", 1, "1 主 2 客 3 和")
	qty := flag.Float64("qty", 0, "美元兑付份数，和 Poly 份数同一口径")
	odds := flag.Float64("odds", 0, "预期欧赔，用来换算本金和最低赔率")
	matchName := flag.String("match_name", "", "比赛名，只写进失败原因")
	flag.Parse()
	_ = conf.NewCfg()
	if cfg := conf.GetMysqlMasterConf(); cfg != nil && strings.TrimSpace(*dbHost) != "" {
		cfg.Host = strings.TrimSpace(*dbHost)
	}
	if *matchID <= 0 || *marketID <= 0 || *selection < 1 || *selection > 3 || !(*qty > 0) || !(*odds > 1) {
		fmt.Fprintln(os.Stderr, "需要 --match_id --market_id --selection --qty --odds")
		os.Exit(2)
	}

	apiBase, token, err := loadSession(mysql.GetDBClient())
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	cfgJSON := fmt.Sprintf(
		`{"match_id":%d,"market_id":%d,"market_type":1005,"period":1001,"selection_type":%d,"decimal_odds":"%.4f"}`,
		*matchID, *marketID, *selection, *odds,
	)
	name := strings.TrimSpace(*matchName)
	oc := &persistententity.MarketOutcome{Config: &cfgJSON, MarketName: &name}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := broker.SendFBUser(ctx, apiBase, token, oc, true, *qty, 1 / *odds, broker.FBSendOpts{DeadlineMS: 15000})
	if err != nil {
		fmt.Fprintf(os.Stderr, "下单失败: %s\n", err.Error())
		os.Exit(1)
	}
	fmt.Printf("下单成功 order_id=%s fill=%.4f\n", res.PlatformOrderID, res.Fill)
}

func loadSession(db *gorm.DB) (apiBase, token string, err error) {
	var raw string
	res := db.Raw(`SELECT IFNULL(user_token,'') FROM platform WHERE slug='FB' LIMIT 1`).Scan(&raw)
	if res.Error != nil {
		return "", "", fmt.Errorf("读取 user_token 失败")
	}
	var body struct {
		Token   string `json:"token"`
		APIBase string `json:"api_base"`
	}
	if json.Unmarshal([]byte(raw), &body) != nil || strings.TrimSpace(body.Token) == "" || !strings.HasPrefix(strings.TrimSpace(body.APIBase), "https://") {
		return "", "", fmt.Errorf("user_token 还没写好")
	}
	return strings.TrimRight(strings.TrimSpace(body.APIBase), "/"), strings.TrimSpace(body.Token), nil
}
