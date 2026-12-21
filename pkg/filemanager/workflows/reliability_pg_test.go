package workflows

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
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
