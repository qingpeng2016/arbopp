package mysql

import (
	"context"
	"fmt"
	"strings"
	"time"

	mysqlclient "github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/mysql"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

// ResolveMysqlMaster 业务库 DSN。db.host=auto 时从 node_config 解析内网主库地址。
func ResolveMysqlMaster() *conf.Mysql {
	base := conf.GetMysqlMasterConf()
	if base == nil {
		return nil
	}
	out := *base
	host := strings.TrimSpace(strings.ToLower(out.Host))
	if host != "" && host != "auto" {
		return &out
	}
	resolved, err := lookupSharedMysqlHost(&out)
	if err != nil {
		panic(fmt.Sprintf("resolve shared mysql host: %v", err))
	}
	out.Host = resolved
	return &out
}

func lookupSharedMysqlHost(m *conf.Mysql) (string, error) {
	boot := strings.TrimSpace(m.BootstrapHost)
	if boot == "" {
		boot = "127.0.0.1"
	}
	probe := *m
	probe.Host = boot
	db := mysqlclient.NewDB(&probe, nil)
	sqlDB, err := db.DB()
	if err != nil {
		return "", err
	}
	defer func() { _ = sqlDB.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	node := strings.ToUpper(strings.TrimSpace(conf.GetRunNode()))
	var row entity.NodeConfig
	q := db.WithContext(ctx).Model(entity.NodeConfig{}).Where("is_enabled = 1")
	if node != "" && node != "ALL" {
		q = q.Where("node_code = ?", node)
	} else {
		q = q.Where("is_mysql_primary = 1")
	}
	if err := q.First(&row).Error; err != nil {
		return "", fmt.Errorf("read node_config (bootstrap=%s, node=%s): %w", boot, node, err)
	}
	if row.IsMysqlPrimary == 1 && (node == "" || node == "ALL" || strings.EqualFold(row.NodeCode, node)) {
		return "127.0.0.1", nil
	}
	if h := strings.TrimSpace(row.SharedMysqlHost); h != "" {
		return h, nil
	}
	return boot, nil
}