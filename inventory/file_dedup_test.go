package inventory

import (
	"context"
	stdsql "database/sql"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/ent/file"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
)

func dedupFixture(t *testing.T, client *ent.Client, suffix string) (*ent.User, *ent.File, *ent.StoragePolicy) {
	ctx := context.Background()
	group := client.Group.Create().SetName("g" + suffix).SetPermissions(&boolset.BooleanSet{}).SaveX(ctx)
	u := client.User.Create().SetEmail("u" + suffix + "@example.com").SetNick("u" + suffix).SetGroup(group).SaveX(ctx)
	root := client.File.Create().SetName(RootFolderName).SetType(int(types.FileTypeFolder)).SetOwner(u).SaveX(ctx)
	p := client.StoragePolicy.Create().SetName("p" + suffix).SetType("local").
		SetStatus(storagepolicy.StatusActive).SaveX(ctx)
	return u, root, p
}

func mkHashedEntity(client *ent.Client, ctx context.Context, u *ent.User, p *ent.StoragePolicy, hash string, size int64) *ent.Entity {
	return client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/" + hash).
		SetSize(size).
		SetHash(hash).
		SetReferenceCount(1).
		SetCreatedBy(u.ID).
		SetStoragePolicyEntities(p.ID).
		SetProps(&types.EntityProps{HashVerified: true}).
		SaveX(ctx)
}

func TestFindEntityByHash(t *testing.T) {
	ctx := context.Background()
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	fc := NewFileClient(client, conf.SQLite3DB, nil)

	u, _, p := dedupFixture(t, client, "a")
	other, _, _ := dedupFixture(t, client, "b")

	const hash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	e := mkHashedEntity(client, ctx, u, p, hash, 100)

	// Owner scope: match
	found, err := fc.FindEntityByHash(ctx, hash, 100, u.ID, false)
	require.NoError(t, err)
	require.Equal(t, e.ID, found.ID)

	// Owner scope: other user's entity must not leak
	_, err = fc.FindEntityByHash(ctx, hash, 100, other.ID, false)
	require.True(t, ent.IsNotFound(err))

	// Global scope: cross-user match allowed
	found, err = fc.FindEntityByHash(ctx, hash, 100, other.ID, true)
	require.NoError(t, err)
	require.Equal(t, e.ID, found.ID)

	// Size mismatch: no match
	_, err = fc.FindEntityByHash(ctx, hash, 101, u.ID, false)
	require.True(t, ent.IsNotFound(err))

	// Empty hash: no match
	_, err = fc.FindEntityByHash(ctx, "", 100, u.ID, false)
	require.True(t, ent.IsNotFound(err))

	// Unfinished upload entity (session still attached): excluded
	unfinished := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/unfinished").
		SetSize(50).
		SetHash("aaaa").
		SetReferenceCount(0).
		SetCreatedBy(u.ID).
		SetUploadSessionID(uuid.Must(uuid.NewV4())).
		SetStoragePolicyEntities(p.ID).
		SaveX(ctx)
	_, err = fc.FindEntityByHash(ctx, "aaaa", 50, u.ID, false)
	require.True(t, ent.IsNotFound(err))
	_ = unfinished

	// Stale entity (refcount 0, session cleared): excluded
	client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/stale").
		SetSize(60).
		SetHash("bbbb").
		SetReferenceCount(0).
		SetCreatedBy(u.ID).
		SetStoragePolicyEntities(p.ID).
		SaveX(ctx)
	_, err = fc.FindEntityByHash(ctx, "bbbb", 60, u.ID, false)
	require.True(t, ent.IsNotFound(err))

	// Encrypted entity (even with matching hash/size/refcount): excluded
	client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/encrypted").
		SetSize(70).
		SetHash("cccc").
		SetReferenceCount(1).
		SetCreatedBy(u.ID).
		SetStoragePolicyEntities(p.ID).
		SetProps(&types.EntityProps{
			EncryptMetadata: &types.EncryptMetadata{
				Algorithm: types.CipherAES256CTR,
			},
		}).
		SaveX(ctx)
	_, err = fc.FindEntityByHash(ctx, "cccc", 70, u.ID, false)
	require.True(t, ent.IsNotFound(err))
	_, err = fc.FindEntityByHash(ctx, "cccc", 70, u.ID, true)
	require.True(t, ent.IsNotFound(err))

	// Unencrypted entity with same hash/size is still matched even when a newer encrypted one exists.
	plain := mkHashedEntity(client, ctx, u, p, "dddd", 80)
	client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/encrypted-newer").
		SetSize(80).
		SetHash("dddd").
		SetReferenceCount(1).
		SetCreatedBy(u.ID).
		SetStoragePolicyEntities(p.ID).
		SetProps(&types.EntityProps{
			EncryptMetadata: &types.EncryptMetadata{
				Algorithm: types.CipherAES256CTR,
			},
		}).
		SaveX(ctx)
	found, err = fc.FindEntityByHash(ctx, "dddd", 80, u.ID, false)
	require.NoError(t, err)
	require.Equal(t, plain.ID, found.ID)

	// Legacy unverified client-asserted hash (Props nil or HashVerified=false): excluded.
	client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/unverified").
		SetSize(90).
		SetHash("eeee").
		SetReferenceCount(1).
		SetCreatedBy(u.ID).
		SetStoragePolicyEntities(p.ID).
		SaveX(ctx)
	_, err = fc.FindEntityByHash(ctx, "eeee", 90, u.ID, false)
	require.True(t, ent.IsNotFound(err))
	_, err = fc.FindEntityByHash(ctx, "eeee", 90, u.ID, true)
	require.True(t, ent.IsNotFound(err))
}

func TestCreateFileLinkedEntity(t *testing.T) {
	ctx := context.Background()
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	fc := NewFileClient(client, conf.SQLite3DB, nil)

	u, root, p := dedupFixture(t, client, "l")

	const hash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	existing := mkHashedEntity(client, ctx, u, p, hash, 512)

	newFile, linked, diff, err := fc.CreateFile(ctx, root, &CreateFileParameters{
		FileType:        types.FileTypeFile,
		Name:            "copy.txt",
		StoragePolicyID: p.ID,
		EntityParameters: &EntityParameters{
			LinkedEntityID: existing.ID,
		},
	})
	require.NoError(t, err)
	require.Equal(t, existing.ID, linked.ID)

	// Refcount incremented
	reloaded := client.Entity.GetX(ctx, existing.ID)
	require.Equal(t, 2, reloaded.ReferenceCount)

	// File wired to the shared entity (reload: primary/size are set via
	// a follow-up update after the initial insert)
	reloadedFile := client.File.GetX(ctx, newFile.ID)
	require.Equal(t, int64(512), reloadedFile.Size)
	require.Equal(t, existing.ID, reloadedFile.PrimaryEntity)
	require.Equal(t, u.ID, reloadedFile.OwnerID)

	// Logical quota charged to the new file's owner
	require.Equal(t, int64(512), diff[u.ID])

	// Entity->file edge attached
	require.Len(t, reloaded.Edges.File, 0) // edges not eager-loaded
	files := reloaded.QueryFile().AllX(ctx)
	require.Len(t, files, 1)
	require.Equal(t, newFile.ID, files[0].ID)
}

func TestCreateFileLinkedEntityPreservesTimestamps(t *testing.T) {
	ctx := context.Background()
	db, err := stdsql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	rec := &sqlRecorderDriver{Driver: entsql.OpenDB(dialect.SQLite, db)}
	client := ent.NewClient(ent.Driver(rec))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.NoError(t, client.Schema.Create(ctx))

	fc := NewFileClient(client, conf.SQLiteDB, nil)
	u, root, p := dedupFixture(t, client, "ts")
	dirA := client.File.Create().SetName("dirA").SetType(int(types.FileTypeFolder)).SetOwner(u).SetParent(root).SaveX(ctx)
	dirB := client.File.Create().SetName("dirB").SetType(int(types.FileTypeFolder)).SetOwner(u).SetParent(root).SaveX(ctx)

	entityTime := time.Date(2021, 3, 14, 15, 9, 26, 0, time.UTC)
	tsA := time.Date(2022, 5, 1, 10, 20, 30, 0, time.UTC)
	tsB := time.Date(2024, 9, 15, 18, 45, 0, 0, time.UTC)

	const hash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	existing := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/" + hash).
		SetSize(512).
		SetHash(hash).
		SetReferenceCount(1).
		SetCreatedBy(u.ID).
		SetStoragePolicyEntities(p.ID).
		SetUpdatedAt(entityTime).
		SaveX(ctx)
	fileA := client.File.Create().
		SetName("alpha.bin").
		SetType(int(types.FileTypeFile)).
		SetOwner(u).
		SetParent(dirA).
		SetSize(512).
		SetPrimaryEntity(existing.ID).
		SetUpdatedAt(tsA).
		AddEntities(existing).
		SaveX(ctx)

	rec.reset()
	fileB, linked, diff, err := fc.CreateFile(ctx, dirB, &CreateFileParameters{
		FileType:        types.FileTypeFile,
		Name:            "beta.bin",
		StoragePolicyID: p.ID,
		EntityParameters: &EntityParameters{
			LinkedEntityID: existing.ID,
			ModifiedAt:     &tsB,
		},
	})
	require.NoError(t, err)
	require.Equal(t, existing.ID, linked.ID)
	require.Equal(t, int64(512), diff[u.ID])

	// Returned file reflects the final updated values.
	require.Equal(t, existing.ID, fileB.PrimaryEntity)
	require.Equal(t, int64(512), fileB.Size)
	require.True(t, fileB.UpdatedAt.Equal(tsB), "returned updated_at = %v, want %v", fileB.UpdatedAt, tsB)

	// Reloaded rows verify independent timestamps and unchanged entity/sibling.
	reloadedB := client.File.GetX(ctx, fileB.ID)
	require.True(t, reloadedB.UpdatedAt.Equal(tsB), "reloaded fileB updated_at = %v, want %v", reloadedB.UpdatedAt, tsB)
	reloadedA := client.File.GetX(ctx, fileA.ID)
	require.True(t, reloadedA.UpdatedAt.Equal(tsA), "fileA updated_at = %v, want %v", reloadedA.UpdatedAt, tsA)
	reloadedEntity := client.Entity.GetX(ctx, existing.ID)
	require.Equal(t, 2, reloadedEntity.ReferenceCount)
	require.True(t, reloadedEntity.UpdatedAt.Equal(entityTime), "entity updated_at = %v, want %v", reloadedEntity.UpdatedAt, entityTime)

	// Verify exactly one standalone guarded UPDATE entities ran.
	entityUpdates := 0
	for _, stmt := range rec.recorded() {
		lower := strings.ToLower(stmt)
		if strings.Contains(lower, "update `entities`") {
			entityUpdates++
			require.Contains(t, lower, "reference_count")
			require.Contains(t, lower, ">")
		}
	}
	require.Equal(t, 1, entityUpdates, "expected exactly 1 guarded UPDATE entities; got: %v", rec.recorded())

	// Omitted ModifiedAt defaults to current time without mutating entity or siblings.
	before := time.Now().Add(-time.Second)
	fileC, _, diffC, err := fc.CreateFile(ctx, dirB, &CreateFileParameters{
		FileType:        types.FileTypeFile,
		Name:            "gamma.bin",
		StoragePolicyID: p.ID,
		EntityParameters: &EntityParameters{
			LinkedEntityID: existing.ID,
		},
	})
	require.NoError(t, err)
	require.Equal(t, int64(512), diffC[u.ID])
	require.False(t, fileC.UpdatedAt.Before(before), "expected omitted ModifiedAt to default near now, got %v", fileC.UpdatedAt)
	require.True(t, client.Entity.GetX(ctx, existing.ID).UpdatedAt.Equal(entityTime))
	require.True(t, client.File.GetX(ctx, fileA.ID).UpdatedAt.Equal(tsA))
	require.True(t, client.File.GetX(ctx, fileB.ID).UpdatedAt.Equal(tsB))
	require.Equal(t, 3, client.Entity.GetX(ctx, existing.ID).ReferenceCount)
}

type sqlRecorderDriver struct {
	dialect.Driver
	mu    sync.Mutex
	stmts []string
}

func (d *sqlRecorderDriver) Exec(ctx context.Context, query string, args, v any) error {
	d.mu.Lock()
	d.stmts = append(d.stmts, query)
	d.mu.Unlock()
	return d.Driver.Exec(ctx, query, args, v)
}

func (d *sqlRecorderDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := d.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return &sqlRecorderTx{Tx: tx, parent: d}, nil
}

func (d *sqlRecorderDriver) reset() {
	d.mu.Lock()
	d.stmts = nil
	d.mu.Unlock()
}

func (d *sqlRecorderDriver) recorded() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.stmts))
	copy(out, d.stmts)
	return out
}

type sqlRecorderTx struct {
	dialect.Tx
	parent *sqlRecorderDriver
}

func (t *sqlRecorderTx) Exec(ctx context.Context, query string, args, v any) error {
	t.parent.mu.Lock()
	t.parent.stmts = append(t.parent.stmts, query)
	t.parent.mu.Unlock()
	return t.Tx.Exec(ctx, query, args, v)
}

func TestCopyLinkedEntityRefCountGuard(t *testing.T) {
	ctx := context.Background()
	db, err := stdsql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	rec := &sqlRecorderDriver{Driver: entsql.OpenDB(dialect.SQLite, db)}
	client := ent.NewClient(ent.Driver(rec))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.NoError(t, client.Schema.Create(ctx))

	fc := NewFileClient(client, conf.SQLiteDB, nil)
	u, root, p := dedupFixture(t, client, "cp")
	dst := client.File.Create().SetName("dst").SetType(int(types.FileTypeFolder)).SetOwner(u).SetParent(root).SaveX(ctx)

	// 1. Live entity (reference_count = 1): Copy succeeds, bumps refcount to 2,
	//    attaches M2M edge, and emits a standalone UPDATE with `reference_count >`.
	liveEnt := mkHashedEntity(client, ctx, u, p, "1111", 256)
	liveFile := client.File.Create().
		SetName("live.flac").
		SetType(int(types.FileTypeFile)).
		SetOwner(u).
		SetParent(root).
		SetSize(256).
		SetPrimaryEntity(liveEnt.ID).
		AddEntities(liveEnt).
		SaveX(ctx)
	liveFile = client.File.Query().Where(file.ID(liveFile.ID)).WithMetadata().WithEntities().OnlyX(ctx)
	// Duplicate the entity edge in memory to verify seenEntityIDs deduplicates
	// both sizeDiff and the expected updated row count.
	liveFile.Edges.Entities = append(liveFile.Edges.Entities, liveFile.Edges.Entities[0])

	rec.reset()
	dstMap, diff, err := fc.Copy(ctx, &CopyParameter{
		Files:  []*ent.File{liveFile},
		DstMap: map[int][]*ent.File{root.ID: {dst}},
	})
	require.NoError(t, err)
	require.Len(t, dstMap[liveFile.ID], 1)
	require.Equal(t, int64(256), diff[u.ID])
	require.Equal(t, 2, client.Entity.GetX(ctx, liveEnt.ID).ReferenceCount)
	require.Len(t, client.Entity.GetX(ctx, liveEnt.ID).QueryFile().AllX(ctx), 2)

	foundGuardedUpdate := false
	for _, stmt := range rec.recorded() {
		lower := strings.ToLower(stmt)
		if strings.Contains(lower, "update `entities`") &&
			strings.Contains(lower, "reference_count") &&
			strings.Contains(lower, ">") {
			foundGuardedUpdate = true
			break
		}
	}
	require.True(t, foundGuardedUpdate, "expected standalone UPDATE entities with reference_count > 0 guard; got: %v", rec.recorded())

	// 2. Stale entity (reference_count = 0): Copy aborts inside tx, rolls back the
	//    new file row and any live sibling refcount bump, and leaves refcount at 0.
	staleEnt := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/stale-copy").
		SetSize(128).
		SetReferenceCount(0).
		SetCreatedBy(u.ID).
		SetStoragePolicyEntities(p.ID).
		SaveX(ctx)
	staleFile := client.File.Create().
		SetName("stale.flac").
		SetType(int(types.FileTypeFile)).
		SetOwner(u).
		SetParent(root).
		SetSize(128).
		SetPrimaryEntity(staleEnt.ID).
		AddEntities(staleEnt).
		SaveX(ctx)
	staleFile = client.File.Query().Where(file.ID(staleFile.ID)).WithMetadata().WithEntities().OnlyX(ctx)

	dst2 := client.File.Create().SetName("dst2").SetType(int(types.FileTypeFolder)).SetOwner(u).SetParent(root).SaveX(ctx)
	txFC, tx, txCtx, err := WithTx(ctx, fc)
	require.NoError(t, err)
	_, _, err = txFC.Copy(txCtx, &CopyParameter{
		Files:  []*ent.File{liveFile, staleFile},
		DstMap: map[int][]*ent.File{root.ID: {dst2}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no longer referenced")
	require.NoError(t, Rollback(tx))

	// Neither file should have been created under dst2, and refcounts are unchanged.
	require.Equal(t, 0, client.File.Query().Where(file.HasParentWith(file.ID(dst2.ID))).CountX(ctx))
	require.Equal(t, 2, client.Entity.GetX(ctx, liveEnt.ID).ReferenceCount)
	require.Equal(t, 0, client.Entity.GetX(ctx, staleEnt.ID).ReferenceCount)
	require.Len(t, client.Entity.GetX(ctx, staleEnt.ID).QueryFile().AllX(ctx), 1)
}

func TestLegacyVersionTimestampSnapshotAndUnknownDistinction(t *testing.T) {
	ctx := context.Background()
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	fc := NewFileClient(client, conf.SQLite3DB, nil)

	u, root, p := dedupFixture(t, client, "legacy")

	// v0 is an older historical version whose logical timestamp was already lost
	// before this implementation existed.
	v0 := mkHashedEntity(client, ctx, u, p, "h0", 10)
	// v1 is the legacy primary version whose known logical timestamp is T1.
	t1 := time.Date(2021, 5, 7, 9, 11, 13, 0, time.UTC)
	v1 := mkHashedEntity(client, ctx, u, p, "h1", 20)
	// v2 is a replacement uploaded under the new implementation with source T2.
	t2 := time.Date(2024, 9, 15, 17, 19, 21, 0, time.UTC)
	v2 := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/h2").
		SetSize(30).
		SetHash("h2").
		SetReferenceCount(1).
		SetCreatedBy(u.ID).
		SetUploadSessionID(uuid.Must(uuid.NewV4())).
		SetStoragePolicyEntities(p.ID).
		SaveX(ctx)

	legacyFile := client.File.Create().
		SetName("legacy.txt").
		SetType(int(types.FileTypeFile)).
		SetOwner(u).
		SetParent(root).
		SetSize(20).
		SetPrimaryEntity(v1.ID).
		SetUpdatedAt(t1).
		AddEntities(v0, v1, v2).
		SaveX(ctx)

	// Load with edges for UpgradePlaceholder.
	legacyFile = client.File.Query().Where(file.ID(legacyFile.ID)).WithEntities().OnlyX(ctx)
	require.NoError(t, fc.UpgradePlaceholder(ctx, legacyFile, &t2, v2.ID, types.EntityTypeVersion, UpgradeTimestampOptions{
		LastModifiedIsSource: true,
	}))

	afterUpgrade := client.File.GetX(ctx, legacyFile.ID)
	require.True(t, afterUpgrade.UpdatedAt.UTC().Equal(t2))
	require.True(t, afterUpgrade.Props.LastModifiedIsSource)
	require.False(t, afterUpgrade.Props.LastModifiedUnknown)
	require.Equal(t, v2.ID, afterUpgrade.PrimaryEntity)

	// Restore v1: its known pre-upgrade logical timestamp MUST have been preserved.
	require.NoError(t, fc.SetPrimaryEntity(ctx, afterUpgrade, v1))
	afterV1 := client.File.GetX(ctx, legacyFile.ID)
	require.Equal(t, v1.ID, afterV1.PrimaryEntity)
	require.True(t, afterV1.UpdatedAt.UTC().Equal(t1))
	require.False(t, afterV1.Props.LastModifiedIsSource)
	require.False(t, afterV1.Props.LastModifiedUnknown)

	// Restore v0 (truly unrecorded legacy historical version): files.updated_at is
	// untouched, provenance is cleared, and LastModifiedUnknown MUST be true.
	require.NoError(t, fc.SetPrimaryEntity(ctx, afterV1, v0))
	afterV0 := client.File.GetX(ctx, legacyFile.ID)
	require.Equal(t, v0.ID, afterV0.PrimaryEntity)
	require.True(t, afterV0.UpdatedAt.UTC().Equal(t1))
	require.False(t, afterV0.Props.LastModifiedIsSource)
	require.True(t, afterV0.Props.LastModifiedUnknown)

	// Switch back to v2: v2's recorded timestamp and source flag return, AND v0's
	// unknown slot was NOT poisoned with T1.
	require.NoError(t, fc.SetPrimaryEntity(ctx, afterV0, v2))
	afterV2 := client.File.GetX(ctx, legacyFile.ID)
	require.Equal(t, v2.ID, afterV2.PrimaryEntity)
	require.True(t, afterV2.UpdatedAt.UTC().Equal(t2))
	require.True(t, afterV2.Props.LastModifiedIsSource)
	require.False(t, afterV2.Props.LastModifiedUnknown)
	_, v0Recorded := afterV2.Props.VersionModifiedAt[strconv.Itoa(v0.ID)]
	require.False(t, v0Recorded)
}
