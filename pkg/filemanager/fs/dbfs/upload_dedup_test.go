package dbfs

import (
	"context"
	stdsql "database/sql"
	"path/filepath"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/activityevent"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	entfile "github.com/cloudreve/Cloudreve/v4/ent/file"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/eventhub"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/lock"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/setting"
	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
)

type dedupSettingProvider struct {
	setting.Provider
	scope string
}

func (p dedupSettingProvider) ExplorerDefaults(context.Context) *setting.ExplorerDefaults {
	return &setting.ExplorerDefaults{}
}

func (p dedupSettingProvider) DBFS(context.Context) *setting.DBFS {
	return &setting.DBFS{DedupScope: p.scope, MaxPageSize: 200, MaxRecursiveSearchedFolder: 100}
}

func (p dedupSettingProvider) ThumbEntitySuffix(context.Context) string {
	return "{blob_path}/{blob_name}._thumb"
}

func (p dedupSettingProvider) AuditLogEnabled(context.Context, int) bool {
	return true
}

type stubEventHub struct{}

func (stubEventHub) Subscribe(context.Context, int, string) (chan *eventhub.Event, bool, error) {
	return nil, false, nil
}
func (stubEventHub) Unsubscribe(context.Context, int, string) {}
func (stubEventHub) GetSubscribers(context.Context, int) []eventhub.Subscriber {
	return nil
}
func (stubEventHub) Close() {}

func dedupUploadFixture(t *testing.T, client *ent.Client, scope string, maxStorage int64) (*ent.User, *ent.StoragePolicy, *DBFS) {
	t.Helper()
	ctx := context.Background()
	l := logging.NewConsoleLogger(logging.LevelError)
	hasher, err := hashid.New("dedup-test-salt")
	require.NoError(t, err)

	p := client.StoragePolicy.Create().SetName("local").SetType("local").
		SetStatus(storagepolicy.StatusActive).SetSettings(&types.PolicySetting{}).SaveX(ctx)
	group := client.Group.Create().SetName("g").SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(maxStorage).SetStoragePolicies(p).SaveX(ctx)
	u := client.User.Create().SetEmail("u@example.com").SetNick("u").SetGroup(group).SaveX(ctx)
	u.SetGroup(group)
	client.File.Create().SetName(inventory.RootFolderName).
		SetType(int(types.FileTypeFolder)).SetOwner(u).SaveX(ctx)

	f := &DBFS{
		user:                u,
		navigators:          make(map[string]Navigator),
		fileClient:          inventory.NewFileClient(client, conf.SQLiteDB, hasher),
		userClient:          inventory.NewUserClient(client),
		storagePolicyClient: inventory.NewStoragePolicyClient(client, nil),
		activityClient:      inventory.NewActivityClient(client, conf.SQLiteDB),
		settingClient:       dedupSettingProvider{scope: scope},
		hasher:              hasher,
		l:                   l,
		ls:                  lock.NewMemLS(hasher, l),
		eventHub:            stubEventHub{},
	}
	return u, p, f
}

const dedupTestHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func uploadReq(t *testing.T, hasher hashid.Encoder, u *ent.User, name string, size int64, hash string) *fs.UploadRequest {
	t.Helper()
	uri, err := fs.NewUriFromString(fs.NewMyUri(hashid.EncodeUserID(hasher, u.ID)) + "/" + name)
	require.NoError(t, err)
	return &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             uri,
			Size:            size,
			Hash:            hash,
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	}
}

func seedCompletedEntity(t *testing.T, client *ent.Client, u *ent.User, p *ent.StoragePolicy, hash string, size int64) *ent.Entity {
	t.Helper()
	return client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("cloudreve/data/" + hash).
		SetSize(size).
		SetHash(hash).
		SetReferenceCount(1).
		SetCreatedBy(u.ID).
		SetStoragePolicyEntities(p.ID).
		SetProps(&types.EntityProps{HashVerified: true}).
		SaveX(context.Background())
}

func TestPrepareUploadRapid(t *testing.T) {
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := context.Background()

	u, p, f := dedupUploadFixture(t, client, "owner", 1<<40)
	existing := seedCompletedEntity(t, client, u, p, dedupTestHash, 1024)

	// Normal upload without hash -> transfer session
	s, err := f.PrepareUpload(ctx, uploadReq(t, f.hasher, u, "first.txt", 2048, ""))
	require.NoError(t, err)
	require.False(t, s.Props.RapidUploaded)
	require.NotEmpty(t, s.Props.UploadSessionID)

	// Same hash + size -> rapid session, no transfer required
	s, err = f.PrepareUpload(ctx, uploadReq(t, f.hasher, u, "copy.txt", 1024, dedupTestHash))
	require.NoError(t, err)
	require.True(t, s.Props.RapidUploaded)
	require.Equal(t, existing.ID, s.EntityID)

	// Entity refcount bumped, new file linked
	require.Equal(t, 2, client.Entity.GetX(ctx, existing.ID).ReferenceCount)
	newFile := client.File.Query().Where(entfile.Name("copy.txt")).OnlyX(ctx)
	require.Equal(t, existing.ID, newFile.PrimaryEntity)
	require.Equal(t, int64(1024), newFile.Size)

	// Size mismatch -> normal session
	s, err = f.PrepareUpload(ctx, uploadReq(t, f.hasher, u, "bigger.txt", 4096, dedupTestHash))
	require.NoError(t, err)
	require.False(t, s.Props.RapidUploaded)
}

func TestPrepareUploadRapidPreservesMetadataAndBlocksEncryptedPolicy(t *testing.T) {
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := context.Background()

	u, p, f := dedupUploadFixture(t, client, "owner", 1<<40)
	existing := seedCompletedEntity(t, client, u, p, dedupTestHash, 1024)

	// Rapid upload persists req.Props.Metadata independently on the new logical file.
	req := uploadReq(t, f.hasher, u, "tagged.txt", 1024, dedupTestHash)
	req.Props.Metadata = map[string]string{"tag:color": "#ff0000", "props:note": "hello"}
	s, err := f.PrepareUpload(ctx, req)
	require.NoError(t, err)
	require.True(t, s.Props.RapidUploaded)
	require.Equal(t, existing.ID, s.EntityID)
	require.Equal(t, req.Props.Metadata, s.Props.Metadata)

	loaded, err := f.Get(ctx, req.Props.Uri, WithFilePublicMetadata())
	require.NoError(t, err)
	require.Equal(t, "#ff0000", loaded.Metadata()["tag:color"])
	require.Equal(t, "hello", loaded.Metadata()["props:note"])

	// Encrypted policy must never rapid-upload against an existing entity even when hash matches.
	encPolicy := client.StoragePolicy.Create().SetName("enc-local").SetType("local").
		SetStatus(storagepolicy.StatusActive).
		SetSettings(&types.PolicySetting{Encryption: true}).SaveX(ctx)
	encGroup := client.Group.Create().SetName("enc-g").SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1 << 40).SetStoragePolicies(encPolicy).SaveX(ctx)
	encUser := client.User.Create().SetEmail("enc@example.com").SetNick("enc").SetGroup(encGroup).SaveX(ctx)
	encUser.SetGroup(encGroup)
	client.File.Create().SetName(inventory.RootFolderName).
		SetType(int(types.FileTypeFolder)).SetOwner(encUser).SaveX(ctx)
	encFS := &DBFS{
		user:                encUser,
		navigators:          make(map[string]Navigator),
		fileClient:          f.fileClient,
		userClient:          f.userClient,
		storagePolicyClient: f.storagePolicyClient,
		activityClient:      f.activityClient,
		settingClient:       dedupSettingProvider{scope: "global"},
		hasher:              f.hasher,
		l:                   f.l,
		ls:                  f.ls,
		eventHub:            stubEventHub{},
	}
	encReq := uploadReq(t, encFS.hasher, encUser, "secret.txt", 1024, dedupTestHash)
	encSession, err := encFS.PrepareUpload(ctx, encReq)
	require.NoError(t, err)
	require.False(t, encSession.Props.RapidUploaded)
	require.NotEqual(t, existing.ID, encSession.EntityID)
}

func TestPrepareUploadRapidScopeOff(t *testing.T) {
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := context.Background()

	u, p, f := dedupUploadFixture(t, client, "off", 1<<40)
	seedCompletedEntity(t, client, u, p, dedupTestHash, 1024)

	s, err := f.PrepareUpload(ctx, uploadReq(t, f.hasher, u, "copy.txt", 1024, dedupTestHash))
	require.NoError(t, err)
	require.False(t, s.Props.RapidUploaded)
}

func TestPrepareUploadQuotaEvent(t *testing.T) {
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := context.Background()

	u, _, f := dedupUploadFixture(t, client, "owner", 1024)

	_, err := f.PrepareUpload(ctx, uploadReq(t, f.hasher, u, "big.bin", 2048, ""))
	require.ErrorIs(t, err, fs.ErrInsufficientCapacity)

	ev := client.ActivityEvent.Query().
		Where(activityevent.TypeEQ(types.EventUserExceedQuotaNotified)).OnlyX(ctx)
	require.Equal(t, float64(2048), ev.Extra["size"])
	require.Equal(t, float64(1024), ev.Extra["capacity"])
}

func TestPrepareUploadRapidPreservesLastModifiedAndIndependentDelete(t *testing.T) {
	db, err := stdsql.Open("sqlite3", filepath.Join(t.TempDir(), "rapid.db")+"?_fk=1")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	ctx := context.Background()
	require.NoError(t, client.Schema.Create(ctx))

	u, _, f := dedupUploadFixture(t, client, "owner", 1<<40)
	ctx = context.WithValue(ctx, inventory.UserCtx{}, u)

	// Note: dirA/dirB/dirC do NOT exist yet — exercises chained folder creation
	// inside PrepareUpload's transaction on single-connection SQLite without deadlock.
	tsA := time.Date(2020, 1, 10, 8, 0, 0, 0, time.UTC)
	tsB := time.Date(2023, 7, 20, 14, 30, 0, 0, time.UTC)
	tsC := time.Date(2025, 11, 5, 22, 15, 45, 0, time.UTC)

	// 1. Normal upload in dirA/original.flac with tsA.
	reqA := uploadReq(t, f.hasher, u, "dirA/original.flac", 1024, dedupTestHash)
	reqA.Props.LastModified = &tsA
	sessA, err := f.PrepareUpload(ctx, reqA)
	require.NoError(t, err)
	require.False(t, sessA.Props.RapidUploaded)
	// Direct DBFS CompleteUpload bypasses manager.verifyLocalEntityHash; mark
	// hash verified here to simulate a server-verified local upload.
	sessA.Props.HashVerified = true
	fileA, err := f.CompleteUpload(ctx, sessA)
	require.NoError(t, err)
	require.True(t, fileA.UpdatedAt().Equal(tsA), "fileA updated_at = %v, want %v", fileA.UpdatedAt(), tsA)

	entityID := sessA.EntityID
	origEntity := client.Entity.GetX(ctx, entityID)
	require.Equal(t, 1, origEntity.ReferenceCount)
	require.True(t, origEntity.UpdatedAt.Equal(tsA), "entity updated_at = %v, want %v", origEntity.UpdatedAt, tsA)
	require.Equal(t, int64(1024), client.User.GetX(ctx, u.ID).Storage)

	// 2. Rapid upload in dirB/copy1.flac with identical hash/size and tsB.
	reqB := uploadReq(t, f.hasher, u, "dirB/copy1.flac", 1024, dedupTestHash)
	reqB.Props.LastModified = &tsB
	sessB, err := f.PrepareUpload(ctx, reqB)
	require.NoError(t, err)
	require.True(t, sessB.Props.RapidUploaded)
	require.Equal(t, entityID, sessB.EntityID)
	require.NotNil(t, sessB.Props.LastModified)
	require.True(t, sessB.Props.LastModified.Equal(tsB))

	// 3. Rapid upload in dirC/copy2.flac with identical hash/size and tsC.
	reqC := uploadReq(t, f.hasher, u, "dirC/copy2.flac", 1024, dedupTestHash)
	reqC.Props.LastModified = &tsC
	sessC, err := f.PrepareUpload(ctx, reqC)
	require.NoError(t, err)
	require.True(t, sessC.Props.RapidUploaded)
	require.Equal(t, entityID, sessC.EntityID)
	require.NotNil(t, sessC.Props.LastModified)
	require.True(t, sessC.Props.LastModified.Equal(tsC))

	// Verify all three logical files exist in distinct folders with independent timestamps.
	rowA := client.File.Query().Where(entfile.ID(sessA.FileID)).WithParent().OnlyX(ctx)
	rowB := client.File.Query().Where(entfile.ID(sessB.FileID)).WithParent().OnlyX(ctx)
	rowC := client.File.Query().Where(entfile.ID(sessC.FileID)).WithParent().OnlyX(ctx)
	require.Equal(t, "original.flac", rowA.Name)
	require.Equal(t, "dirA", rowA.Edges.Parent.Name)
	require.True(t, rowA.UpdatedAt.Equal(tsA))
	require.Equal(t, "copy1.flac", rowB.Name)
	require.Equal(t, "dirB", rowB.Edges.Parent.Name)
	require.True(t, rowB.UpdatedAt.Equal(tsB))
	require.Equal(t, "copy2.flac", rowC.Name)
	require.Equal(t, "dirC", rowC.Edges.Parent.Name)
	require.True(t, rowC.UpdatedAt.Equal(tsC))
	require.Equal(t, entityID, rowA.PrimaryEntity)
	require.Equal(t, entityID, rowB.PrimaryEntity)
	require.Equal(t, entityID, rowC.PrimaryEntity)

	// Shared entity timestamp is untouched and refcount/quota reflect 3 logical files.
	entAfter := client.Entity.GetX(ctx, entityID)
	require.True(t, entAfter.UpdatedAt.Equal(tsA), "entity updated_at changed: got %v, want %v", entAfter.UpdatedAt, tsA)
	require.Equal(t, 3, entAfter.ReferenceCount)
	require.Equal(t, int64(3072), client.User.GetX(ctx, u.ID).Storage)

	// 4. Delete a rapid-uploaded copy (dirB/copy1.flac); original and copy2 stay intact.
	stale, _, err := f.Delete(ctx, []*fs.URI{reqB.Props.Uri})
	require.NoError(t, err)
	require.Empty(t, stale)
	require.False(t, client.File.Query().Where(entfile.ID(sessB.FileID)).ExistX(ctx))
	require.True(t, client.File.GetX(ctx, sessA.FileID).UpdatedAt.Equal(tsA))
	require.True(t, client.File.GetX(ctx, sessC.FileID).UpdatedAt.Equal(tsC))
	require.Equal(t, entityID, client.File.GetX(ctx, sessA.FileID).PrimaryEntity)
	require.Equal(t, entityID, client.File.GetX(ctx, sessC.FileID).PrimaryEntity)
	require.Equal(t, 2, client.Entity.GetX(ctx, entityID).ReferenceCount)
	require.Equal(t, int64(2048), client.User.GetX(ctx, u.ID).Storage)

	// 5. Delete the original file (dirA/original.flac); copy2 stays intact.
	stale, _, err = f.Delete(ctx, []*fs.URI{reqA.Props.Uri})
	require.NoError(t, err)
	require.Empty(t, stale)
	require.False(t, client.File.Query().Where(entfile.ID(sessA.FileID)).ExistX(ctx))
	reloadedC := client.File.Query().Where(entfile.ID(sessC.FileID)).WithParent().OnlyX(ctx)
	require.Equal(t, "copy2.flac", reloadedC.Name)
	require.Equal(t, "dirC", reloadedC.Edges.Parent.Name)
	require.Equal(t, entityID, reloadedC.PrimaryEntity)
	require.Equal(t, int64(1024), reloadedC.Size)
	require.True(t, reloadedC.UpdatedAt.Equal(tsC))
	require.Equal(t, 1, client.Entity.GetX(ctx, entityID).ReferenceCount)
	require.Equal(t, int64(1024), client.User.GetX(ctx, u.ID).Storage)

	// 6. Delete the final remaining file (dirC/copy2.flac); entity becomes recyclable.
	stale, _, err = f.Delete(ctx, []*fs.URI{reqC.Props.Uri})
	require.NoError(t, err)
	require.Len(t, stale, 1)
	require.Equal(t, entityID, stale[0].ID())
	require.Equal(t, 0, client.Entity.GetX(ctx, entityID).ReferenceCount)
	require.Equal(t, int64(0), client.User.GetX(ctx, u.ID).Storage)
}

func TestPrepareUploadRapidSkipsFullPolicyCapacity(t *testing.T) {
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := context.Background()

	u, p, f := dedupUploadFixture(t, client, "owner", 1<<40)
	// Cap policy at exactly 1024 bytes and fill it with one completed entity.
	client.StoragePolicy.UpdateOne(p).SetSettings(&types.PolicySetting{MaxTotalSize: 1024}).ExecX(ctx)
	seedCompletedEntity(t, client, u, p, dedupTestHash, 1024)

	// Rapid upload of identical content writes 0 new physical bytes -> succeeds.
	rapidReq := uploadReq(t, f.hasher, u, "rapid-full.txt", 1024, dedupTestHash)
	s, err := f.PrepareUpload(ctx, rapidReq)
	require.NoError(t, err)
	require.True(t, s.Props.RapidUploaded)

	// Non-rapid upload of 1024 new bytes -> rejected by policy capacity.
	normalReq := uploadReq(t, f.hasher, u, "new-full.txt", 1024, "")
	_, err = f.PrepareUpload(ctx, normalReq)
	require.ErrorIs(t, err, fs.ErrInsufficientCapacity)
}
