package explorer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gin-gonic/gin"
	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestFamilyAccountIsolationServices(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldW := util.UseWorkingDir
	util.UseWorkingDir = true
	t.Cleanup(func() { util.UseWorkingDir = oldW })
	t.Chdir(t.TempDir())

	ctx := context.Background()
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { _ = client.Close() })

	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(t.TempDir()+"/conf.ini", logger)
	require.NoError(t, err)
	kv := cache.NewMemoStore("", logger)
	hasher, err := hashid.New("family-isolation-salt")
	require.NoError(t, err)

	policy := client.StoragePolicy.Create().
		SetName("FamilyLocal").
		SetType(types.PolicyTypeLocal).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("uploads/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{}).
		SaveX(ctx)

	familyGroup := client.Group.Create().
		SetName("Family").
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(10 * 1024 * 1024).
		SetStoragePolicies(policy).
		SaveX(ctx)

	alice := client.User.Create().SetEmail("alice@family.local").SetNick("Alice").SetStatus(user.StatusActive).SetGroup(familyGroup).SaveX(ctx)
	bob := client.User.Create().SetEmail("bob@family.local").SetNick("Bob").SetStatus(user.StatusActive).SetGroup(familyGroup).SaveX(ctx)
	dep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithKV(kv),
		dependency.WithConfigProvider(cfg),
		dependency.WithLogger(logger),
		dependency.WithHashIDEncoder(hasher),
		dependency.WithSettingClient(inventory.NewSettingClient(client, kv)),
		dependency.WithUserClient(inventory.NewUserClient(client)),
		dependency.WithFileClient(inventory.NewFileClient(client, conf.SQLiteDB, hasher)),
	)

	loadUser := func(id int) *ent.User {
		uCtx := context.WithValue(ctx, inventory.LoadUserGroup{}, true)
		u, err := dep.UserClient().GetByID(uCtx, id)
		require.NoError(t, err)
		return u
	}
	alice = loadUser(alice.ID)
	bob = loadUser(bob.ID)

	for _, u := range []*ent.User{alice, bob} {
		client.File.Create().
			SetName(inventory.RootFolderName).
			SetType(int(types.FileTypeFolder)).
			SetOwner(u).
			SetStoragePolicies(policy).
			SaveX(ctx)
	}

	// Alice uploads a private file with a valid SHA-256 hash.
	secretData := []byte("ALICE-PRIVATE-FAMILY-DIARY")
	sum := sha256.Sum256(secretData)
	secretHash := hex.EncodeToString(sum[:])

	aCtx := context.WithValue(ctx, inventory.UserCtx{}, alice)
	aFM := manager.NewFileManager(dep, alice)
	defer aFM.Recycle()
	aRoot := fs.NewMyUri(hashid.EncodeUserID(hasher, alice.ID))
	secretURI, err := fs.NewUriFromString(aRoot + "/diary.txt")
	require.NoError(t, err)
	s, err := aFM.PrepareUpload(aCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             secretURI,
			Size:            int64(len(secretData)),
			Hash:            secretHash,
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.NoError(t, aFM.Upload(aCtx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(secretData)),
		Props: s.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, s.Policy, s))
	secretFile, err := aFM.CompleteUpload(aCtx, s)
	require.NoError(t, err)

	// Confirm owner-scoped hash verification marked the entity verified.
	entRow := client.Entity.GetX(ctx, secretFile.PrimaryEntityID())
	require.NotNil(t, entRow.Props)
	require.True(t, entRow.Props.HashVerified)

	makeGinCtx := func(u *ent.User, method, target string) *gin.Context {
		engine := gin.New()
		engine.ContextWithFallback = true
		gc := gin.CreateTestContextOnly(httptest.NewRecorder(), engine)
		gc.Request = httptest.NewRequest(method, target, nil)
		util.WithValue(gc, dependency.DepCtx{}, dep)
		util.WithValue(gc, inventory.UserCtx{}, u)
		return gc
	}

	// Bob attempts to browse, stat, fetch thumbnail, download URL, and copy Alice's private file.
	bRoot := fs.NewMyUri(hashid.EncodeUserID(hasher, bob.ID))
	_, err = (&ListFileService{Uri: aRoot, PageSize: 50}).List(makeGinCtx(bob, http.MethodGet, "/api/v4/file"))
	require.Error(t, err, "Bob must not list Alice's private directory")

	_, err = (&GetFileInfoService{Uri: secretURI.String()}).Get(makeGinCtx(bob, http.MethodGet, "/api/v4/file/info"))
	require.Error(t, err, "Bob must not stat Alice's private file")

	_, err = (&FileThumbService{Uri: secretURI.String()}).Get(makeGinCtx(bob, http.MethodGet, "/api/v4/file/thumb"))
	require.Error(t, err, "Bob must not fetch thumbnail for Alice's private file")

	_, err = (&FileURLService{Uris: []string{secretURI.String()}, Download: true}).Get(makeGinCtx(bob, http.MethodPost, "/api/v4/file/url"))
	require.Error(t, err, "Bob must not get download URL for Alice's private file")

	err = (&MoveFileService{Uris: []string{secretURI.String()}, Dst: bRoot, Copy: true}).Move(makeGinCtx(bob, http.MethodPost, "/api/v4/file/move"))
	require.Error(t, err, "Bob must not copy Alice's private file")

	_, err = (&GetDirectLinkService{Uris: []string{secretURI.String()}}).Get(makeGinCtx(bob, http.MethodPost, "/api/v4/file/source"))
	require.Error(t, err, "Bob must not create direct links for Alice's private file")

	// Owner-scoped dedup: Bob uploading identical content/hash MUST NOT link Alice's entity.
	bCtx := context.WithValue(ctx, inventory.UserCtx{}, bob)
	bFM := manager.NewFileManager(dep, bob)
	defer bFM.Recycle()
	bobURI, err := fs.NewUriFromString(bRoot + "/mine.txt")
	require.NoError(t, err)
	bSess, err := bFM.PrepareUpload(bCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             bobURI,
			Size:            int64(len(secretData)),
			Hash:            secretHash,
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.False(t, bSess.Props.RapidUploaded, "owner-scoped dedup must not cross family accounts")
	require.NotEqual(t, secretFile.PrimaryEntityID(), bSess.EntityID)

	// Private password-protected share: Bob without password cannot access it.
	privateShare := client.Share.Create().
		SetUser(alice).
		SetFile(client.File.GetX(ctx, secretFile.ID())).
		SetPassword("top-secret").
		SaveX(ctx)
	shareURI, err := fs.NewUriFromString("cloudreve://share/" + hashid.EncodeShareID(hasher, privateShare.ID) + "/diary.txt")
	require.NoError(t, err)
	_, err = (&GetFileInfoService{Uri: shareURI.String()}).Get(makeGinCtx(bob, http.MethodGet, "/api/v4/file/info"))
	require.Error(t, err, "Bob must not read password-protected share without password")

	// Deleted/revoked share: Bob cannot access even after knowing the share ID.
	client.Share.DeleteOneID(privateShare.ID).ExecX(ctx)
	_, err = (&FileURLService{Uris: []string{shareURI.String()}, Download: true}).Get(makeGinCtx(bob, http.MethodPost, "/api/v4/file/url"))
	require.Error(t, err, "Bob must not download from revoked share")

	// Alice can still read her own file normally.
	aInfo, err := (&GetFileInfoService{Uri: secretURI.String()}).Get(makeGinCtx(alice, http.MethodGet, "/api/v4/file/info"))
	require.NoError(t, err)
	require.Equal(t, "diary.txt", aInfo.Name)
}
