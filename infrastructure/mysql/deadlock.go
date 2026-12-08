package mysql

import mysqlclient "github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/mysql"

func withDeadlockRetry(op func() error) error {
	return mysqlclient.WithDeadlockRetry(op)
}
