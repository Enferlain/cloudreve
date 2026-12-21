package explorer

import (
	"bytes"
	"context"
	"crypto/sha256"
	stdsql "database/sql"
	"encoding/hex"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	entuser "github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSlowFinalizationCancelRaceOverwriteAndLostResponseE2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fin-e2e.db")
	sqlDB, err := stdsql.Open("sqlite3", dbPath+"?_fk=1")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, sqlDB)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	ctx := context.Background()
	require.NoError(t, client.Schema.Create(ctx))

	logger := logging.NewConsoleLogger(logging.LevelError)
	hasher, err := hashid.New("fin-e2e-salt")
	require.NoError(t, err)
	kv := cache.NewMemoStore("", logger)
	cfg, err := conf.NewIniConfigProvider(filepath.Join(t.TempDir(), "conf.ini"), logger)
	require.NoError(t, err)

	dep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithConfigProvider(cfg),
		dependency.WithLogger(logger),
		dependency.WithKV(kv),
		dependency.WithHashIDEncoder(hasher),
		dependency.WithFileClient(inventory.NewFileClient(client, conf.SQLiteDB, hasher)),
		dependency.WithUserClient(inventory.NewUserClient(client)),
		dependency.WithSettingClient(inventory.NewSettingClient(client, kv)),
	)

	storageDir := t.TempDir()
	policy := client.StoragePolicy.Create().
		SetName("e2e-local").
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule(filepath.ToSlash(storageDir) + "/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 10}).
		SaveX(ctx)
	group := client.Group.Create().
		SetName("users").
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1 << 20).
		SetStoragePolicies(policy).
		SaveX(ctx)
	alice := client.User.Create().SetEmail("alice@e2e.local").SetNick("alice").SetGroup(group).SaveX(ctx)
	alice = client.User.Query().Where(entuser.ID(alice.ID)).WithGroup().OnlyX(ctx)
	client.File.Create().SetName(inventory.RootFolderName).SetType(int(types.FileTypeFolder)).SetOwner(alice).SetStoragePolicies(policy).SaveX(ctx)

	ctxFor := func(body []byte) *gin.Context {
		engine := gin.New()
		engine.ContextWithFallback = true
		c := gin.CreateTestContextOnly(httptest.NewRecorder(), engine)
		c.Request = httptest.NewRequest("POST", "/api/v4/file/upload", bytes.NewReader(body))
		c.Request.ContentLength = int64(len(body))
		c.Request.Header.Set("Content-Length", strconv.Itoa(len(body)))
		util.WithValue(c, dependency.DepCtx{}, dep)
		util.WithValue(c, inventory.UserCtx{}, alice)
		return c
	}

	readBytes := func(fileURI string) []byte {
		fm := manager.NewFileManager(dep, alice)
		defer fm.Recycle()
		u, err := fs.NewUriFromString(fileURI)
		require.NoError(t, err)
		aCtx := context.WithValue(ctx, inventory.UserCtx{}, alice)
		f, err := fm.Get(aCtx, u)
		require.NoError(t, err)
		es, err := fm.GetEntitySource(aCtx, f.PrimaryEntityID())
		require.NoError(t, err)
		defer es.Close()
		b, err := io.ReadAll(es)
		require.NoError(t, err)
		return b
	}

	sha := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}

	// 1. Upload initial version v1 (2 chunks of 10B = 20B).
	fileURI := fs.NewMyUri(hashid.EncodeUserID(hasher, alice.ID)) + "/doc.bin"
	v1Data := []byte("V1-AAAAAAA0123456789")
	v1TS := int64(1690000000000)
	v1Resp, err := (&CreateUploadSessionService{
		Uri:          fileURI,
		Size:         int64(len(v1Data)),
		Hash:         sha(v1Data),
		LastModified: &v1TS,
	}).Create(ctxFor(nil))
	require.NoError(t, err)
	require.NoError(t, (&UploadService{ID: v1Resp.SessionID, Index: 0}).LocalUpload(ctxFor(v1Data[:10])))
	require.NoError(t, (&UploadService{ID: v1Resp.SessionID, Index: 1}).LocalUpload(ctxFor(v1Data[10:])))
	require.Equal(t, v1Data, readBytes(fileURI))
	require.Equal(t, int64(len(v1Data)), client.User.GetX(ctx, alice.ID).Storage)

	// 2. Normal cancel of an overwrite upload BEFORE finalization preserves v1
	// bytes, timestamp, and releases temporary quota reservation.
	cancelResp, err := (&CreateUploadSessionService{
		Uri:        fileURI,
		Size:       20,
		EntityType: "version",
	}).Create(ctxFor(nil))
	require.NoError(t, err)
	require.Equal(t, int64(40), client.User.GetX(ctx, alice.ID).Storage)
	require.NoError(t, (&DeleteUploadSessionService{ID: cancelResp.SessionID, Uri: fileURI}).Delete(ctxFor(nil)))
	require.Equal(t, int64(20), client.User.GetX(ctx, alice.ID).Storage)
	require.Equal(t, v1Data, readBytes(fileURI))

	// 3. Slow overwrite finalization (v2) with concurrent duplicate final chunk
	// AND concurrent explicit/error-cleanup cancellation: both MUST return
	// CodeLockConflict (40073) without harming v1 or v2!
	v2Data := []byte("V2-BBBBBBB9876543210")
	v2TS := int64(1710000000000)
	v2Resp, err := (&CreateUploadSessionService{
		Uri:          fileURI,
		Size:         int64(len(v2Data)),
		Hash:         sha(v2Data),
		LastModified: &v2TS,
		EntityType:   "version",
	}).Create(ctxFor(nil))
	require.NoError(t, err)
	require.NoError(t, (&UploadService{ID: v2Resp.SessionID, Index: 0}).LocalUpload(ctxFor(v2Data[:10])))

	origLease := manager.SetFinalizationTimingForTest(120*time.Millisecond, 30*time.Millisecond)
	enteredVerify := make(chan struct{})
	releaseVerify := make(chan struct{})
	restoreOpen := manager.SetOpenForHashVerifyForTest(func(ctx context.Context, _ string, open func() (*os.File, error)) (*os.File, error) {
		close(enteredVerify)
		<-releaseVerify
		return open()
	})
	t.Cleanup(func() {
		origLease()
		restoreOpen()
	})

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- (&UploadService{ID: v2Resp.SessionID, Index: 1}).LocalUpload(ctxFor(v2Data[10:]))
	}()

	<-enteredVerify
	// Wait past initial un-renewed lease to verify heartbeat keeps lease alive.
	time.Sleep(200 * time.Millisecond)

	// Duplicate final chunk with corrupt bytes MUST return 40073 without touching disk.
	dupErr := (&UploadService{ID: v2Resp.SessionID, Index: 1}).LocalUpload(ctxFor([]byte("CORRUPT!!!")))
	require.Error(t, dupErr)
	var appErr serializer.AppError
	require.ErrorAs(t, dupErr, &appErr)
	require.Equal(t, serializer.CodeLockConflict, appErr.Code)

	// Explicit/automatic DELETE during active finalization MUST return 40073.
	cancelErr := (&DeleteUploadSessionService{ID: v2Resp.SessionID, Uri: fileURI}).Delete(ctxFor(nil))
	require.Error(t, cancelErr)
	require.ErrorAs(t, cancelErr, &appErr)
	require.Equal(t, serializer.CodeLockConflict, appErr.Code)

	close(releaseVerify)
	require.NoError(t, <-doneCh)

	// 4. Late cleanup DELETE and lost-response retry after commit MUST both
	// return nil and leave v2 bytes, timestamp, hash_verified, and quota intact.
	require.NoError(t, (&DeleteUploadSessionService{ID: v2Resp.SessionID, Uri: fileURI}).Delete(ctxFor(nil)))
	require.NoError(t, (&UploadService{ID: v2Resp.SessionID, Index: 1}).LocalUpload(ctxFor(v2Data[10:])))

	gotV2 := readBytes(fileURI)
	require.Equal(t, v2Data, gotV2)
	fm := manager.NewFileManager(dep, alice)
	defer fm.Recycle()
	parsedURI, err := fs.NewUriFromString(fileURI)
	require.NoError(t, err)
	f, err := fm.Get(context.WithValue(ctx, inventory.UserCtx{}, alice), parsedURI)
	require.NoError(t, err)
	require.Equal(t, v2TS/1000, f.UpdatedAt().Unix())
	entRow := client.Entity.GetX(ctx, f.PrimaryEntityID())
	require.NotNil(t, entRow.Props)
	require.True(t, entRow.Props.HashVerified)
	require.Equal(t, 1, entRow.ReferenceCount)
	require.Equal(t, int64(len(v2Data)), client.User.GetX(ctx, alice.ID).Storage)
}
