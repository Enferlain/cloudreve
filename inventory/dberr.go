package inventory

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// IsSQLiteBusy reports whether err is a typed SQLite BUSY or LOCKED error
// (including extended codes such as SQLITE_BUSY_RECOVERY, SQLITE_BUSY_SNAPSHOT,
// and SQLITE_LOCKED_SHAREDCACHE).
func IsSQLiteBusy(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	base := sqliteErr.Code() & 0xff
	return base == sqlite3.SQLITE_BUSY || base == sqlite3.SQLITE_LOCKED
}

// IsSQLiteSnapshotBusy reports whether err is SQLITE_BUSY_SNAPSHOT (517),
// raised when a DEFERRED transaction attempts to upgrade a stale read snapshot
// to a write lock.
func IsSQLiteSnapshotBusy(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	return sqliteErr.Code() == sqlite3.SQLITE_BUSY_SNAPSHOT
}

// IsRetryableWriteError reports whether err is a typed, server-confirmed
// transient lock/deadlock/serialization error where the database did NOT apply
// the statement (safe to retry ONLY for single auto-commit statements or a
// freshly restarted transaction from scratch).
//
// Ambiguous errors (network disconnects, EOF, timeouts, context cancellation,
// or unknown errors) intentionally return false because the database may have
// already applied or committed the write.
func IsRetryableWriteError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		base := sqliteErr.Code() & 0xff
		return base == sqlite3.SQLITE_BUSY || base == sqlite3.SQLITE_LOCKED
	}

	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		switch string(pqErr.Code) {
		case "40P01", // deadlock_detected
			"40001", // serialization_failure
			"55P03": // lock_not_available
			return true
		}
		return false
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		// 1213: ER_LOCK_DEADLOCK, 1205: ER_LOCK_WAIT_TIMEOUT
		return mysqlErr.Number == 1213 || mysqlErr.Number == 1205
	}

	return false
}

// IsTransientDBError reports whether err is a typed transient database
// contention error suitable for task-level retries (never for retrying an
// ambiguous COMMIT).
func IsTransientDBError(err error) bool {
	return IsRetryableWriteError(err)
}

// runWithRetry runs fn up to maxAttempts times with bounded jittered backoff
// when fn returns a typed retryable write error.
//
// CAUTION: Only safe for single statements executing in AUTO-COMMIT mode.
// Never call this inside an explicit transaction (the engine may have already
// aborted the transaction) or around Commit() (ambiguous outcome).
func runWithRetry(ctx context.Context, fn func() error) error {
	const (
		maxAttempts = 4
		baseDelay   = 15 * time.Millisecond
		maxDelay    = 250 * time.Millisecond
	)
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if !IsRetryableWriteError(err) || attempt == maxAttempts-1 {
			return err
		}

		delay := baseDelay << attempt
		if delay > maxDelay {
			delay = maxDelay
		}
		// Add up to 50% jitter to break lockstep retries across workers.
		jitter := time.Duration(rand.Int64N(int64(delay/2) + 1))
		timer := time.NewTimer(delay + jitter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return lastErr
		case <-timer.C:
		}
	}
	return lastErr
}
