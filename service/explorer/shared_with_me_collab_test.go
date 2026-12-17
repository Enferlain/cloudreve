package explorer

import (
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/aclentry"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs/dbfs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
	"github.com/stretchr/testify/require"
)

func TestSharedWithMeCollaborativeEndToEnd(t *testing.T) {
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
	hasher, err := hashid.New("explorer-collab-test-salt")
	require.NoError(t, err)

	policy := client.StoragePolicy.Create().
		SetName("FamilyHDD").
		SetType(types.PolicyTypeLocal).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("uploads/{uid}/{path}").
		SetFileNameRule("{uid}_{randomkey8}_{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 1024}).
		SaveX(ctx)

	adminPerms := &boolset.BooleanSet{}
	boolset.Set(int(types.GroupPermissionIsAdmin), true, adminPerms)
	ownerGroup := client.Group.Create().SetName("Admin").SetPermissions(adminPerms).
		SetMaxStorage(10 * 1024 * 1024).SetStoragePolicies(policy).SaveX(ctx)
	familyGroup := client.Group.Create().SetName("Family").SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(10 * 1024 * 1024).SetStoragePolicies(policy).SaveX(ctx)
	plainGroup := client.Group.Create().SetName("Plain").SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(10 * 1024 * 1024).SetStoragePolicies(policy).SaveX(ctx)

	owner := client.User.Create().SetEmail("owner@family.local").SetNick("Owner").SetStatus(user.StatusActive).SetGroup(ownerGroup).SaveX(ctx)
	collab := client.User.Create().SetEmail("collab@family.local").SetNick("Collab").SetStatus(user.StatusActive).SetGroup(familyGroup).SaveX(ctx)
	reader := client.User.Create().SetEmail("reader@family.local").SetNick("Reader").SetStatus(user.StatusActive).SetGroup(plainGroup).SaveX(ctx)
	outsider := client.User.Create().SetEmail("outsider@family.local").SetNick("Outsider").SetStatus(user.StatusActive).SetGroup(plainGroup).SaveX(ctx)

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

	// Load users with eager group edge as auth middleware does.
	loadUser := func(id int) *ent.User {
		uCtx := context.WithValue(ctx, inventory.LoadUserGroup{}, true)
		u, err := dep.UserClient().GetByID(uCtx, id)
		require.NoError(t, err)
		return u
	}
	owner = loadUser(owner.ID)
	collab = loadUser(collab.ID)
	reader = loadUser(reader.ID)
	outsider = loadUser(outsider.ID)

	fc := dep.FileClient()
	for _, u := range []*ent.User{owner, collab, reader, outsider} {
		_, err := fc.CreateFolder(ctx, nil, &inventory.CreateFolderParameters{Owner: u.ID, Name: inventory.RootFolderName})
		require.NoError(t, err)
	}
	ownerRoot, err := fc.Root(ctx, owner)
	require.NoError(t, err)
	sharedFolder, err := fc.CreateFolder(ctx, ownerRoot, &inventory.CreateFolderParameters{
		Owner: owner.ID,
		Name:  "Family Shared",
	})
	require.NoError(t, err)

	fullACL := &boolset.BooleanSet{}
	for _, p := range []types.AclPermission{types.AclPermRead, types.AclPermCreate, types.AclPermUpdate, types.AclPermDelete} {
		boolset.Set(int(p), true, fullACL)
	}
	readACL := &boolset.BooleanSet{}
	boolset.Set(int(types.AclPermRead), true, readACL)

	client.AclEntry.Create().SetFileID(sharedFolder.ID).SetSubjectType(aclentry.SubjectTypeGroup).SetSubjectID(familyGroup.ID).SetPermissions(fullACL).SaveX(ctx)
	client.AclEntry.Create().SetFileID(sharedFolder.ID).SetSubjectType(aclentry.SubjectTypeUser).SetSubjectID(reader.ID).SetPermissions(readACL).SaveX(ctx)

	ctxFor := func(u *ent.User) *gin.Context {
		engine := gin.New()
		engine.ContextWithFallback = true
		c := gin.CreateTestContextOnly(httptest.NewRecorder(), engine)
		c.Request = httptest.NewRequest("GET", "/", nil)
		util.WithValue(c, dependency.DepCtx{}, dep)
		util.WithValue(c, inventory.UserCtx{}, u)
		return c
	}

	sharedID := hashid.EncodeFileID(hasher, sharedFolder.ID)
	folderURI := "cloudreve://shared_with_me/" + sharedID

	// 1. Listing as ordinary collaborator includes storage_policy, name, and write capabilities.
	listResp, err := (&ListFileService{Uri: folderURI}).List(ctxFor(collab))
	require.NoError(t, err)
	require.Equal(t, "Family Shared", listResp.Parent.Name)
	require.False(t, listResp.Parent.Owned)
	require.NotNil(t, listResp.StoragePolicy)
	require.Equal(t, "FamilyHDD", listResp.StoragePolicy.Name)
	require.NotEmpty(t, listResp.Props.Capability)

	// 2. Folder creation as collaborator succeeds.
	createdDir, err := (&CreateFileService{Uri: folderURI + "/Photos", Type: "folder"}).Create(ctxFor(collab))
	require.NoError(t, err)
	require.Equal(t, "Photos", createdDir.Name)

	// 3. Full local upload (CreateUploadSession -> Upload chunk -> CompleteUpload) & read back.
	payload := "collaborative nas upload check"
	fileURI := folderURI + "/Photos/note.txt"
	sessResp, err := (&CreateUploadSessionService{
		Uri:  fileURI,
		Size: int64(len(payload)),
	}).Create(ctxFor(collab))
	require.NoError(t, err)
	require.NotEmpty(t, sessResp.SessionID)
	require.NotNil(t, sessResp.StoragePolicy)

	cUpload := ctxFor(collab)
	cUpload.Request = httptest.NewRequest("POST", "/api/v4/file/upload", strings.NewReader(payload))
	cUpload.Request.ContentLength = int64(len(payload))
	cUpload.Request.Header.Set("Content-Length", fmt.Sprintf("%d", len(payload)))
	util.WithValue(cUpload, dependency.DepCtx{}, dep)
	util.WithValue(cUpload, inventory.UserCtx{}, collab)
	require.NoError(t, (&UploadService{ID: sessResp.SessionID, Index: 0}).LocalUpload(cUpload))

	// Verify collaborator can read the uploaded file back from local storage.
	parsedFileURI, err := fs.NewUriFromString(fileURI)
	require.NoError(t, err)
	collabFM := manager.NewFileManager(dep, collab)
	defer collabFM.Recycle()
	fMeta, err := collabFM.Get(ctxFor(collab), parsedFileURI, dbfs.WithFileEntities())
	require.NoError(t, err)
	require.Equal(t, int64(len(payload)), fMeta.Size())
	src, err := collabFM.GetEntitySource(ctxFor(collab), fMeta.PrimaryEntityID())
	require.NoError(t, err)
	defer src.Close()
	readBytes, err := io.ReadAll(src)
	require.NoError(t, err)
	require.Equal(t, payload, string(readBytes))

	// 4. Rename as collaborator succeeds.
	renamedResp, err := (&RenameFileService{Uri: fileURI, NewName: "renamed.txt"}).Rename(ctxFor(collab))
	require.NoError(t, err)
	require.Equal(t, "renamed.txt", renamedResp.Name)

	// 5. Permanent delete as collaborator succeeds.
	renamedURI := folderURI + "/Photos/renamed.txt"
	require.NoError(t, (&DeleteFileService{Uris: []string{renamedURI}, SkipSoftDelete: true}).Delete(ctxFor(collab)))

	subList, err := (&ListFileService{Uri: folderURI + "/Photos"}).List(ctxFor(collab))
	require.NoError(t, err)
	require.Empty(t, subList.Files)

	// 6. Read-only user can list/read, but cannot create/upload/rename/delete.
	roList, err := (&ListFileService{Uri: folderURI + "/Photos"}).List(ctxFor(reader))
	require.NoError(t, err)
	require.NotNil(t, roList.StoragePolicy)
	_, err = (&CreateFileService{Uri: folderURI + "/Blocked", Type: "folder"}).Create(ctxFor(reader))
	require.Error(t, err)
	_, err = (&CreateUploadSessionService{Uri: folderURI + "/blocked.txt", Size: 4}).Create(ctxFor(reader))
	require.Error(t, err)
	_, err = (&RenameFileService{Uri: folderURI + "/Photos", NewName: "Hijacked"}).Rename(ctxFor(reader))
	require.Error(t, err)
	require.Error(t, (&DeleteFileService{Uris: []string{folderURI + "/Photos"}, SkipSoftDelete: true}).Delete(ctxFor(reader)))

	// 7. Unauthorized outsider cannot list or mutate.
	_, err = (&ListFileService{Uri: folderURI}).List(ctxFor(outsider))
	require.Error(t, err)
	_, err = (&CreateFileService{Uri: folderURI + "/Outsider", Type: "folder"}).Create(ctxFor(outsider))
	require.Error(t, err)
	_, err = (&CreateUploadSessionService{Uri: folderURI + "/outsider.txt", Size: 4}).Create(ctxFor(outsider))
	require.Error(t, err)
}
