package explorer

import (
	"bytes"
	"context"
	"crypto/sha256"
	stdsql "database/sql"
	"encoding/hex"
	"net/http/httptest"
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

func TestLocalUploadLostResponseRetryAndActiveLeaseGuard(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "upload-retry.db")
	sqlDB, err := stdsql.Open("sqlite3", dbPath+"?_fk=1")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, sqlDB)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	ctx := context.Background()
	require.NoError(t, client.Schema.Create(ctx))

	logger := logging.NewConsoleLogger(logging.LevelError)
	hasher, err := hashid.New("upload-retry-salt")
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
		SetName("retry-local").
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule(filepath.ToSlash(storageDir) + "/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 0}).
		SaveX(ctx)
	group := client.Group.Create().
		SetName("users").
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1 << 20).
		SetStoragePolicies(policy).
		SaveX(ctx)
	mkUser := func(name string) *ent.User {
		u := client.User.Create().SetEmail(name + "@example.com").SetNick(name).SetGroup(group).SaveX(ctx)
		u = client.User.Query().Where(entuser.ID(u.ID)).WithGroup().OnlyX(ctx)
		client.File.Create().SetName(inventory.RootFolderName).SetType(int(types.FileTypeFolder)).SetOwner(u).SetStoragePolicies(policy).SaveX(ctx)
		return u
	}
	alice := mkUser("alice")
	bob := mkUser("bob")

	ctxFor := func(u *ent.User, body []byte) *gin.Context {
		engine := gin.New()
		engine.ContextWithFallback = true
		c := gin.CreateTestContextOnly(httptest.NewRecorder(), engine)
		c.Request = httptest.NewRequest("POST", "/api/v4/file/upload", bytes.NewReader(body))
		c.Request.ContentLength = int64(len(body))
		c.Request.Header.Set("Content-Length", strconv.Itoa(len(body)))
		util.WithValue(c, dependency.DepCtx{}, dep)
		util.WithValue(c, inventory.UserCtx{}, u)
		return c
	}

	payload := []byte("LOST-HTTP-RESPONSE-PAYLOAD")
	sum := sha256.Sum256(payload)
	hashHex := hex.EncodeToString(sum[:])
	srcTS := int64(1700000123000)
	fileURI := fs.NewMyUri(hashid.EncodeUserID(hasher, alice.ID)) + "/report.bin"

	// 1. Create session & upload chunk via actual UploadService.LocalUpload.
	sessResp, err := (&CreateUploadSessionService{
		Uri:          fileURI,
		Size:         int64(len(payload)),
		Hash:         hashHex,
		LastModified: &srcTS,
	}).Create(ctxFor(alice, nil))
	require.NoError(t, err)
	require.NotEmpty(t, sessResp.SessionID)

	upSvc := &UploadService{ID: sessResp.SessionID, Index: 0}
	require.NoError(t, upSvc.LocalUpload(ctxFor(alice, payload)))

	// 2. Simulate lost HTTP response: retry LocalUpload with exact same sessionId.
	// Must succeed idempotently without overwriting bytes or timestamps.
	require.NoError(t, upSvc.LocalUpload(ctxFor(alice, payload)))

	// Also ensure a retry with different bytes while Completed=true does NOT touch disk.
	require.NoError(t, upSvc.LocalUpload(ctxFor(alice, []byte("DIFFERENT-DO-NOT-WRITE"))))
	aliceFM := manager.NewFileManager(dep, alice)
	defer aliceFM.Recycle()
	parsedURI, err := fs.NewUriFromString(fileURI)
	require.NoError(t, err)
	f, err := aliceFM.Get(context.WithValue(ctx, inventory.UserCtx{}, alice), parsedURI)
	require.NoError(t, err)
	require.Equal(t, srcTS/1000, f.UpdatedAt().Unix())
	entRow := client.Entity.GetX(ctx, f.PrimaryEntityID())
	require.NotNil(t, entRow.Props)
	require.True(t, entRow.Props.HashVerified)
	require.Equal(t, 1, entRow.ReferenceCount)

	// 3. Another user retrying the same sessionId MUST be rejected.
	err = upSvc.LocalUpload(ctxFor(bob, payload))
	require.Error(t, err)
	var appErr serializer.AppError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, serializer.CodeUploadSessionExpired, appErr.Code)

	// 4. Retry after the committed file is deleted MUST NOT report false success.
	require.NoError(t, aliceFM.Delete(context.WithValue(ctx, inventory.UserCtx{}, alice), []*fs.URI{parsedURI}, fs.WithSkipSoftDelete(true)))
	err = upSvc.LocalUpload(ctxFor(alice, payload))
	require.Error(t, err)
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, serializer.CodeUploadSessionExpired, appErr.Code)

	// 5. Duplicate LocalUpload during an active Finalizing lease MUST fail with
	// ErrLockConflict BEFORE overwriting bytes on disk.
	activeURI := fs.NewMyUri(hashid.EncodeUserID(hasher, alice.ID)) + "/active.bin"
	activeResp, err := (&CreateUploadSessionService{
		Uri:  activeURI,
		Size: int64(len(payload)),
		Hash: hashHex,
	}).Create(ctxFor(alice, nil))
	require.NoError(t, err)
	rawActive, ok := kv.Get(manager.UploadSessionCachePrefix + activeResp.SessionID)
	require.True(t, ok)
	activeSess := rawActive.(fs.UploadSession)
	activeSess.Finalizing = true
	activeSess.FinalizingAt = time.Now()
	require.NoError(t, kv.Set(manager.UploadSessionCachePrefix+activeResp.SessionID, activeSess, 3600))

	err = (&UploadService{ID: activeResp.SessionID, Index: 0}).LocalUpload(ctxFor(alice, []byte("SHOULD-BE-BLOCKED")))
	require.Error(t, err)
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, serializer.CodeLockConflict, appErr.Code)
}
