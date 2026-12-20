package inventory

import (
	"context"
	stdsql "database/sql"
	"strings"
	"sync"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/ent/file"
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
