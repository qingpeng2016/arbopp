// 本机已登录后，把页面里的 user-token 写入 platform.user_token。
//
//	go run ./cmd/fb_push_user_token --run_conf=local
//
// 库地址取自配置 db.host（如 conf/local.conf.yaml）。成功时只打印「更新成功」，不打印 token。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func main() {
	executorURL := flag.String("executor", "http://127.0.0.1:18080", "local fb executor")
	dbHost := flag.String("db_host", "", "可选，覆盖配置里的 db.host")
	flag.Parse()
	_ = conf.NewCfg()
	if cfg := conf.GetMysqlMasterConf(); cfg != nil && strings.TrimSpace(*dbHost) != "" {
		cfg.Host = strings.TrimSpace(*dbHost)
	}

	token, apiBase, err := readLocalSession(strings.TrimRight(strings.TrimSpace(*executorURL), "/"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	db, err := openMasterDB()
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	if err := ensureColumn(db); err != nil {
		fmt.Fprintln(os.Stderr, "加列失败")
		os.Exit(1)
	}
	payload, err := json.Marshal(map[string]string{"token": token, "api_base": apiBase})
	if err != nil {
		fmt.Fprintln(os.Stderr, "写入失败")
		os.Exit(1)
	}
	res := db.Exec(`UPDATE platform SET user_token=? WHERE slug='FB'`, string(payload))
	if res.Error != nil {
		fmt.Fprintln(os.Stderr, "写入失败")
		os.Exit(1)
	}
	if res.RowsAffected == 0 {
		var cnt int64
		if err := db.Raw(`SELECT COUNT(*) FROM platform WHERE slug='FB'`).Scan(&cnt).Error; err != nil || cnt == 0 {
			fmt.Fprintln(os.Stderr, "写入失败")
			os.Exit(1)
		}
	}
	fmt.Println("更新成功")
}

func openMasterDB() (*gorm.DB, error) {
	source := conf.GetMysqlMasterConf()
	if source == nil {
		return nil, fmt.Errorf("未读到 db 配置")
	}
	dsn := fmt.Sprintf("%s:%s@tcp(%s)/%s?charset=utf8&parseTime=True&loc=UTC",
		source.User, source.Password, source.Host, source.DbName)
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("数据库连接失败（host=%s）：%w", source.Host, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("数据库连接失败：%w", err)
	}
	sqlDB.SetConnMaxLifetime(time.Hour)
	sqlDB.SetMaxOpenConns(source.MaxOpenConn)
	sqlDB.SetMaxIdleConns(source.MaxIdleConn)
	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("数据库连接失败（host=%s）：%w", source.Host, err)
	}
	return db, nil
}

func readLocalSession(base string) (token, apiBase string, err error) {
	req, err := http.NewRequest(http.MethodGet, base+"/v1/fb/user-session", nil)
	if err != nil {
		return "", "", fmt.Errorf("本机执行器没开")
	}
	if secret := strings.TrimSpace(os.Getenv("FB_SECRET")); secret != "" {
		req.Header.Set("X-FB-Secret", secret)
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("本机执行器没开")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", fmt.Errorf("未登录，没有拿到 user-token")
	}
	var out struct {
		OK      bool   `json:"ok"`
		Token   string `json:"token"`
		APIBase string `json:"api_base"`
	}
	if json.Unmarshal(body, &out) != nil || !out.OK || strings.TrimSpace(out.Token) == "" || !strings.HasPrefix(strings.TrimSpace(out.APIBase), "https://") {
		return "", "", fmt.Errorf("未登录，没有拿到 user-token")
	}
	return strings.TrimSpace(out.Token), strings.TrimRight(strings.TrimSpace(out.APIBase), "/"), nil
}

func ensureColumn(db *gorm.DB) error {
	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'platform' AND column_name = 'user_token'`).Scan(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	return db.Exec(`ALTER TABLE platform ADD COLUMN user_token TEXT NULL COMMENT 'FB 登录 user-token 与 api_base（JSON），策略定时读入内存'`).Error
}
