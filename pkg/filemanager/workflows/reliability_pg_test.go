package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/aclentry"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	enttask "github.com/cloudreve/Cloudreve/v4/ent/task"
	entuser "github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs/dbfs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/lock"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
)

func seedReliabilityUser(t *testing.T, ctx context.Context, client *ent.Client, policy *ent.StoragePolicy, group *ent.Group, emailPrefix string) *ent.User {
	t.Helper()
	u := client.User.Create().
		SetEmail(emailPrefix + "@example.com").
		SetNick(emailPrefix).
		SetGroup(group).
		SaveX(ctx)
	u = client.User.Query().Where(entuser.ID(u.ID)).WithGroup().OnlyX(ctx)
	client.File.Create().
		SetName(inventory.RootFolderName).
		SetType(int(types.FileTypeFolder)).
		SetOwner(u).
		SetStoragePolicies(policy).
		SaveX(ctx)
	return u
}

func TestDestructiveOverwriteSafetyPostgres(t *testing.T) {
	ctx, dep, client, _, _ := openLifecyclePG(t)
	hasher := dep.HashIDEncoder()
	suffix := uuid.Must(uuid.NewV4()).String()[:8]

	policy := client.StoragePolicy.Create().
		SetName("safe-local-" + suffix).
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("safe/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 10}).
		SaveX(ctx)
	group := client.Group.Create().
		SetName("safe-grp-" + suffix).
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(250).
		SetStoragePolicies(policy).
		SaveX(ctx)
	alice := seedReliabilityUser(t, ctx, client, policy, group, "safe-alice-"+suffix)
	aCtx := context.WithValue(ctx, inventory.UserCtx{}, alice)
	owCtx := context.WithValue(aCtx, dbfs.MoveConflictCtxKey{}, dbfs.MoveConflictOverwrite)
	fm := manager.NewFileManager(dep, alice)
	defer fm.Recycle()
	base := fs.NewMyUri(hashid.EncodeUserID(hasher, alice.ID))
	mkURI := func(p string) *fs.URI {
		if p == "" {
			u, err := fs.NewUriFromString(base)
			require.NoError(t, err)
			return u
		}
		u, err := fs.NewUriFromString(base + "/" + p)
		require.NoError(t, err)
		return u
	}
	upload := func(uri *fs.URI, data []byte) fs.File {
		s, err := fm.PrepareUpload(aCtx, &fs.UploadRequest{
			Props: &fs.UploadProps{
				Uri:             uri,
				Size:            int64(len(data)),
				Hash:            sha256Hex(data),
				UploadSessionID: uuid.Must(uuid.NewV4()).String(),
				ExpireAt:        time.Now().Add(time.Hour),
			},
		})
		require.NoError(t, err)
		require.NoError(t, fm.Upload(aCtx, &fs.UploadRequest{
			File:  io.NopCloser(bytes.NewReader(data)),
			Props: s.Props.Copy(),
			Mode:  fs.ModeOverwrite,
		}, s.Policy, s))
		f, err := fm.CompleteUpload(aCtx, s)
		require.NoError(t, err)
		return f
	}

	// 1. Same-file move & copy overwrite MUST NEVER delete the source file.
	soloURI := mkURI("solo.txt")
	soloData := []byte("KEEP-ME-SAFE-SOLO")
	solo := upload(soloURI, soloData)
	err := fm.MoveOrCopy(owCtx, []*fs.URI{soloURI}, mkURI(""), false)
	require.Error(t, err)
	gotSolo, err := fm.Get(aCtx, soloURI, dbfs.WithFileEntities())
	require.NoError(t, err)
	require.Equal(t, solo.ID(), gotSolo.ID())
	require.Equal(t, soloData, readAllEntityBytes(t, aCtx, fm, gotSolo.PrimaryEntityID()))

	err = fm.MoveOrCopy(owCtx, []*fs.URI{soloURI}, mkURI(""), true)
	require.Error(t, err)
	gotSolo, err = fm.Get(aCtx, soloURI, dbfs.WithFileEntities())
	require.NoError(t, err)
	require.Equal(t, soloData, readAllEntityBytes(t, aCtx, fm, gotSolo.PrimaryEntityID()))

	// 2. Copy overwrite failing on quota MUST roll back and preserve destination bytes & quota.
	_, err = fm.Create(aCtx, mkURI("src"), types.FileTypeFolder)
	require.NoError(t, err)
	_, err = fm.Create(aCtx, mkURI("dst"), types.FileTypeFolder)
	require.NoError(t, err)
	origBytes := bytes.Repeat([]byte("O"), 100)
	bigBytes := bytes.Repeat([]byte("B"), 130) // 17+100+130 = 247 <= 250; copy needs +30 net? Use second file:
	origFile := upload(mkURI("dst/keep.txt"), origBytes)
	_ = upload(mkURI("src/keep.txt"), bigBytes)
	// Add 3 bytes so max=250: orig(100)+big(130)+solo(17)=247. Replace big with another? Simpler: check exact quota with 100B vs 100B vs failure.
	// Here replacing orig(100) with big(130) leaves net +30 -> 277 > 250 -> MUST FAIL and roll back!
	err = fm.MoveOrCopy(owCtx, []*fs.URI{mkURI("src/keep.txt")}, mkURI("dst"), true)
	require.Error(t, err)
	dstAfter, err := fm.Get(aCtx, mkURI("dst/keep.txt"), dbfs.WithFileEntities())
	require.NoError(t, err, "failed copy overwrite must preserve original destination")
	require.Equal(t, origFile.ID(), dstAfter.ID())
	require.Equal(t, origBytes, readAllEntityBytes(t, aCtx, fm, dstAfter.PrimaryEntityID()))
	require.Equal(t, int64(len(soloData)+len(origBytes)+len(bigBytes)), client.User.GetX(ctx, alice.ID).Storage)

	// 3. Nested folder overwrite failing on competing lock MUST preserve dst/sub/family.jpg.
	_, err = fm.Create(aCtx, mkURI("src/sub"), types.FileTypeFolder)
	require.NoError(t, err)
	_, err = fm.Create(aCtx, mkURI("dst/sub"), types.FileTypeFolder)
	require.NoError(t, err)
	familyBytes := []byte("FAMILY")
	// Note quota 250 is nearly full (247), bump group quota and refresh fm/ctx for nested folder setup.
	client.Group.UpdateOneID(group.ID).SetMaxStorage(1 << 20).ExecX(ctx)
	alice = client.User.Query().Where(entuser.ID(alice.ID)).WithGroup().OnlyX(ctx)
	aCtx = context.WithValue(ctx, inventory.UserCtx{}, alice)
	owCtx = context.WithValue(aCtx, dbfs.MoveConflictCtxKey{}, dbfs.MoveConflictOverwrite)
	fm = manager.NewFileManager(dep, alice)
	defer fm.Recycle()
	fam := upload(mkURI("dst/sub/family.jpg"), familyBytes)
	_ = upload(mkURI("src/sub/new.jpg"), []byte("NEW"))
	subSrcFile, err := fm.Get(aCtx, mkURI("src/sub"))
	require.NoError(t, err)
	_, err = dep.LockSystem().Create(time.Now(), lock.LockDetails{
		Root:      subSrcFile.Uri(true).Path(),
		Ns:        hashid.EncodeUserID(hasher, alice.ID) + "/my",
		Duration:  time.Hour,
		ZeroDepth: true,
		Owner:     lock.Owner{UserID: alice.ID + 999, Application: lock.Application{Type: "other-app"}},
	})
	require.NoError(t, err)
	err = fm.MoveOrCopy(owCtx, []*fs.URI{mkURI("src/sub")}, mkURI("dst"), false)
	require.Error(t, err)
	famAfter, err := fm.Get(aCtx, mkURI("dst/sub/family.jpg"), dbfs.WithFileEntities())
	require.NoError(t, err, "lock conflict must preserve nested destination folder and files")
	require.Equal(t, fam.ID(), famAfter.ID())
	require.Equal(t, familyBytes, readAllEntityBytes(t, aCtx, fm, famAfter.PrimaryEntityID()))

	// 4. Trash restore conflict preserves both newer file and trashed item.
	solo2URI := mkURI("trashme.txt")
	solo2 := upload(solo2URI, []byte("TRASHED-ORIG"))
	require.NoError(t, fm.Delete(aCtx, []*fs.URI{solo2URI}))
	newerBytes := []byte("NEWER-LIVE")
	newer := upload(solo2URI, newerBytes)
	trashedName := client.File.GetX(ctx, solo2.ID()).Name
	trashURI, err := fs.NewUriFromString("cloudreve://trash/" + trashedName)
	require.NoError(t, err)
	require.Error(t, fm.Restore(aCtx, trashURI))
	stillNewer, err := fm.Get(aCtx, solo2URI, dbfs.WithFileEntities())
	require.NoError(t, err)
	require.Equal(t, newer.ID(), stillNewer.ID())
	require.Equal(t, newerBytes, readAllEntityBytes(t, aCtx, fm, stillNewer.PrimaryEntityID()))
}

func TestUploadHashVerificationAndRetryableFinalizationPostgres(t *testing.T) {
	ctx, dep, client, _, _ := openLifecyclePG(t)
	hasher := dep.HashIDEncoder()
	suffix := uuid.Must(uuid.NewV4()).String()[:8]

	policy := client.StoragePolicy.Create().
		SetName("ver-local-" + suffix).
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("ver/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 10}).
		SaveX(ctx)
	group := client.Group.Create().
		SetName("ver-grp-" + suffix).
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1 << 20).
		SetStoragePolicies(policy).
		SaveX(ctx)
	alice := seedReliabilityUser(t, ctx, client, policy, group, "ver-alice-"+suffix)
	aCtx := context.WithValue(ctx, inventory.UserCtx{}, alice)
	fm := manager.NewFileManager(dep, alice)
	defer fm.Recycle()
	base := fs.NewMyUri(hashid.EncodeUserID(hasher, alice.ID))
	mkURI := func(p string) *fs.URI {
		u, err := fs.NewUriFromString(base + "/" + p)
		require.NoError(t, err)
		return u
	}

	// 1. Mismatched client-asserted hash MUST be rejected at completion.
	realBytes := []byte("REAL-BYTES")
	fakeHash := sha256Hex([]byte("FAKE-BYTES"))
	sBad, err := fm.PrepareUpload(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             mkURI("bad.bin"),
			Size:            int64(len(realBytes)),
			Hash:            fakeHash,
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.NoError(t, fm.Upload(aCtx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(realBytes)),
		Props: sBad.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, sBad.Policy, sBad))
	_, err = fm.CompleteUpload(aCtx, sBad)
	require.Error(t, err, "hash mismatch must reject upload completion")
	_, findErr := dep.FileClient().FindEntityByHash(aCtx, fakeHash, int64(len(realBytes)), alice.ID, false)
	require.True(t, ent.IsNotFound(findErr), "mismatched entity must never be dedup-eligible")

	// 2. Legacy unverified entity MUST NOT be eligible for rapid upload.
	legBlob := t.TempDir() + "/legacy.bin"
	legData := []byte("LEGACY-DATA-1234")
	legHash := sha256Hex(legData)
	require.NoError(t, os.WriteFile(legBlob, legData, 0o644))
	client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource(legBlob).
		SetSize(int64(len(legData))).
		SetHash(legHash).
		SetReferenceCount(1).
		SetCreatedBy(alice.ID).
		SetStoragePolicyEntities(policy.ID).
		SaveX(ctx)
	sLeg, err := fm.PrepareUpload(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             mkURI("after-legacy.bin"),
			Size:            int64(len(legData)),
			Hash:            legHash,
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.False(t, sLeg.Props.RapidUploaded, "legacy unverified hash must not trigger dedup")
	require.NoError(t, fm.Upload(aCtx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(legData)),
		Props: sLeg.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, sLeg.Policy, sLeg))
	verifiedFile, err := fm.CompleteUpload(aCtx, sLeg)
	require.NoError(t, err)
	verEnt := client.Entity.GetX(ctx, verifiedFile.PrimaryEntityID())
	require.NotNil(t, verEnt.Props)
	require.True(t, verEnt.Props.HashVerified)

	// Subsequent identical upload by same owner now dedups safely.
	sRapid, err := fm.PrepareUpload(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             mkURI("rapid.bin"),
			Size:            int64(len(legData)),
			Hash:            legHash,
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.True(t, sRapid.Props.RapidUploaded)
	require.Equal(t, verEnt.ID, sRapid.EntityID)

	// 3. Finalization retry after failed CompleteUpload MUST re-attempt completion.
	twoChunk := bytes.Repeat([]byte("Q"), 20)
	cred, err := fm.CreateUploadSession(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:  mkURI("retry.bin"),
			Size: int64(len(twoChunk)),
			Hash: sha256Hex([]byte("WRONG-HASH-TRIGGERS-FAILURE")),
		},
	})
	require.NoError(t, err)
	rawSess, ok := dep.KV().Get(manager.UploadSessionCachePrefix + cred.SessionID)
	require.True(t, ok)
	sess := rawSess.(fs.UploadSession)
	require.NoError(t, fm.Upload(aCtx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(twoChunk)),
		Props: sess.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, sess.Policy, &sess))
	all0, err := fm.MarkChunkUploaded(aCtx, &sess, 0)
	require.NoError(t, err)
	require.False(t, all0)
	all1, err := fm.MarkChunkUploaded(aCtx, &sess, 1)
	require.NoError(t, err)
	require.True(t, all1)

	// Duplicate chunk while Finalizing=true does not race a second CompleteUpload.
	allDup, err := fm.MarkChunkUploaded(aCtx, &sess, 1)
	require.NoError(t, err)
	require.False(t, allDup)

	// CompleteUpload fails on hash mismatch -> MUST release Finalizing=false in KV.
	_, err = fm.CompleteUpload(aCtx, &sess)
	require.Error(t, err)
	all1Retry, err := fm.MarkChunkUploaded(aCtx, &sess, 1)
	require.NoError(t, err)
	require.True(t, all1Retry, "failed CompleteUpload must leave session retryable")
}

func TestConcurrentCopyQuotaAndOverwriteRecyclePostgres(t *testing.T) {
	ctx, dep, client, _, _ := openLifecyclePG(t)
	hasher := dep.HashIDEncoder()
	suffix := uuid.Must(uuid.NewV4()).String()[:8]

	policy := client.StoragePolicy.Create().
		SetName("quota-local-" + suffix).
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("quota/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 1024}).
		SaveX(ctx)
	// Max storage allows 1 source (60B) + 1 copy (60B) = 120B, NOT 2 copies (180B).
	group := client.Group.Create().
		SetName("quota-grp-" + suffix).
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(120).
		SetStoragePolicies(policy).
		SaveX(ctx)
	alice := seedReliabilityUser(t, ctx, client, policy, group, "quota-alice-"+suffix)
	aCtx := context.WithValue(ctx, inventory.UserCtx{}, alice)
	fm := manager.NewFileManager(dep, alice)
	defer fm.Recycle()
	base := fs.NewMyUri(hashid.EncodeUserID(hasher, alice.ID))
	mkURI := func(p string) *fs.URI {
		u, err := fs.NewUriFromString(base + "/" + p)
		require.NoError(t, err)
		return u
	}
	upload := func(uri *fs.URI, data []byte, mtime time.Time) fs.File {
		s, err := fm.PrepareUpload(aCtx, &fs.UploadRequest{
			Props: &fs.UploadProps{
				Uri:                  uri,
				Size:                 int64(len(data)),
				Hash:                 sha256Hex(data),
				LastModified:         &mtime,
				LastModifiedIsSource: true,
				UploadSessionID:      uuid.Must(uuid.NewV4()).String(),
				ExpireAt:             time.Now().Add(time.Hour),
			},
		})
		require.NoError(t, err)
		require.NoError(t, fm.Upload(aCtx, &fs.UploadRequest{
			File:  io.NopCloser(bytes.NewReader(data)),
			Props: s.Props.Copy(),
			Mode:  fs.ModeOverwrite,
		}, s.Policy, s))
		f, err := fm.CompleteUpload(aCtx, s)
		require.NoError(t, err)
		return f
	}

	_, err := fm.Create(aCtx, mkURI("d1"), types.FileTypeFolder)
	require.NoError(t, err)
	_, err = fm.Create(aCtx, mkURI("d2"), types.FileTypeFolder)
	require.NoError(t, err)
	srcData := bytes.Repeat([]byte("C"), 60)
	srcTS := time.Date(2023, 5, 1, 12, 0, 0, 0, time.UTC)
	_ = upload(mkURI("src.bin"), srcData, srcTS)

	// 1. Concurrent copies against finite quota on PostgreSQL READ COMMITTED:
	// exactly one MUST succeed and one MUST fail with ErrInsufficientCapacity.
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, dst := range []string{"d1", "d2"} {
		wg.Add(1)
		go func(idx int, dstName string) {
			defer wg.Done()
			userCopy := client.User.Query().Where(entuser.ID(alice.ID)).WithGroup().OnlyX(ctx)
			gCtx := context.WithValue(ctx, inventory.UserCtx{}, userCopy)
			gFM := manager.NewFileManager(dep, userCopy)
			defer gFM.Recycle()
			<-start
			errs[idx] = gFM.MoveOrCopy(gCtx, []*fs.URI{mkURI("src.bin")}, mkURI(dstName), true)
		}(i, dst)
	}
	close(start)
	wg.Wait()

	successes := 0
	failures := 0
	for _, e := range errs {
		if e == nil {
			successes++
		} else {
			require.ErrorIs(t, e, fs.ErrInsufficientCapacity)
			failures++
		}
	}
	require.Equal(t, 1, successes, "exactly one concurrent copy must fit within quota")
	require.Equal(t, 1, failures, "competing concurrent copy must fail quota atomically")
	require.Equal(t, int64(120), client.User.GetX(ctx, alice.ID).Storage)

	// 2. Committed overwrite queues recycling of stale entity; recycling removes
	// DB row and physical blob while preserving replacement file & timestamp.
	client.Group.UpdateOneID(group.ID).SetMaxStorage(1 << 20).ExecX(ctx)
	alice = client.User.Query().Where(entuser.ID(alice.ID)).WithGroup().OnlyX(ctx)
	aCtx = context.WithValue(ctx, inventory.UserCtx{}, alice)
	owCtx := context.WithValue(aCtx, dbfs.MoveConflictCtxKey{}, dbfs.MoveConflictOverwrite)
	fm = manager.NewFileManager(dep, alice)
	defer fm.Recycle()

	_, err = fm.Create(aCtx, mkURI("ov_src"), types.FileTypeFolder)
	require.NoError(t, err)
	_, err = fm.Create(aCtx, mkURI("ov_dst"), types.FileTypeFolder)
	require.NoError(t, err)

	oldData := []byte("OLD-UNIQUE-PAYLOAD-TO-RECYCLE")
	newData := []byte("NEW-REPLACEMENT-PAYLOAD")
	newTS := time.Date(2024, 9, 15, 8, 30, 0, 0, time.UTC)
	oldFile := upload(mkURI("ov_dst/target.txt"), oldData, time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC))
	oldEntID := oldFile.PrimaryEntityID()
	oldEntPath := client.Entity.GetX(ctx, oldEntID).Source
	_ = upload(mkURI("ov_src/target.txt"), newData, newTS)

	_, err = os.Stat(oldEntPath)
	require.NoError(t, err, "old blob must exist before overwrite recycle")

	require.NoError(t, fm.MoveOrCopy(owCtx, []*fs.URI{mkURI("ov_src/target.txt")}, mkURI("ov_dst"), false))
	oldEntAfter := client.Entity.GetX(ctx, oldEntID)
	require.Equal(t, 0, oldEntAfter.ReferenceCount, "overwritten entity refcount must drop to 0")

	require.NoError(t, fm.RecycleEntities(aCtx, false, oldEntID))
	_, getErr := client.Entity.Get(ctx, oldEntID)
	require.True(t, ent.IsNotFound(getErr), "recycled entity row must be removed")
	_, statErr := os.Stat(oldEntPath)
	require.True(t, os.IsNotExist(statErr), "recycled physical blob must be deleted from disk")

	finalFile, err := fm.Get(aCtx, mkURI("ov_dst/target.txt"), dbfs.WithFileEntities())
	require.NoError(t, err)
	require.Equal(t, newData, readAllEntityBytes(t, aCtx, fm, finalFile.PrimaryEntityID()))
	require.Equal(t, newTS.Unix(), finalFile.UpdatedAt().Unix())
}

func TestUploadCrashRecoveryAndOverwriteCancelPostgres(t *testing.T) {
	ctx, dep, client, _, _ := openLifecyclePG(t)
	hasher := dep.HashIDEncoder()
	suffix := uuid.Must(uuid.NewV4()).String()[:8]

	policy := client.StoragePolicy.Create().
		SetName("recov-local-" + suffix).
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("recov/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 10}).
		SaveX(ctx)
	group := client.Group.Create().
		SetName("recov-grp-" + suffix).
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1 << 20).
		SetStoragePolicies(policy).
		SaveX(ctx)
	alice := seedReliabilityUser(t, ctx, client, policy, group, "recov-alice-"+suffix)
	aCtx := context.WithValue(ctx, inventory.UserCtx{}, alice)
	fm := manager.NewFileManager(dep, alice)
	defer fm.Recycle()
	base := fs.NewMyUri(hashid.EncodeUserID(hasher, alice.ID))
	mkURI := func(p string) *fs.URI {
		u, err := fs.NewUriFromString(base + "/" + p)
		require.NoError(t, err)
		return u
	}

	// 1. Stale Finalizing lease (simulated crash/restart persisted in KV) MUST
	// be reclaimable for both MarkChunkUploaded and MarkRangeUploaded, and
	// post-commit CompleteUpload retries after lost response MUST succeed
	// without ErrLockExpired.
	payload := bytes.Repeat([]byte("R"), 20)
	cred, err := fm.CreateUploadSession(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:  mkURI("recover-chunk.bin"),
			Size: int64(len(payload)),
			Hash: sha256Hex(payload),
		},
	})
	require.NoError(t, err)
	rawSess, ok := dep.KV().Get(manager.UploadSessionCachePrefix + cred.SessionID)
	require.True(t, ok)
	sess := rawSess.(fs.UploadSession)
	require.NoError(t, fm.Upload(aCtx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(payload)),
		Props: sess.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, sess.Policy, &sess))
	_, err = fm.MarkChunkUploaded(aCtx, &sess, 0)
	require.NoError(t, err)

	// Simulate an active Finalizing claim (e.g. concurrent worker): duplicate
	// final chunk MUST NOT claim completion again.
	all1, err := fm.MarkChunkUploaded(aCtx, &sess, 1)
	require.NoError(t, err)
	require.True(t, all1)
	dupActive, err := fm.MarkChunkUploaded(aCtx, &sess, 1)
	require.NoError(t, err)
	require.False(t, dupActive)
	rawMid, ok := dep.KV().Get(manager.UploadSessionCachePrefix + cred.SessionID)
	require.True(t, ok)
	midSess := rawMid.(fs.UploadSession)
	require.True(t, midSess.Finalizing)
	require.False(t, midSess.Completed)

	// Simulate server crash leaving Finalizing=true with an expired lease.
	midSess.FinalizingAt = time.Now().Add(-10 * time.Minute)
	require.NoError(t, dep.KV().Set(manager.UploadSessionCachePrefix+cred.SessionID, midSess, 3600))
	reclaimed, err := fm.MarkChunkUploaded(aCtx, &sess, 1)
	require.NoError(t, err)
	require.True(t, reclaimed, "expired Finalizing lease must be reclaimable after crash/restart")

	// CompleteUpload succeeds and unlocks LockToken.
	committed, err := fm.CompleteUpload(aCtx, &sess)
	require.NoError(t, err)
	require.Equal(t, payload, readAllEntityBytes(t, aCtx, fm, committed.PrimaryEntityID()))

	// Lost HTTP response retry: CompleteUpload called again with released LockToken
	// MUST return the committed file cleanly instead of ErrLockExpired.
	retryFile, err := fm.CompleteUpload(aCtx, &sess)
	require.NoError(t, err, "post-commit retry with released lock must be idempotent")
	require.Equal(t, committed.ID(), retryFile.ID())

	// Same expired-lease recovery check for MarkRangeUploaded (distinct payload
	// so it does not rapid-upload against recover-chunk.bin).
	rangePayload := bytes.Repeat([]byte("S"), 20)
	rCred, err := fm.CreateUploadSession(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:  mkURI("recover-range.bin"),
			Size: int64(len(rangePayload)),
			Hash: sha256Hex(rangePayload),
		},
	})
	require.NoError(t, err)
	rawR, ok := dep.KV().Get(manager.UploadSessionCachePrefix + rCred.SessionID)
	require.True(t, ok)
	rSess := rawR.(fs.UploadSession)
	require.NoError(t, fm.Upload(aCtx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(rangePayload)),
		Props: rSess.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, rSess.Policy, &rSess))
	allR0, err := fm.MarkRangeUploaded(aCtx, &rSess, 0, 10)
	require.NoError(t, err)
	require.False(t, allR0)
	allR1, err := fm.MarkRangeUploaded(aCtx, &rSess, 10, 10)
	require.NoError(t, err)
	require.True(t, allR1)
	rawRMid, ok := dep.KV().Get(manager.UploadSessionCachePrefix + rCred.SessionID)
	require.True(t, ok)
	rMid := rawRMid.(fs.UploadSession)
	// Legacy zero FinalizingAt with Finalizing=true must also be reclaimable.
	rMid.FinalizingAt = time.Time{}
	require.NoError(t, dep.KV().Set(manager.UploadSessionCachePrefix+rCred.SessionID, rMid, 3600))
	reclaimedR, err := fm.MarkRangeUploaded(aCtx, &rSess, 10, 10)
	require.NoError(t, err)
	require.True(t, reclaimedR, "legacy zero-timestamp Finalizing must be reclaimable for ranged PUT")
	rDone, err := fm.CompleteUpload(aCtx, &rSess)
	require.NoError(t, err)
	require.Equal(t, rangePayload, readAllEntityBytes(t, aCtx, fm, rDone.PrimaryEntityID()))

	// 2. Cancelled overwrite upload MUST preserve previous version, bytes,
	// timestamp, refcount, and release temporary quota reservation.
	origData := []byte("ORIGINAL-VERSION-V1")
	origTS := time.Date(2022, 6, 15, 10, 20, 30, 0, time.UTC)
	v1URI := mkURI("versioned.txt")
	sV1, err := fm.PrepareUpload(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:                  v1URI,
			Size:                 int64(len(origData)),
			Hash:                 sha256Hex(origData),
			LastModified:         &origTS,
			LastModifiedIsSource: true,
			UploadSessionID:      uuid.Must(uuid.NewV4()).String(),
			ExpireAt:             time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.NoError(t, fm.Upload(aCtx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(origData)),
		Props: sV1.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, sV1.Policy, sV1))
	v1, err := fm.CompleteUpload(aCtx, sV1)
	require.NoError(t, err)
	storageAfterV1 := client.User.GetX(ctx, alice.ID).Storage

	versionType := types.EntityTypeVersion
	v2Cred, err := fm.CreateUploadSession(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:        v1URI,
			Size:       50,
			EntityType: &versionType,
		},
	})
	require.NoError(t, err)
	require.Equal(t, storageAfterV1+50, client.User.GetX(ctx, alice.ID).Storage)

	require.NoError(t, fm.CancelUploadSession(aCtx, v1URI, v2Cred.SessionID))
	require.Equal(t, storageAfterV1, client.User.GetX(ctx, alice.ID).Storage, "cancelling overwrite must release reserved quota")
	v1After, err := fm.Get(aCtx, v1URI, dbfs.WithFileEntities())
	require.NoError(t, err)
	require.Equal(t, v1.PrimaryEntityID(), v1After.PrimaryEntityID())
	require.Equal(t, origTS.Unix(), v1After.UpdatedAt().Unix())
	require.Equal(t, origData, readAllEntityBytes(t, aCtx, fm, v1After.PrimaryEntityID()))
}

func TestEntityHashVerifyTaskAndBacklogInvariantsPostgres(t *testing.T) {
	ctx, dep, client, _, _ := openLifecyclePG(t)
	hasher := dep.HashIDEncoder()
	suffix := uuid.Must(uuid.NewV4()).String()[:8]

	policy := client.StoragePolicy.Create().
		SetName("hv-local-" + suffix).
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("hv/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 1024}).
		SaveX(ctx)
	group := client.Group.Create().
		SetName("hv-grp-" + suffix).
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1 << 20).
		SetStoragePolicies(policy).
		SaveX(ctx)
	alice := seedReliabilityUser(t, ctx, client, policy, group, "hv-alice-"+suffix)
	bob := seedReliabilityUser(t, ctx, client, policy, group, "hv-bob-"+suffix)
	aCtx := context.WithValue(ctx, inventory.UserCtx{}, alice)

	// Seed 1 matching unverified entity and 1 mismatching unverified entity.
	tmpDir := t.TempDir()
	goodData := []byte("GOOD-LEGACY-PAYLOAD")
	goodHash := sha256Hex(goodData)
	goodPath := tmpDir + "/good.bin"
	require.NoError(t, os.WriteFile(goodPath, goodData, 0o644))
	goodEnt := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource(goodPath).
		SetSize(int64(len(goodData))).
		SetHash(goodHash).
		SetReferenceCount(1).
		SetCreatedBy(alice.ID).
		SetStoragePolicyEntities(policy.ID).
		SaveX(ctx)

	badData := []byte("CORRUPTED-ON-DISK")
	wrongHash := sha256Hex([]byte("DIFFERENT-EXPECTED"))
	badPath := tmpDir + "/bad.bin"
	require.NoError(t, os.WriteFile(badPath, badData, 0o644))
	badEnt := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource(badPath).
		SetSize(int64(len(badData))).
		SetHash(wrongHash).
		SetReferenceCount(1).
		SetCreatedBy(alice.ID).
		SetStoragePolicyEntities(policy.ID).
		SaveX(ctx)

	// 1. Dry-run reports WouldVerify=1 and MismatchCount=1 without mutating DB.
	dryTask, err := NewEntityHashVerifyTask(aCtx, alice, policy.ID, false, 10)
	require.NoError(t, err)
	status, err := dryTask.Do(aCtx)
	require.NoError(t, err)
	require.Equal(t, enttask.StatusCompleted, status)
	var dryState EntityHashVerifyState
	require.NoError(t, json.Unmarshal([]byte(dryTask.State()), &dryState))
	require.Equal(t, 1, dryState.WouldVerify)
	require.Equal(t, 1, dryState.MismatchCount)
	require.Nil(t, client.Entity.GetX(ctx, goodEnt.ID).Props)
	require.Equal(t, wrongHash, client.Entity.GetX(ctx, badEnt.ID).Hash)

	// 2. Resumable opt-in run with BatchSize=1 suspends between slices and only
	// marks exact match HashVerified=true; mismatch hash and file bytes stay intact.
	verifyTask, err := NewEntityHashVerifyTask(aCtx, alice, policy.ID, true, 1)
	require.NoError(t, err)
	st, err := verifyTask.Do(aCtx)
	require.NoError(t, err)
	require.Equal(t, enttask.StatusSuspending, st)
	st, err = verifyTask.Do(aCtx)
	require.NoError(t, err)
	require.Equal(t, enttask.StatusSuspending, st)
	st, err = verifyTask.Do(aCtx)
	require.NoError(t, err)
	require.Equal(t, enttask.StatusCompleted, st)

	var vState EntityHashVerifyState
	require.NoError(t, json.Unmarshal([]byte(verifyTask.State()), &vState))
	require.Equal(t, 1, vState.Verified)
	require.Equal(t, 1, vState.MismatchCount)
	require.Len(t, vState.Mismatches, 1)
	require.Equal(t, badEnt.ID, vState.Mismatches[0].EntityID)
	require.Equal(t, "hash_mismatch", vState.Mismatches[0].Reason)

	goodAfter := client.Entity.GetX(ctx, goodEnt.ID)
	require.NotNil(t, goodAfter.Props)
	require.True(t, goodAfter.Props.HashVerified)
	badAfter := client.Entity.GetX(ctx, badEnt.ID)
	require.Equal(t, wrongHash, badAfter.Hash, "mismatching historical hash must never be overwritten")
	require.True(t, badAfter.Props == nil || !badAfter.Props.HashVerified)
	diskBad, err := os.ReadFile(badPath)
	require.NoError(t, err)
	require.Equal(t, badData, diskBad, "verification must never modify existing file contents")

	// 3. Collaborator uploading into Alice's shared folder MUST NOT trigger
	// owner-scoped dedup against Alice's verified hash (prevents hash oracle).
	bobFM := manager.NewFileManager(dep, bob)
	defer bobFM.Recycle()
	aliceRoot := client.File.Query().Where().AllX(ctx)
	var aRoot *ent.File
	for _, f := range aliceRoot {
		if f.OwnerID == alice.ID && f.Name == inventory.RootFolderName {
			aRoot = f
		}
	}
	require.NotNil(t, aRoot)
	sharedFolder := client.File.Create().
		SetName("shared-" + suffix).
		SetType(int(types.FileTypeFolder)).
		SetOwner(alice).
		SetParent(aRoot).
		SetStoragePolicies(policy).
		SaveX(ctx)
	// Grant Bob real collaborator ACL permissions on Alice's shared folder.
	fullACL := &boolset.BooleanSet{}
	for _, p := range []types.AclPermission{types.AclPermRead, types.AclPermCreate, types.AclPermUpdate, types.AclPermDelete} {
		boolset.Set(int(p), true, fullACL)
	}
	client.AclEntry.Create().
		SetFileID(sharedFolder.ID).
		SetSubjectType(aclentry.SubjectTypeUser).
		SetSubjectID(bob.ID).
		SetPermissions(fullACL).
		SaveX(ctx)
	sharedFileURI, err := fs.NewUriFromString("cloudreve://shared_with_me/" + hashid.EncodeFileID(hasher, sharedFolder.ID) + "/probe.bin")
	require.NoError(t, err)
	bCtx := context.WithValue(ctx, inventory.UserCtx{}, bob)
	probeSession, err := bobFM.PrepareUpload(bCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             sharedFileURI,
			Size:            int64(len(goodData)),
			Hash:            goodHash,
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.False(t, probeSession.Props.RapidUploaded, "collaborator must not probe owner's hashes via shared folder upload")
	require.NoError(t, bobFM.CancelUploadSession(bCtx, sharedFileURI, probeSession.Props.UploadSessionID))

	// 4. UnlinkEntity keeps caller-held entity.ReferenceCount synced with DB.
	tmpFile := client.File.Create().
		SetName("unlink-test-" + suffix).
		SetType(int(types.FileTypeFile)).
		SetOwner(alice).
		SetParent(aRoot).
		SetSize(int64(len(goodData))).
		AddEntities(goodEnt).
		SaveX(ctx)
	client.Entity.UpdateOneID(goodEnt.ID).SetReferenceCount(2).ExecX(ctx)
	held := client.Entity.GetX(ctx, goodEnt.ID)
	require.Equal(t, 2, held.ReferenceCount)
	_, err = dep.FileClient().UnlinkEntity(aCtx, held, tmpFile, alice)
	require.NoError(t, err)
	require.Equal(t, 1, held.ReferenceCount, "in-memory ReferenceCount must match DB after UnlinkEntity")
	require.Equal(t, 1, client.Entity.GetX(ctx, goodEnt.ID).ReferenceCount)

	// 5. Reverification failure demotes previously verified entity in non-dry-run
	// mode while preserving bytes and historical hash; dry-run never mutates DB.
	corruptableData := []byte("ORIGINAL-VERIFIED-CONTENT")
	corruptableHash := sha256Hex(corruptableData)
	corruptablePath := tmpDir + "/reverify.bin"
	require.NoError(t, os.WriteFile(corruptablePath, corruptableData, 0o644))
	revEnt := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource(corruptablePath).
		SetSize(int64(len(corruptableData))).
		SetHash(corruptableHash).
		SetReferenceCount(1).
		SetCreatedBy(alice.ID).
		SetStoragePolicyEntities(policy.ID).
		SetProps(&types.EntityProps{HashVerified: true}).
		SaveX(ctx)
	// Confirm eligible before corruption.
	foundBefore, err := dep.FileClient().FindEntityByHash(aCtx, corruptableHash, int64(len(corruptableData)), alice.ID, false)
	require.NoError(t, err)
	require.Equal(t, revEnt.ID, foundBefore.ID)

	// Silently flip bytes on disk (same size, different SHA-256).
	flippedData := []byte("CORRUPTD-VERIFIED-CONTENT")
	require.Equal(t, len(corruptableData), len(flippedData))
	require.NoError(t, os.WriteFile(corruptablePath, flippedData, 0o644))

	// Dry-run reverification reports WouldDemote=1 without mutating HashVerified.
	dryRevState := EntityHashVerifyState{PolicyID: policy.ID, BatchSize: 25, MarkVerified: false, Reverify: true}
	dryRevRaw, err := json.Marshal(dryRevState)
	require.NoError(t, err)
	dryRevTask := NewEntityHashVerifyTaskFromModel(&ent.Task{PrivateState: string(dryRevRaw)})
	st, err = dryRevTask.Do(aCtx)
	require.NoError(t, err)
	require.Equal(t, enttask.StatusCompleted, st)
	require.NoError(t, json.Unmarshal([]byte(dryRevTask.State()), &dryRevState))
	require.Equal(t, 1, dryRevState.WouldDemote)
	require.True(t, client.Entity.GetX(ctx, revEnt.ID).Props.HashVerified, "dry-run must not demote HashVerified")

	// Non-dry-run reverification demotes HashVerified=false, preserves bytes & hash.
	applyRevState := EntityHashVerifyState{PolicyID: policy.ID, BatchSize: 25, MarkVerified: true, Reverify: true}
	applyRevRaw, err := json.Marshal(applyRevState)
	require.NoError(t, err)
	applyRevTask := NewEntityHashVerifyTaskFromModel(&ent.Task{PrivateState: string(applyRevRaw)})
	st, err = applyRevTask.Do(aCtx)
	require.NoError(t, err)
	require.Equal(t, enttask.StatusCompleted, st)
	require.NoError(t, json.Unmarshal([]byte(applyRevTask.State()), &applyRevState))
	require.Equal(t, 1, applyRevState.DemotedCount)
	revAfter := client.Entity.GetX(ctx, revEnt.ID)
	require.False(t, revAfter.Props.HashVerified, "reverification mismatch must demote entity from dedup eligibility")
	require.Equal(t, corruptableHash, revAfter.Hash, "historical hash must never be overwritten")
	revDisk, err := os.ReadFile(corruptablePath)
	require.NoError(t, err)
	require.Equal(t, flippedData, revDisk, "reverification must never alter physical bytes")
	_, findAfterErr := dep.FileClient().FindEntityByHash(aCtx, corruptableHash, int64(len(corruptableData)), alice.ID, false)
	require.True(t, ent.IsNotFound(findAfterErr), "demoted entity must be ineligible for dedup")

	// 6. CAS protection refuses stale update after concurrent entity modification.
	staleSnap := client.Entity.GetX(ctx, revEnt.ID)
	client.Entity.UpdateOneID(revEnt.ID).SetHash(sha256Hex(flippedData)).ExecX(ctx)
	updated, err := updateEntityHashVerifiedCAS(aCtx, dep, staleSnap, true)
	require.NoError(t, err)
	require.False(t, updated, "CAS must refuse updating hash_verified after concurrent hash change")
	require.False(t, client.Entity.GetX(ctx, revEnt.ID).Props.HashVerified)
}
