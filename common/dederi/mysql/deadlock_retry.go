package mysqlclient

import (
	"errors"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	DeadlockMaxAttempts = 10
	deadlockBaseBackoff = 50 * time.Millisecond
)

// IsDeadlockError reports MySQL Error 1213 (40001).
func IsDeadlockError(err error) bool {
	if err == nil {
		return false
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1213
	}
	return strings.Contains(strings.ToLower(err.Error()), "deadlock")
}

// WithDeadlockRetry runs op; on deadlock backs off and retries until attempts exhaust.
func WithDeadlockRetry(op func() error) error {
	var err error
	for attempt := 0; attempt < DeadlockMaxAttempts; attempt++ {
		err = op()
		if err == nil {
			return nil
		}
		if !IsDeadlockError(err) || attempt == DeadlockMaxAttempts-1 {
			return err
		}
		sleep := deadlockBaseBackoff * time.Duration(1<<attempt)
		if sleep > 2*time.Second {
			sleep = 2 * time.Second
		}
		time.Sleep(sleep)
	}
	return err
}