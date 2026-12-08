package mysqlclient

import (
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestIsDeadlockError(t *testing.T) {
	if IsDeadlockError(nil) {
		t.Fatal("nil")
	}
	if !IsDeadlockError(&mysql.MySQLError{Number: 1213}) {
		t.Fatal("1213")
	}
	if IsDeadlockError(&mysql.MySQLError{Number: 1062}) {
		t.Fatal("1062")
	}
	if !IsDeadlockError(errors.New("Error 1213 (40001): Deadlock")) {
		t.Fatal("wrapped msg")
	}
}

func TestWithDeadlockRetry_succeedsAfterDeadlock(t *testing.T) {
	var n int
	err := WithDeadlockRetry(func() error {
		n++
		if n < 3 {
			return &mysql.MySQLError{Number: 1213}
		}
		return nil
	})
	if err != nil || n != 3 {
		t.Fatalf("got err=%v n=%d", err, n)
	}
}

func TestWithDeadlockRetry_nonDeadlockStops(t *testing.T) {
	var n int
	err := WithDeadlockRetry(func() error {
		n++
		return fmt.Errorf("other")
	})
	if err == nil || n != 1 {
		t.Fatalf("got err=%v n=%d", err, n)
	}
}