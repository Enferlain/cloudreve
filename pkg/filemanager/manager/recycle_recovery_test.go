package manager

import (
	"context"
	stdsql "database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/lock"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/queue"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func openRealRecycleTestDep(t *testing.T) (context.Context, dependency.Dep, *ent.Client, *ent.User, *ent.StoragePolicy, string) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "recycle.db")
	db, err := stdsql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { _ = client.Close() })

	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(filepath.Join(tmpDir, "conf.ini"), logger)
	require.NoError(t, err)
	hasher, err := hashid.New("test-recycle-salt")
	require.NoError(t, err)

	dep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithConfigProvider(cfg),
		dependency.WithKV(cache.NewMemoStore("", logger)),
		dependency.WithLogger(logger),
		dependency.WithHashIDEncoder(hasher),
	)
	ctx := context.WithValue(context.Background(), dependency.DepCtx{}, dep)
	require.NoError(t, client.Schema.Create(ctx))

	grp, err := client.Group.Create().SetName("user").SetPermissions(&boolset.BooleanSet{}).Save(ctx)
	require.NoError(t, err)
	u, err := client.User.Create().SetEmail("rec@example.com").SetNick("rec").SetGroupID(grp.ID).Save(ctx)
	require.NoError(t, err)
	// Eager-load group edge so NewFileManager / DBFS checks work.
	u, err = client.User.Query().WithGroup().First(ctx)
	require.NoError(t, err)
	ctx = context.WithValue(ctx, inventory.UserCtx{}, u)

	storageDir := filepath.Join(tmpDir, "blobs")
	require.NoError(t, os.MkdirAll(storageDir, 0o755))
	policy, err := client.StoragePolicy.Create().
		SetName("local").SetType(string(types.PolicyTypeLocal)).
		SetDirNameRule(storageDir).SetFileNameRule("{originname}").
		SetSettings(&types.PolicySetting{}).Save(ctx)
	require.NoError(t, err)

	return ctx, dep, client, u, policy, storageDir
}

// TestExplicitEntityRecycleTaskReplaySafety runs the real ExplicitEntityRecycleTask.Do
// twice (simulating terminal StatusCompleted persist failure followed by restart replay)
// and also verifies referenced entities (reference_count > 0) are never deleted.
func TestExplicitEntityRecycleTaskReplaySafety(t *testing.T) {
	ctx, dep, client, u, policy, storageDir := openRealRecycleTestDep(t)

	livePath := filepath.Join(storageDir, "live.flac")
	stalePath := filepath.Join(storageDir, "stale.flac")
	require.NoError(t, os.WriteFile(livePath, []byte("live-data"), 0o644))
	require.NoError(t, os.WriteFile(stalePath, []byte("stale-data"), 0o644))

	liveEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(livePath).SetSize(9).
		SetReferenceCount(1).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)
	staleEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(stalePath).SetSize(10).
		SetReferenceCount(0).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)

	// Persist task row in DB as processing (simulating crash/failed terminal persist).
	stateBytes, err := json.Marshal(&ExplicitEntityRecycleTaskState{
		EntityIDs: []int{liveEnt.ID, staleEnt.ID},
	})
	require.NoError(t, err)
	tc := dep.TaskClient()
	row, err := tc.New(ctx, &inventory.TaskArgs{
		Status:       task.StatusProcessing,
		Type:         queue.ExplicitEntityRecycleTaskType,
		OwnerID:      u.ID,
		PublicState:  &types.TaskPublicState{},
		PrivateState: string(stateBytes),
	})
	require.NoError(t, err)
	row.SetUser(u)

	// First execution: stale deleted from disk & DB; live untouched.
	tk := NewExplicitEntityRecycleTaskFromModel(row)
	status, err := tk.Do(ctx)
	require.NoError(t, err)
	require.Equal(t, task.StatusCompleted, status)

	_, err = os.Stat(stalePath)
	require.True(t, os.IsNotExist(err), "stale blob must be deleted")
	_, err = client.Entity.Get(ctx, staleEnt.ID)
	require.True(t, ent.IsNotFound(err), "stale entity DB row must be removed")

	_, err = os.Stat(livePath)
	require.NoError(t, err, "live blob must never be deleted")
	gotLive, err := client.Entity.Get(ctx, liveEnt.ID)
	require.NoError(t, err)
	require.Equal(t, 1, gotLive.ReferenceCount)

	// Simulated restart replay: DB still says StatusProcessing.
	replayed := NewExplicitEntityRecycleTaskFromModel(row)
	status, err = replayed.Do(ctx)
	require.NoError(t, err)
	require.Equal(t, task.StatusCompleted, status)

	// Live blob & DB row are STILL completely intact after replay.
	_, err = os.Stat(livePath)
	require.NoError(t, err)
	gotLive, err = client.Entity.Get(ctx, liveEnt.ID)
	require.NoError(t, err)
	require.Equal(t, 1, gotLive.ReferenceCount)
}

// TestUploadSentinelCheckTaskReplaySafety executes the real UploadSentinelCheckTask.Do
// for completed uploads, mismatched session IDs, and already-removed entities.
func TestUploadSentinelCheckTaskReplaySafety(t *testing.T) {
	ctx, dep, client, u, policy, storageDir := openRealRecycleTestDep(t)
	tc := dep.TaskClient()

	runSentinel := func(entityID int, sid string, uri string) task.Status {
		uObj, err := fs.NewUriFromString(uri)
		require.NoError(t, err)
		stateBytes, err := json.Marshal(&UploadSentinelCheckTaskState{
			Session: &fs.UploadSession{
				EntityID: entityID,
				Policy:   policy,
				Props: &fs.UploadProps{
					Uri:             uObj,
					UploadSessionID: sid,
				},
			},
		})
		require.NoError(t, err)
		row, err := tc.New(ctx, &inventory.TaskArgs{
			Status:       task.StatusProcessing,
			Type:         queue.UploadSentinelCheckTaskType,
			OwnerID:      u.ID,
			PublicState:  &types.TaskPublicState{},
			PrivateState: string(stateBytes),
		})
		require.NoError(t, err)
		row.SetUser(u)
		tk := NewUploadSentinelCheckTaskFromModel(row)
		st, err := tk.Do(ctx)
		require.NoError(t, err)
		return st
	}

	origSID := uuid.Must(uuid.NewV4())
	otherSID := uuid.Must(uuid.NewV4())

	// 1. Upload already completed (UploadSessionID == nil): must NOT delete blob.
	completedPath := filepath.Join(storageDir, "completed.flac")
	require.NoError(t, os.WriteFile(completedPath, []byte("done"), 0o644))
	completedEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(completedPath).SetSize(4).
		SetReferenceCount(1).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)

	require.Equal(t, task.StatusCompleted, runSentinel(completedEnt.ID, origSID.String(), "cloudreve://my/completed.flac"))
	_, err = os.Stat(completedPath)
	require.NoError(t, err, "completed upload blob must never be deleted on sentinel replay")

	// 2. Entity owned by a DIFFERENT upload session ID: must NOT delete blob.
	otherPath := filepath.Join(storageDir, "other.flac")
	require.NoError(t, os.WriteFile(otherPath, []byte("active"), 0o644))
	otherEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(otherPath).SetSize(6).
		SetReferenceCount(1).SetUploadSessionID(otherSID).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)

	require.Equal(t, task.StatusCompleted, runSentinel(otherEnt.ID, origSID.String(), "cloudreve://my/other.flac"))
	_, err = os.Stat(otherPath)
	require.NoError(t, err, "mismatched session blob must never be deleted on sentinel replay")

	// 3. Entity already deleted by prior execution before terminal persist failed: returns Completed cleanly.
	require.Equal(t, task.StatusCompleted, runSentinel(999999, origSID.String(), "cloudreve://my/gone.flac"))

	// 4. Empty/missing Props.UploadSessionID: must abort cleanly without deleting blob.
	emptySIDPath := filepath.Join(storageDir, "empty-sid.flac")
	require.NoError(t, os.WriteFile(emptySIDPath, []byte("keep"), 0o644))
	emptySIDEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(emptySIDPath).SetSize(4).
		SetReferenceCount(1).SetUploadSessionID(origSID).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)
	require.Equal(t, task.StatusCompleted, runSentinel(emptySIDEnt.ID, "", "cloudreve://my/empty-sid.flac"))
	_, err = os.Stat(emptySIDPath)
	require.NoError(t, err, "blob must never be deleted when Props.UploadSessionID is empty")

	// 5. CancelUploadSession fails due to lock conflict on an active upload:
	// must return StatusError and NEVER fall through to d.Delete!
	lockedPath := filepath.Join(storageDir, "locked.flac")
	require.NoError(t, os.WriteFile(lockedPath, []byte("uploading"), 0o644))
	rootFolder, err := client.File.Create().
		SetName("").SetOwnerID(u.ID).SetType(int(types.FileTypeFolder)).SetStoragePoliciesID(policy.ID).Save(ctx)
	require.NoError(t, err)
	lockedFile, err := client.File.Create().
		SetName("locked.flac").SetOwnerID(u.ID).SetType(int(types.FileTypeFile)).
		SetParent(rootFolder).SetStoragePoliciesID(policy.ID).SetSize(9).Save(ctx)
	require.NoError(t, err)
	lockedEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(lockedPath).SetSize(9).
		SetReferenceCount(1).SetUploadSessionID(origSID).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, client.Entity.UpdateOne(lockedEnt).AddFile(lockedFile).Exec(ctx))
	require.NoError(t, client.File.UpdateOne(lockedFile).SetPrimaryEntity(lockedEnt.ID).Exec(ctx))

	// Hold an active upload lock on locked.flac using the shared lock system.
	lockedURI, err := fs.NewUriFromString("cloudreve://my/locked.flac")
	require.NoError(t, err)
	ns := hashid.EncodeUserID(dep.HashIDEncoder(), u.ID) + "/" + string(lockedURI.FileSystem())
	tokens, err := dep.LockSystem().Create(time.Now(), lock.LockDetails{
		Root:      lockedURI.Path(),
		Ns:        ns,
		Duration:  time.Minute,
		ZeroDepth: true,
		Owner: lock.Owner{
			Application: fs.LockApp(fs.ApplicationUpload),
			UserID:      u.ID,
		},
		Type: types.FileTypeFile,
	})
	require.NoError(t, err)
	defer func() { _ = dep.LockSystem().Unlock(time.Now(), tokens...) }()

	lockState, err := json.Marshal(&UploadSentinelCheckTaskState{
		Session: &fs.UploadSession{
			EntityID: lockedEnt.ID,
			Policy:   policy,
			Props: &fs.UploadProps{
				Uri:             lockedURI,
				UploadSessionID: origSID.String(),
			},
		},
	})
	require.NoError(t, err)
	lockTaskRow, err := tc.New(ctx, &inventory.TaskArgs{
		Status:       task.StatusProcessing,
		Type:         queue.UploadSentinelCheckTaskType,
		OwnerID:      u.ID,
		PublicState:  &types.TaskPublicState{},
		PrivateState: string(lockState),
	})
	require.NoError(t, err)
	lockTaskRow.SetUser(u)
	st, err := NewUploadSentinelCheckTaskFromModel(lockTaskRow).Do(ctx)
	require.Error(t, err, "lock conflict in CancelUploadSession must return error instead of falling through to delete")
	require.Equal(t, task.StatusError, st)
	_, err = os.Stat(lockedPath)
	require.NoError(t, err, "locked active upload blob must never be deleted by sentinel fallback")

	// 6. CancelUploadSession fails specifically because placeholder File row is missing:
	// fallback safely deletes the orphaned blob.
	orphanPath := filepath.Join(storageDir, "orphan.flac")
	require.NoError(t, os.WriteFile(orphanPath, []byte("orphan"), 0o644))
	orphanEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(orphanPath).SetSize(6).
		SetReferenceCount(0).SetUploadSessionID(origSID).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)
	require.Equal(t, task.StatusCompleted, runSentinel(orphanEnt.ID, origSID.String(), "cloudreve://my/orphan.flac"))
	_, err = os.Stat(orphanPath)
	require.True(t, os.IsNotExist(err), "orphaned blob with missing placeholder File row should be cleaned up")
}

// TestRecycleEntityBatchRechecksBeforeDelete verifies that non-force recycling
// re-reads entity state per chunk right before deleting blobs, protecting rows
// whose reference_count became > 0 or whose policy changed after the initial query.
func TestRecycleEntityBatchRechecksBeforeDelete(t *testing.T) {
	ctx, dep, client, u, policy, storageDir := openRealRecycleTestDep(t)
	fm := NewFileManager(dep, u).(*manager)

	otherPolicy, err := client.StoragePolicy.Create().
		SetName("other").SetType(string(types.PolicyTypeLocal)).
		SetDirNameRule(storageDir).SetFileNameRule("{originname}").
		SetSettings(&types.PolicySetting{}).Save(ctx)
	require.NoError(t, err)

	// 1. Entity was stale in snapshot, now re-referenced (reference_count=1) in DB.
	rerefPath := filepath.Join(storageDir, "reref.flac")
	require.NoError(t, os.WriteFile(rerefPath, []byte("reref"), 0o644))
	rerefEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(rerefPath).SetSize(5).
		SetReferenceCount(1).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)
	staleRerefCopy := *rerefEnt
	staleRerefCopy.ReferenceCount = 0

	// 2. Entity was stale in snapshot under policy, now relocated to otherPolicy in DB.
	movedPath := filepath.Join(storageDir, "moved.flac")
	require.NoError(t, os.WriteFile(movedPath, []byte("moved"), 0o644))
	movedEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(movedPath).SetSize(5).
		SetReferenceCount(0).SetStoragePolicyID(otherPolicy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)
	staleMovedCopy := *movedEnt
	staleMovedCopy.StoragePolicyEntities = policy.ID

	// 3. Entity was stale in snapshot, already deleted from DB before chunk ran.
	gonePath := filepath.Join(storageDir, "gone.flac")
	require.NoError(t, os.WriteFile(gonePath, []byte("gone"), 0o644))
	missingSnap := &ent.Entity{
		ID:                    999999,
		Source:                gonePath,
		ReferenceCount:        0,
		StoragePolicyEntities: policy.ID,
	}

	// 4. Genuinely stale entity in the same chunk must still be recycled.
	stillStalePath := filepath.Join(storageDir, "still-stale.flac")
	require.NoError(t, os.WriteFile(stillStalePath, []byte("stale"), 0o644))
	stillStaleEnt, err := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).SetSource(stillStalePath).SetSize(5).
		SetReferenceCount(0).SetStoragePolicyID(policy.ID).SetCreatedBy(u.ID).Save(ctx)
	require.NoError(t, err)

	ae := serializer.NewAggregateError()
	require.NoError(t, fm.recycleEntityBatch(ctx, false, []fs.Entity{
		fs.NewEntity(&staleRerefCopy),
		fs.NewEntity(&staleMovedCopy),
		fs.NewEntity(missingSnap),
		fs.NewEntity(stillStaleEnt),
	}, ae))
	require.NoError(t, ae.Aggregate())

	_, err = os.Stat(gonePath)
	require.NoError(t, err, "entity already absent from DB should be skipped without calling driver Delete")

	_, err = os.Stat(stillStalePath)
	require.True(t, os.IsNotExist(err), "genuinely stale entity blob in mixed chunk must still be deleted")
	_, err = client.Entity.Get(ctx, stillStaleEnt.ID)
	require.True(t, ent.IsNotFound(err), "genuinely stale entity DB row in mixed chunk must still be removed")

	_, err = os.Stat(rerefPath)
	require.NoError(t, err, "re-referenced entity blob must not be deleted")
	gotReref, err := client.Entity.Get(ctx, rerefEnt.ID)
	require.NoError(t, err)
	require.Equal(t, 1, gotReref.ReferenceCount)

	_, err = os.Stat(movedPath)
	require.NoError(t, err, "relocated entity blob must not be deleted under old policy")
	gotMoved, err := client.Entity.Get(ctx, movedEnt.ID)
	require.NoError(t, err)
	require.Equal(t, otherPolicy.ID, gotMoved.StoragePolicyEntities)
}
