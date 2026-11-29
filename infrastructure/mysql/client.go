package mysql

import (
	mysqlclient "github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/mysql"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	"gorm.io/gorm"
	"sync"
)

var (
	dbMaster *gorm.DB
	dbLocal  *gorm.DB
	onceM    sync.Once
	onceL    sync.Once
)

// GetDBClient 业务主库（market、strategy、orders、node_config 等）。
func GetDBClient() *gorm.DB {
	onceM.Do(func() {
		dbMaster = mysqlclient.NewDB(conf.GetMysqlMasterConf(), conf.GetMysqlReplicaConf())
	})
	return dbMaster
}

// GetDBLocalClient 本机库（默认 bot_schedule_config）；未配 db_local 时与主库相同。
func GetDBLocalClient() *gorm.DB {
	onceL.Do(func() {
		dbLocal = mysqlclient.NewDB(conf.GetMysqlLocalConf(), nil)
	})
	return dbLocal
}