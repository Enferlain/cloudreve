package inventory

import (
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"io"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/ent"

	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestTypedDatabaseErrorClassification(t *testing.T) {
	// SQLite: *sqlite.Error (base and extended busy/locked codes)
	db, _, _ := openTestSQLiteWAL(t, 2)
	_ = db
	var busyErr error
	// Trigger a real typed *sqlite.Error via SQLITE_BUSY_SNAPSHOT on explicit deferred mode.
	ctx := context.Background()
	rawDB, err := stdsql.Open("sqlite3", t.TempDir()+"/snap.db?_txlock=deferred")
	require.NoError(t, err)
	configureDBPool(rawDB, conf.SQLiteDB, 2, 2)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, rawDB)))
	defer client.Close()
	require.NoError(t, client.Schema.Create(ctx))
	u, _, _ := seedReliabilityFixture(t, client)
	tx1, err := rawDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx1.Rollback()
	tx2, err := rawDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx2.Rollback()
	var s int64
	require.NoError(t, tx1.QueryRowContext(ctx, "SELECT storage FROM users WHERE id = ?", u.ID).Scan(&s))
	require.NoError(t, tx2.QueryRowContext(ctx, "SELECT storage FROM users WHERE id = ?", u.ID).Scan(&s))
	_, err = tx1.ExecContext(ctx, "UPDATE users SET storage = storage + 1 WHERE id = ?", u.ID)
	require.NoError(t, err)
	require.NoError(t, tx1.Commit())
	_, busyErr = tx2.ExecContext(ctx, "UPDATE users SET storage = storage + 1 WHERE id = ?", u.ID)
	require.Error(t, busyErr)

	var se *sqlite.Error
	require.True(t, errors.As(busyErr, &se))
	require.Equal(t, sqlite3.SQLITE_BUSY_SNAPSHOT, se.Code())
	require.True(t, IsSQLiteBusy(busyErr))
	require.True(t, IsSQLiteSnapshotBusy(busyErr))
	require.True(t, IsRetryableWriteError(busyErr))
	require.True(t, IsRetryableWriteError(fmt.Errorf("wrapped: %w", busyErr)))

	// PostgreSQL: *pq.Error
	require.True(t, IsRetryableWriteError(&pq.Error{Code: "40P01"}))
	require.True(t, IsRetryableWriteError(&pq.Error{Code: "40001"}))
	require.True(t, IsRetryableWriteError(&pq.Error{Code: "55P03"}))
	require.False(t, IsRetryableWriteError(&pq.Error{Code: "23505"})) // unique violation

	// MySQL: *mysql.MySQLError
	require.True(t, IsRetryableWriteError(&mysql.MySQLError{Number: 1213}))
	require.True(t, IsRetryableWriteError(&mysql.MySQLError{Number: 1205}))
	require.False(t, IsRetryableWriteError(&mysql.MySQLError{Number: 1062})) // duplicate key

	// Ambiguous or non-retryable errors must NEVER be retried.
	require.False(t, IsRetryableWriteError(io.EOF))
	require.False(t, IsRetryableWriteError(io.ErrUnexpectedEOF))
	require.False(t, IsRetryableWriteError(context.Canceled))
	require.False(t, IsRetryableWriteError(context.DeadlineExceeded))
	require.False(t, IsRetryableWriteError(errors.New("database is locked (5) (SQLITE_BUSY)")))
	require.False(t, IsRetryableWriteError(errors.New("Error 1213: deadlock")))
}

func TestRunWithRetryRespectsContextAndStopsOnAmbiguousError(t *testing.T) {
	// Retries typed PG deadlock until success.
	attempts := 0
	err := runWithRetry(context.Background(), func() error {
		attempts++
		if attempts < 3 {
			return &pq.Error{Code: "40P01"}
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 3, attempts)

	// Does NOT retry ambiguous EOF.
	attempts = 0
	err = runWithRetry(context.Background(), func() error {
		attempts++
		return io.ErrUnexpectedEOF
	})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Equal(t, 1, attempts)

	// Cancels backoff promptly when ctx is canceled.
	ctx, cancel := context.WithCancel(context.Background())
	attempts = 0
	err = runWithRetry(ctx, func() error {
		attempts++
		cancel()
		return &mysql.MySQLError{Number: 1213}
	})
	require.Error(t, err)
	require.Equal(t, 1, attempts)
}

func TestStorageDiffNonZeroOrderingAndNetting(t *testing.T) {
	diff := StorageDiff{5: 100, 2: 0, 9: -50}
	diff.Merge(StorageDiff{5: -100, 3: 42, 7: 0})

	// User 5 netted to zero and should be dropped; users 3 and 9 remain sorted.
	require.Equal(t, []int{3, 9}, diff.NonZeroUserIDs())
	_, exists := diff[5]
	require.False(t, exists)
	require.EqualValues(t, 42, diff[3])
	require.EqualValues(t, -50, diff[9])

	var nilDiff StorageDiff
	nilDiff.Merge(StorageDiff{1: 0})
	require.Empty(t, nilDiff.NonZeroUserIDs())
	nilDiff.Merge(StorageDiff{4: 10})
	require.Equal(t, []int{4}, nilDiff.NonZeroUserIDs())
}

func TestCommitWithStorageDiffZeroNetSkipsUserClientAndMultiUserAtomic(t *testing.T) {
	ctx := context.Background()
	client, _, _ := openTestSQLiteWAL(t, 1)
	grp, err := client.Group.Create().SetName("user").SetPermissions(&boolset.BooleanSet{}).Save(ctx)
	require.NoError(t, err)
	u1, err := client.User.Create().SetEmail("u1@example.com").SetNick("u1").SetGroupID(grp.ID).Save(ctx)
	require.NoError(t, err)
	u2, err := client.User.Create().SetEmail("u2@example.com").SetNick("u2").SetGroupID(grp.ID).Save(ctx)
	require.NoError(t, err)

	uc := NewUserClient(client)
	logger := logging.NewConsoleLogger(logging.LevelError)

	// 1. ReserveStorage + matching positive diff nets to zero: ApplyStorageDiff never called.
	spy := &failingUserClient{UserClient: uc}
	_, tx, txCtx, err := WithTx(ctx, uc)
	require.NoError(t, err)
	require.NoError(t, tx.ReserveStorage(txCtx, uc, u1.ID, 512, 0))
	tx.AppendStorageDiff(StorageDiff{u1.ID: 512})
	require.NoError(t, CommitWithStorageDiff(txCtx, tx, logger, spy))
	require.Equal(t, 0, spy.applyCalls)

	got1, err := uc.GetByID(ctx, u1.ID)
	require.NoError(t, err)
	require.EqualValues(t, 512, got1.Storage)

	// 2. Non-zero multi-user residual diff commits atomically inside tx.
	_, tx2, txCtx2, err := WithTx(ctx, uc)
	require.NoError(t, err)
	tx2.AppendStorageDiff(StorageDiff{u2.ID: 200, u1.ID: -12})
	require.NoError(t, CommitWithStorageDiff(txCtx2, tx2, logger, uc))

	got1, err = uc.GetByID(ctx, u1.ID)
	require.NoError(t, err)
	got2, err := uc.GetByID(ctx, u2.ID)
	require.NoError(t, err)
	require.EqualValues(t, 500, got1.Storage)
	require.EqualValues(t, 200, got2.Storage)

	// 3. RemoveStaleEntities with no stale rows returns empty StorageDiff.
	policy, err := client.StoragePolicy.Create().
		SetName("local").SetType(string(types.PolicyTypeLocal)).
		SetDirNameRule("uploads").SetFileNameRule("{originname}").
		SetSettings(&types.PolicySetting{}).Save(ctx)
	require.NoError(t, err)
	f, err := client.File.Create().
		SetName("a.mp3").SetOwnerID(u1.ID).SetType(int(types.FileTypeFile)).
		SetStoragePoliciesID(policy.ID).Save(ctx)
	require.NoError(t, err)
	f, err = client.File.Query().Where().WithEntities().First(ctx)
	require.NoError(t, err)
	staleDiff, err := NewFileClient(client, conf.SQLiteDB, nil).RemoveStaleEntities(ctx, f)
	require.NoError(t, err)
	require.Empty(t, staleDiff.NonZeroUserIDs())
}
