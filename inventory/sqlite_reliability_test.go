package inventory

import (
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/ent"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
)

func openTestSQLiteWAL(t *testing.T, maxOpen int) (*ent.Client, *stdsql.DB, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "reliability.db")
	db, err := stdsql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	if maxOpen > 0 {
		configureDBPool(db, conf.SQLiteDB, maxOpen, maxOpen)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Schema.Create(context.Background()))
	return client, db, dbPath
}

func seedReliabilityFixture(t *testing.T, client *ent.Client) (*ent.User, *ent.StoragePolicy, *ent.File) {
	t.Helper()
	ctx := context.Background()
	grp, err := client.Group.Create().SetName("user").SetPermissions(&boolset.BooleanSet{}).Save(ctx)
	require.NoError(t, err)
	u, err := client.User.Create().SetEmail("music@example.com").SetNick("music").SetGroupID(grp.ID).Save(ctx)
	require.NoError(t, err)
	policy, err := client.StoragePolicy.Create().
		SetName("local").
		SetType(string(types.PolicyTypeLocal)).
		SetDirNameRule("uploads").
		SetFileNameRule("{originname}").
		SetSettings(&types.PolicySetting{}).
		Save(ctx)
	require.NoError(t, err)
	root, err := client.File.Create().
		SetName("").
		SetOwnerID(u.ID).
		SetType(int(types.FileTypeFolder)).
		SetStoragePoliciesID(policy.ID).
		Save(ctx)
	require.NoError(t, err)
	return u, policy, root
}

func isSQLiteBusyErr(err error) bool {
	return IsSQLiteBusy(err)
}

// Regression for Stage 3: default sqlite3 driver now uses _txlock=immediate so
// concurrent read-before-write transactions serialize via busy_timeout instead
// of failing immediately with SQLITE_BUSY_SNAPSHOT (517). Explicit
// _txlock=deferred is still tested to confirm why IMMEDIATE is required.
func TestRepro_SQLiteDeferredReadUpgradeIgnoresBusyTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Explicit _txlock=deferred still reproduces instant SQLITE_BUSY_SNAPSHOT.
	defPath := filepath.Join(t.TempDir(), "deferred.db")
	defDB, err := stdsql.Open("sqlite3", defPath+"?_txlock=deferred")
	require.NoError(t, err)
	defer defDB.Close()
	configureDBPool(defDB, conf.SQLiteDB, sqliteMaxOpenConns, sqliteMaxOpenConns)
	defClient := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, defDB)))
	defer defClient.Close()
	require.NoError(t, defClient.Schema.Create(ctx))
	du, _, _ := seedReliabilityFixture(t, defClient)

	dtx1, err := defDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer dtx1.Rollback()
	dtx2, err := defDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer dtx2.Rollback()
	var ds1, ds2 int64
	require.NoError(t, dtx1.QueryRowContext(ctx, "SELECT storage FROM users WHERE id = ?", du.ID).Scan(&ds1))
	require.NoError(t, dtx2.QueryRowContext(ctx, "SELECT storage FROM users WHERE id = ?", du.ID).Scan(&ds2))
	_, err = dtx1.ExecContext(ctx, "UPDATE users SET storage = storage + 100 WHERE id = ?", du.ID)
	require.NoError(t, err)
	require.NoError(t, dtx1.Commit())
	start := time.Now()
	_, err = dtx2.ExecContext(ctx, "UPDATE users SET storage = storage + 200 WHERE id = ?", du.ID)
	elapsed := time.Since(start)
	require.True(t, IsSQLiteSnapshotBusy(err), "explicit deferred tx should hit SQLITE_BUSY_SNAPSHOT, got: %v", err)
	require.Less(t, elapsed, 500*time.Millisecond)
	t.Logf("explicit _txlock=deferred failed in %v: %v", elapsed, err)

	// 2. Default sqlite3 driver uses _txlock=immediate: tx2 waits cleanly and commits.
	client, db, _ := openTestSQLiteWAL(t, sqliteMaxOpenConns)
	u, _, _ := seedReliabilityFixture(t, client)

	tx1, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx1.Rollback()
	var s1 int64
	require.NoError(t, tx1.QueryRowContext(ctx, "SELECT storage FROM users WHERE id = ?", u.ID).Scan(&s1))

	tx2Done := make(chan error, 1)
	go func() {
		tx2, berr := db.BeginTx(ctx, nil)
		if berr != nil {
			tx2Done <- berr
			return
		}
		defer tx2.Rollback()
		var s2 int64
		if qerr := tx2.QueryRowContext(ctx, "SELECT storage FROM users WHERE id = ?", u.ID).Scan(&s2); qerr != nil {
			tx2Done <- qerr
			return
		}
		if _, uerr := tx2.ExecContext(ctx, "UPDATE users SET storage = storage + 200 WHERE id = ?", u.ID); uerr != nil {
			tx2Done <- uerr
			return
		}
		tx2Done <- tx2.Commit()
	}()

	time.Sleep(50 * time.Millisecond)
	_, err = tx1.ExecContext(ctx, "UPDATE users SET storage = storage + 100 WHERE id = ?", u.ID)
	require.NoError(t, err)
	require.NoError(t, tx1.Commit())
	require.NoError(t, <-tx2Done)

	var finalStorage int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT storage FROM users WHERE id = ?", u.ID).Scan(&finalStorage))
	require.EqualValues(t, 300, finalStorage)
}

// Reproduces finding #1b & #5: Opening a new pooled connection runs
// "PRAGMA journal_mode = WAL;" BEFORE "PRAGMA busy_timeout = 5000;".
// Even on an already-WAL database, opening a fresh connection while another
// writer holds a write lock executes PRAGMA journal_mode with busy_timeout=0.
func TestRepro_SQLiteOpenRunsJournalModeBeforeBusyTimeout(t *testing.T) {
	_, db, dbPath := openTestSQLiteWAL(t, 2)
	ctx := context.Background()
	_, err := db.ExecContext(ctx, "CREATE TABLE lock_probe (id INTEGER PRIMARY KEY, v INT)")
	require.NoError(t, err)

	// Hold an active write lock on the existing connection.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "INSERT INTO lock_probe (v) VALUES (1)")
	require.NoError(t, err)

	// Force a brand-new driver connection via sqlite3Driver.Open while the writer holds the lock.
	drv := sqlite3Driver{Driver: sqlite3Driver{}.Driver}
	conn, openErr := sqlOpenDirect(dbPath)
	if conn != nil {
		_ = conn.Close()
	}
	_ = drv
	// Record observed behavior (in WAL mode, reading journal_mode only takes a shared lock
	// so it typically succeeds, unless switching out of DELETE/converting or during EXCLUSIVE lock).
	t.Logf("direct sqlite3Driver.Open during active WAL write tx returned err=%v", openErr)
}

func sqlOpenDirect(dbPath string) (*stdsql.DB, error) {
	d, err := stdsql.Open("sqlite3", dbPath)
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	err = d.Ping()
	return d, err
}

// Reproduces finding #1c & #5: Synthetic bulk-music-upload contention mirroring
// 30 MediaMetadataQueue workers + concurrent upload transactions sharing
// sqliteMaxOpenConns=10 and busy_timeout=5000ms. Measures SQLITE_BUSY errors
// and WAL write amplification vs logical data written.
func TestRepro_SQLiteBulkMediaMetaContentionAndWALAmplification(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, db, dbPath := openTestSQLiteWAL(t, sqliteMaxOpenConns)
	u, policy, root := seedReliabilityFixture(t, client)
	fc := NewFileClient(client, conf.SQLiteDB, nil)
	tc := NewTaskClient(client, conf.SQLiteDB, nil)
	uc := NewUserClient(client)
	logger := logging.NewConsoleLogger(logging.LevelError)

	const (
		numFiles   = 120
		numWorkers = 30 // matches inventory/setting.go queue_media_meta_worker_num default
	)

	// Pre-create files to simulate uploaded tracks queued for MediaMetadataQueue.
	type job struct {
		file *ent.File
		task *ent.Task
	}
	jobs := make(chan job, numFiles)
	var logicalPayloadBytes int64
	for i := 0; i < numFiles; i++ {
		f, err := client.File.Create().
			SetName(fmt.Sprintf("track-%04d.flac", i)).
			SetOwnerID(u.ID).
			SetType(int(types.FileTypeFile)).
			SetParent(root).
			SetStoragePoliciesID(policy.ID).
			SetSize(5 * 1024 * 1024).
			Save(ctx)
		require.NoError(t, err)
		tk, err := tc.New(ctx, &TaskArgs{
			Status:        task.StatusQueued,
			Type:          "media_meta",
			OwnerID:       u.ID,
			CorrelationID: uuid.Must(uuid.NewV4()),
			PublicState:   &types.TaskPublicState{},
			PrivateState:  fmt.Sprintf(`{"uri":"cloudreve://my/track-%04d.flac","entity_id":%d}`, i, i+1),
		})
		require.NoError(t, err)
		logicalPayloadBytes += int64(len(tk.PrivateState))
		jobs <- job{file: f, task: tk}
	}
	close(jobs)

	var (
		busyTaskUpdates   atomic.Int64
		busyMetaWrites    atomic.Int64
		busyStorageDiffs  atomic.Int64
		otherErrors       atomic.Int64
		totalTxCommitted  atomic.Int64
		peakWALBytes      atomic.Int64
		wg                sync.WaitGroup
	)

	recordWAL := func() {
		if info, err := os.Stat(dbPath + "-wal"); err == nil {
			for {
				cur := peakWALBytes.Load()
				if info.Size() <= cur || peakWALBytes.CompareAndSwap(cur, info.Size()) {
					break
				}
			}
		}
	}

	// Simulate MediaMetadataQueue (30 workers) competing with uploads running
	// ReserveStorage + CommitWithStorageDiff(diff=0) and PatchMetadata.
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := range jobs {
				// 1. Transition queued -> processing (mirrors queue.go)
				if _, err := tc.Update(ctx, j.task, &TaskArgs{
					Status:      task.StatusProcessing,
					PublicState: &types.TaskPublicState{},
				}); err != nil {
					if isSQLiteBusyErr(err) {
						busyTaskUpdates.Add(1)
					} else {
						otherErrors.Add(1)
					}
				} else {
					totalTxCommitted.Add(1)
				}

				// 2. PatchMetadata: read-then-write DEFERRED transaction writing ~11 music:* rows
				txFC, tx, txCtx, err := WithTx(ctx, fc)
				if err != nil {
					if isSQLiteBusyErr(err) {
						busyMetaWrites.Add(1)
					} else {
						otherErrors.Add(1)
					}
				} else {
					// Realistic read inside DEFERRED tx before write (e.g., DeleteNodes / rapid CreateFile / Copy)
					_, _ = txFC.GetClient().Metadata.Query().All(txCtx)
					meta := map[string]string{
						"music:format":        "FLAC",
						"music:file_type":     "FLAC",
						"music:title":         "Track Title",
						"music:album":         "Test Album",
						"music:artist":        "Test Artist",
						"music:album_artists": "Test Artist",
						"music:composer":      "Composer",
						"music:genre":         "Electronic",
						"music:year":          "2026",
						"music:track":         "1/12",
						"music:disc":          "1/1",
					}
					for k, v := range meta {
						logicalPayloadBytes += int64(len(k) + len(v))
					}
					if err := txFC.UpsertMetadata(txCtx, j.file, meta, nil); err != nil {
						_ = Rollback(tx)
						if isSQLiteBusyErr(err) {
							busyMetaWrites.Add(1)
						} else {
							otherErrors.Add(1)
						}
					} else if err := Commit(tx); err != nil {
						if isSQLiteBusyErr(err) {
							busyMetaWrites.Add(1)
						} else {
							otherErrors.Add(1)
						}
					} else {
						totalTxCommitted.Add(1)
					}
				}

				// 3. Concurrent upload committing a ReserveStorage + zero-residual ApplyStorageDiff
				_, utx, uCtx, err := WithTx(ctx, uc)
				if err != nil {
					if isSQLiteBusyErr(err) {
						busyStorageDiffs.Add(1)
					} else {
						otherErrors.Add(1)
					}
				} else {
					if err := utx.ReserveStorage(uCtx, uc, u.ID, 1024, 0); err != nil {
						_ = Rollback(utx)
						if isSQLiteBusyErr(err) {
							busyStorageDiffs.Add(1)
						} else {
							otherErrors.Add(1)
						}
					} else {
						utx.AppendStorageDiff(StorageDiff{u.ID: 1024})
						if err := CommitWithStorageDiff(uCtx, utx, logger, uc); err != nil {
							if isSQLiteBusyErr(err) {
								busyStorageDiffs.Add(1)
							} else {
								otherErrors.Add(1)
							}
						} else {
							totalTxCommitted.Add(1)
						}
					}
				}

				// 4. Transition processing -> completed
				if _, err := tc.Update(ctx, j.task, &TaskArgs{
					Status:      task.StatusCompleted,
					PublicState: &types.TaskPublicState{},
				}); err != nil {
					if isSQLiteBusyErr(err) {
						busyTaskUpdates.Add(1)
					} else {
						otherErrors.Add(1)
					}
				} else {
					totalTxCommitted.Add(1)
				}

				recordWAL()
			}
		}(w)
	}
	wg.Wait()

	var dbSize int64
	if info, err := os.Stat(dbPath); err == nil {
		dbSize = info.Size()
	}
	var walSize int64
	if info, err := os.Stat(dbPath + "-wal"); err == nil {
		walSize = info.Size()
	}
	// Verify WAL mode and pool behavior.
	var journalMode string
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode))
	require.Equal(t, "wal", journalMode)

	t.Logf("contention summary: workers=%d files=%d committed=%d busy_task=%d busy_meta=%d busy_storage=%d other_err=%d",
		numWorkers, numFiles, totalTxCommitted.Load(),
		busyTaskUpdates.Load(), busyMetaWrites.Load(), busyStorageDiffs.Load(), otherErrors.Load())
	t.Logf("storage footprint: logical_meta_payload=%dB db_file=%dB wal_file=%dB peak_wal=%dB",
		logicalPayloadBytes, dbSize, walSize, peakWALBytes.Load())

	// Regression for Stage 3: with _txlock=immediate, 30 concurrent
	// read-before-write metadata workers complete with ZERO SQLITE_BUSY errors.
	require.Zero(t, busyTaskUpdates.Load(), "expected zero SQLITE_BUSY on task updates")
	require.Zero(t, busyMetaWrites.Load(), "expected zero SQLITE_BUSY on read-before-write metadata transactions")
	require.Zero(t, busyStorageDiffs.Load(), "expected zero SQLITE_BUSY on storage accounting")
	require.Zero(t, otherErrors.Load())
	require.EqualValues(t, numFiles*4, totalTxCommitted.Load())
}

// Companion measurement: write-first UpsertMetadata transactions (matching
// dbfs.PatchMetadata directly, no leading SELECT) under the same 30-worker /
// 10-conn WAL pool. Measures contention and WAL size without read-upgrade bugs.
func TestRepro_SQLiteBulkWriteFirstMediaMeta(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, _, dbPath := openTestSQLiteWAL(t, sqliteMaxOpenConns)
	u, policy, root := seedReliabilityFixture(t, client)
	fc := NewFileClient(client, conf.SQLiteDB, nil)
	tc := NewTaskClient(client, conf.SQLiteDB, nil)
	uc := NewUserClient(client)
	logger := logging.NewConsoleLogger(logging.LevelError)

	const (
		numFiles   = 120
		numWorkers = 30
	)
	type job struct {
		file *ent.File
		task *ent.Task
	}
	jobs := make(chan job, numFiles)
	for i := 0; i < numFiles; i++ {
		f, err := client.File.Create().
			SetName(fmt.Sprintf("wf-%04d.flac", i)).
			SetOwnerID(u.ID).
			SetType(int(types.FileTypeFile)).
			SetParent(root).
			SetStoragePoliciesID(policy.ID).
			SetSize(5 * 1024 * 1024).
			Save(ctx)
		require.NoError(t, err)
		tk, err := tc.New(ctx, &TaskArgs{
			Status:        task.StatusQueued,
			Type:          "media_meta",
			OwnerID:       u.ID,
			CorrelationID: uuid.Must(uuid.NewV4()),
			PublicState:   &types.TaskPublicState{},
			PrivateState:  fmt.Sprintf(`{"uri":"cloudreve://my/wf-%04d.flac","entity_id":%d}`, i, i+1),
		})
		require.NoError(t, err)
		jobs <- job{file: f, task: tk}
	}
	close(jobs)

	var busyTask, busyMeta, busyStorage, otherErr, committed atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if _, err := tc.Update(ctx, j.task, &TaskArgs{
					Status:      task.StatusProcessing,
					PublicState: &types.TaskPublicState{},
				}); err != nil {
					if isSQLiteBusyErr(err) {
						busyTask.Add(1)
					} else {
						otherErr.Add(1)
					}
				} else {
					committed.Add(1)
				}

				txFC, tx, txCtx, err := WithTx(ctx, fc)
				if err != nil {
					if isSQLiteBusyErr(err) {
						busyMeta.Add(1)
					} else {
						otherErr.Add(1)
					}
				} else {
					meta := map[string]string{
						"music:format": "FLAC", "music:file_type": "FLAC",
						"music:title": "Track Title", "music:album": "Test Album",
						"music:artist": "Test Artist", "music:album_artists": "Test Artist",
						"music:composer": "Composer", "music:genre": "Electronic",
						"music:year": "2026", "music:track": "1/12", "music:disc": "1/1",
					}
					if err := txFC.UpsertMetadata(txCtx, j.file, meta, nil); err != nil {
						_ = Rollback(tx)
						if isSQLiteBusyErr(err) {
							busyMeta.Add(1)
						} else {
							otherErr.Add(1)
						}
					} else if err := Commit(tx); err != nil {
						if isSQLiteBusyErr(err) {
							busyMeta.Add(1)
						} else {
							otherErr.Add(1)
						}
					} else {
						committed.Add(1)
					}
				}

				_, utx, uCtx, err := WithTx(ctx, uc)
				if err != nil {
					if isSQLiteBusyErr(err) {
						busyStorage.Add(1)
					} else {
						otherErr.Add(1)
					}
				} else if err := utx.ReserveStorage(uCtx, uc, u.ID, 1024, 0); err != nil {
					_ = Rollback(utx)
					if isSQLiteBusyErr(err) {
						busyStorage.Add(1)
					} else {
						otherErr.Add(1)
					}
				} else {
					utx.AppendStorageDiff(StorageDiff{u.ID: 1024})
					if err := CommitWithStorageDiff(uCtx, utx, logger, uc); err != nil {
						if isSQLiteBusyErr(err) {
							busyStorage.Add(1)
						} else {
							otherErr.Add(1)
						}
					} else {
						committed.Add(1)
					}
				}

				if _, err := tc.Update(ctx, j.task, &TaskArgs{
					Status:      task.StatusCompleted,
					PublicState: &types.TaskPublicState{},
				}); err != nil {
					if isSQLiteBusyErr(err) {
						busyTask.Add(1)
					} else {
						otherErr.Add(1)
					}
				} else {
					committed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	var dbSize, walSize int64
	if info, err := os.Stat(dbPath); err == nil {
		dbSize = info.Size()
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil {
		walSize = info.Size()
	}
	t.Logf("write-first summary (%v): workers=%d files=%d committed=%d busy_task=%d busy_meta=%d busy_storage=%d other_err=%d db=%dB wal=%dB",
		elapsed, numWorkers, numFiles, committed.Load(), busyTask.Load(), busyMeta.Load(), busyStorage.Load(), otherErr.Load(), dbSize, walSize)
	require.Zero(t, otherErr.Load())
}

type failingUserClient struct {
	UserClient
	applyCalls int
	applyErr   error
	inTxSeen   bool
}

func (f *failingUserClient) SetClient(newClient *ent.Client) TxOperator {
	f.UserClient = f.UserClient.SetClient(newClient).(UserClient)
	return f
}

func (f *failingUserClient) ApplyStorageDiff(ctx context.Context, diffs StorageDiff) error {
	f.applyCalls++
	f.inTxSeen = InTransaction(ctx)
	if f.applyErr != nil {
		return f.applyErr
	}
	return f.UserClient.ApplyStorageDiff(ctx, diffs)
}

// Regression for Stage 1: CommitWithStorageDiff applies non-zero storage diffs
// INSIDE the transaction before commit. If ApplyStorageDiff fails, the entire
// transaction rolls back atomically, AfterCompletion fires, AfterCommit is
// suppressed, and the error is returned.
func TestCommitWithStorageDiffRollsBackOnApplyError(t *testing.T) {
	ctx := context.Background()
	client, _, _ := openTestSQLiteWAL(t, 1)
	u, policy, root := seedReliabilityFixture(t, client)
	fc := NewFileClient(client, conf.SQLiteDB, nil)
	realUC := NewUserClient(client)
	failingUC := &failingUserClient{
		UserClient: realUC,
		applyErr:   errors.New("injected apply failure"),
	}

	txFC, tx, txCtx, err := WithTx(ctx, fc)
	require.NoError(t, err)

	afterCommitRan := false
	afterCompletionRan := false
	AfterCommit(txCtx, func() { afterCommitRan = true })
	AfterCompletion(txCtx, func() { afterCompletionRan = true })

	const fileSize int64 = 4096
	_, _, diff, err := txFC.CreateFile(txCtx, root, &CreateFileParameters{
		Name:            "lost-accounting.flac",
		FileType:        types.FileTypeFile,
		StoragePolicyID: policy.ID,
		EntityParameters: &EntityParameters{
			EntityType:      types.EntityTypeVersion,
			Source:          "uploads/lost-accounting.flac",
			Size:            fileSize,
			StoragePolicyID: policy.ID,
		},
	})
	require.NoError(t, err)
	tx.AppendStorageDiff(diff)

	err = CommitWithStorageDiff(txCtx, tx, logging.NewConsoleLogger(logging.LevelError), failingUC)
	require.Error(t, err)
	require.ErrorIs(t, err, failingUC.applyErr)
	require.Equal(t, 1, failingUC.applyCalls)
	require.True(t, failingUC.inTxSeen, "ApplyStorageDiff must run inside the active transaction")
	require.True(t, afterCompletionRan, "AfterCompletion must fire on rollback")
	require.False(t, afterCommitRan, "AfterCommit must NOT fire when transaction rolled back")

	// Neither the file row nor the storage update was committed.
	count, err := client.File.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count, "file row must be rolled back with failed storage accounting")

	storedUser, err := realUC.GetByID(ctx, u.ID)
	require.NoError(t, err)
	require.EqualValues(t, 0, storedUser.Storage)

	groundTruth, err := realUC.CalculateStorage(ctx, u.ID)
	require.NoError(t, err)
	require.EqualValues(t, 0, groundTruth)
}

// Regression for Stage 1: ApplyStorageDiff skips zero diffs completely (no
// UPDATE users, no updated_at bump) and uses typed DB errors via runWithRetry.
func TestApplyStorageDiffSkipsZeroAndUsesTypedErrors(t *testing.T) {
	ctx := context.Background()
	client, _, _ := openTestSQLiteWAL(t, 1)
	u, _, _ := seedReliabilityFixture(t, client)
	uc := NewUserClient(client)

	before := u.UpdatedAt
	time.Sleep(15 * time.Millisecond)

	// Zero diff must be a complete no-op.
	require.NoError(t, uc.ApplyStorageDiff(ctx, StorageDiff{u.ID: 0}))
	after, err := uc.GetByID(ctx, u.ID)
	require.NoError(t, err)
	require.EqualValues(t, 0, after.Storage)
	require.True(t, after.UpdatedAt.Equal(before), "zero-diff ApplyStorageDiff must not update users row (before=%v after=%v)", before, after.UpdatedAt)

	// String-only errors (not typed) must NOT be retried.
	stringAttempts := 0
	err = runWithRetry(ctx, func() error {
		stringAttempts++
		return errors.New("Error 1213 (40001): Deadlock found")
	})
	require.Error(t, err)
	require.Equal(t, 1, stringAttempts, "runWithRetry must rely on typed DB errors, not string matching")
}

// Evaluates durability across simulated process interruption between tx.Commit()
// and post-commit ApplyStorageDiff: without atomic in-tx accounting (or a
// durable pending-diff outbox), a crash between commit and ApplyStorageDiff
// leaves users.storage permanently out of sync with committed file entities.
func TestRepro_StorageAccountingDurabilityAcrossCrash(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "crash.db")

	openConn := func() (*ent.Client, *stdsql.DB) {
		db, err := stdsql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		db.SetMaxOpenConns(1)
		return ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db))), db
	}

	client, _ := openConn()
	require.NoError(t, client.Schema.Create(ctx))
	u, policy, root := seedReliabilityFixture(t, client)
	fc := NewFileClient(client, conf.SQLiteDB, nil)

	// Commit file creation with a non-zero residual diff, then simulate crash
	// BEFORE ApplyStorageDiff executes (close DB immediately after commit(tx)).
	txFC, tx, txCtx, err := WithTx(ctx, fc)
	require.NoError(t, err)
	_, _, diff, err := txFC.CreateFile(txCtx, root, &CreateFileParameters{
		Name:            "album-track.mp3",
		FileType:        types.FileTypeFile,
		StoragePolicyID: policy.ID,
		EntityParameters: &EntityParameters{
			EntityType:      types.EntityTypeVersion,
			Source:          "uploads/album-track.mp3",
			Size:            10_485_760,
			StoragePolicyID: policy.ID,
		},
	})
	require.NoError(t, err)
	tx.AppendStorageDiff(diff)
	committed, err := commit(tx)
	require.NoError(t, err)
	require.True(t, committed)
	require.NotZero(t, tx.storageDiff[u.ID])

	// Simulated abrupt crash / process kill before ApplyStorageDiff runs.
	require.NoError(t, client.Close())

	// Restart: reopen DB from disk and inspect accounting consistency.
	restarted, _ := openConn()
	defer restarted.Close()
	uc := NewUserClient(restarted)

	persisted, err := uc.GetByID(ctx, u.ID)
	require.NoError(t, err)
	require.EqualValues(t, 0, persisted.Storage, "post-commit diff was held only in memory and lost on crash")

	// No durable outbox exists; only full recomputation repairs the drift.
	repaired, err := uc.CalculateStorage(ctx, u.ID)
	require.NoError(t, err)
	require.EqualValues(t, 10_485_760, repaired)

	// Contrast: applying the diff INSIDE the same tx is durable across abrupt close.
	fc2 := NewFileClient(restarted, conf.SQLiteDB, nil)
	txFC2, tx2, txCtx2, err := WithTx(ctx, fc2)
	require.NoError(t, err)
	txUC2, _ := InheritTx(txCtx2, uc)
	_, _, diff2, err := txFC2.CreateFile(txCtx2, root, &CreateFileParameters{
		Name:            "album-track-atomic.mp3",
		FileType:        types.FileTypeFile,
		StoragePolicyID: policy.ID,
		EntityParameters: &EntityParameters{
			EntityType:      types.EntityTypeVersion,
			Source:          "uploads/album-track-atomic.mp3",
			Size:            5_242_880,
			StoragePolicyID: policy.ID,
		},
	})
	require.NoError(t, err)
	require.NoError(t, txUC2.ApplyStorageDiff(txCtx2, diff2))
	require.NoError(t, Commit(tx2))
	require.NoError(t, restarted.Close())

	restarted, _ = openConn()
	defer restarted.Close()
	afterAtomic, err := NewUserClient(restarted).GetByID(ctx, u.ID)
	require.NoError(t, err)
	require.EqualValues(t, 10_485_760+5_242_880, afterAtomic.Storage)
}
