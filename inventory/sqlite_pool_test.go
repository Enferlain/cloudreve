package inventory

import (
	"context"
	rawsql "database/sql"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/stretchr/testify/require"
)

// The sqlite3Driver must apply WAL/busy_timeout/foreign_keys on every pooled
// connection — these pragmas are what make a multi-connection pool safe.
func TestSQLiteDriverPragmas(t *testing.T) {
	db, err := rawsql.Open("sqlite3", filepath.Join(t.TempDir(), "app.db"))
	require.NoError(t, err)
	defer db.Close()

	var (
		journalMode      string
		busyTimeout      int
		foreignKeys      int
		walAutocheckpoint int
		cacheSize        int
	)
	require.NoError(t, db.QueryRow("PRAGMA journal_mode").Scan(&journalMode))
	require.Equal(t, "wal", journalMode)
	require.NoError(t, db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout))
	require.Equal(t, sqliteBusyTimeoutMS, busyTimeout)
	require.NoError(t, db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys))
	require.Equal(t, 1, foreignKeys)
	require.NoError(t, db.QueryRow("PRAGMA wal_autocheckpoint").Scan(&walAutocheckpoint))
	require.Equal(t, sqliteWALAutoCheckpoint, walAutocheckpoint)
	require.NoError(t, db.QueryRow("PRAGMA cache_size").Scan(&cacheSize))
	require.Equal(t, sqliteCacheSizeKiB, cacheSize)
}

// Regression for cloudreve/cloudreve#3608: with the old single-connection
// pool, one held transaction starved every other query — WebDAV auth included
// — until the process was restarted. Under WAL a reader on another connection
// must proceed while a writer transaction is still open.
func TestSQLitePoolReadsDuringHeldTx(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	db, err := rawsql.Open("sqlite3", filepath.Join(t.TempDir(), "app.db"))
	require.NoError(t, err)
	defer db.Close()
	open, idle, _ := poolLimits(conf.SQLiteDB, 0)
	configureDBPool(db, conf.SQLiteDB, open, idle)

	_, err = db.ExecContext(ctx, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)")
	require.NoError(t, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx, "INSERT INTO t (v) VALUES ('held')")
	require.NoError(t, err)

	// Reader must see pre-transaction state on a separate connection — with
	// MaxOpenConns(1) this blocked on pool acquire until the ctx deadline.
	var n int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n))
	require.Equal(t, 0, n)
}

func TestEnsureSQLiteTxLock(t *testing.T) {
	require.Equal(t, ":memory:", ensureSQLiteTxLock(":memory:"))
	require.Equal(t, "app.db?_txlock=immediate", ensureSQLiteTxLock("app.db"))
	require.Equal(t, "app.db?_fk=1&_txlock=immediate", ensureSQLiteTxLock("app.db?_fk=1"))
	require.Equal(t, "app.db?_txlock=deferred", ensureSQLiteTxLock("app.db?_txlock=deferred"))
	require.Equal(t, "file:mem?mode=memory&cache=shared&_txlock=immediate", ensureSQLiteTxLock("file:mem?mode=memory&cache=shared"))
	require.Equal(t, "app.db?_txlock=immediate", ensureSQLiteTxLock("app.db?"))
	// URI fragment must stay after query params.
	require.Equal(t, "file:app.db?_fk=1&_txlock=immediate#frag", ensureSQLiteTxLock("file:app.db?_fk=1#frag"))
	require.Equal(t, "file:app.db?_txlock=immediate#frag", ensureSQLiteTxLock("file:app.db#frag"))
	// mode=ro must stay untouched (no _txlock=immediate, no write pragmas).
	dsn, ro := prepareSQLiteDSN("file:app.db?mode=ro")
	require.True(t, ro)
	require.Equal(t, "file:app.db?mode=ro", dsn)
	// URL-encoded _txlock key should be recognized.
	dsn, ro = prepareSQLiteDSN("file:app.db?%5Ftxlock=deferred")
	require.False(t, ro)
	require.Equal(t, "file:app.db?%5Ftxlock=deferred", dsn)

	// Opening a real DB with mode=ro should succeed without SQLITE_READONLY pragma errors.
	dbPath := filepath.Join(t.TempDir(), "ro.db")
	rw, err := rawsql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = rw.Exec("CREATE TABLE x (id INTEGER PRIMARY KEY)")
	require.NoError(t, err)
	require.NoError(t, rw.Close())

	roDB, err := rawsql.Open("sqlite3", "file:"+dbPath+"?mode=ro")
	require.NoError(t, err)
	defer roDB.Close()
	var n int
	require.NoError(t, roDB.QueryRow("SELECT COUNT(*) FROM x").Scan(&n))
	require.Equal(t, 0, n)
}

func BenchmarkSQLiteContention(b *testing.B) {
	for _, mode := range []string{"deferred", "immediate"} {
		b.Run(mode, func(b *testing.B) {
			ctx := context.Background()
			dbPath := filepath.Join(b.TempDir(), "bench.db")
			db, err := rawsql.Open("sqlite3", dbPath+"?_txlock="+mode)
			require.NoError(b, err)
			defer db.Close()
			configureDBPool(db, conf.SQLiteDB, sqliteMaxOpenConns, sqliteMaxOpenConns)
			_, err = db.ExecContext(ctx, "CREATE TABLE counters (id INTEGER PRIMARY KEY, v INTEGER NOT NULL)")
			require.NoError(b, err)
			_, err = db.ExecContext(ctx, "INSERT INTO counters (id, v) VALUES (1, 0)")
			require.NoError(b, err)

			var busy, ok atomic.Int64
			b.ResetTimer()
			b.SetParallelism(4)
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					tx, berr := db.BeginTx(ctx, nil)
					if berr != nil {
						busy.Add(1)
						continue
					}
					var v int64
					if qerr := tx.QueryRowContext(ctx, "SELECT v FROM counters WHERE id = 1").Scan(&v); qerr != nil {
						_ = tx.Rollback()
						busy.Add(1)
						continue
					}
					if _, uerr := tx.ExecContext(ctx, "UPDATE counters SET v = ? WHERE id = 1", v+1); uerr != nil {
						_ = tx.Rollback()
						busy.Add(1)
						continue
					}
					if cerr := tx.Commit(); cerr != nil {
						busy.Add(1)
						continue
					}
					ok.Add(1)
				}
			})
			b.ReportMetric(float64(busy.Load()), "busy_errs")
			b.ReportMetric(float64(ok.Load()), "committed")
		})
	}
}
