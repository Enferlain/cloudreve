package dbfs

import (
	"context"
	"testing"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/aclentry"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/lock"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	_ "modernc.org/sqlite"
	"github.com/stretchr/testify/require"
)

func aclPerms(perms ...types.AclPermission) *boolset.BooleanSet {
	bs := &boolset.BooleanSet{}
	for _, p := range perms {
		boolset.Set(int(p), true, bs)
	}
	return bs
}

func TestSharedWithMeCollaborativeACL(t *testing.T) {
	ctx := context.Background()
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { _ = client.Close() })

	logger := logging.NewConsoleLogger(logging.LevelError)
	hasher, err := hashid.New("shared-with-me-collab-salt")
	require.NoError(t, err)

	policy := client.StoragePolicy.Create().
		SetName("nas-hdd").
		SetType(types.PolicyTypeLocal).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("uploads/{uid}/{path}").
		SetFileNameRule("{uid}_{randomkey8}_{originname}").
		SetSettings(&types.PolicySetting{}).
		SaveX(ctx)

	adminPerms := &boolset.BooleanSet{}
	boolset.Set(int(types.GroupPermissionIsAdmin), true, adminPerms)
	ownerGroup := client.Group.Create().
		SetName("OwnerGroup").
		SetPermissions(adminPerms).
		SetMaxStorage(1024 * 1024).
		SetStoragePolicies(policy).
		SaveX(ctx)
	familyGroup := client.Group.Create().
		SetName("Family").
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1024 * 1024).
		SetStoragePolicies(policy).
		SaveX(ctx)
	otherGroup := client.Group.Create().
		SetName("Other").
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1024 * 1024).
		SetStoragePolicies(policy).
		SaveX(ctx)

	owner := client.User.Create().SetEmail("owner@family.local").SetNick("Owner").SetStatus(user.StatusActive).SetGroup(ownerGroup).SaveX(ctx)
	owner.SetGroup(ownerGroup)
	collab := client.User.Create().SetEmail("collab@family.local").SetNick("Collab").SetStatus(user.StatusActive).SetGroup(familyGroup).SetStorage(2000000).SaveX(ctx)
	collab.SetGroup(familyGroup)
	reader := client.User.Create().SetEmail("reader@family.local").SetNick("Reader").SetStatus(user.StatusActive).SetGroup(otherGroup).SaveX(ctx)
	reader.SetGroup(otherGroup)
	outsider := client.User.Create().SetEmail("outsider@family.local").SetNick("Outsider").SetStatus(user.StatusActive).SetGroup(otherGroup).SaveX(ctx)
	outsider.SetGroup(otherGroup)

	for _, u := range []*ent.User{owner, collab, reader, outsider} {
		client.File.Create().SetName(inventory.RootFolderName).SetType(int(types.FileTypeFolder)).SetOwner(u).SaveX(ctx)
	}

	ownerRoot := client.File.Query().Where().AllX(ctx)[0]
	_ = ownerRoot
	fc := inventory.NewFileClient(client, conf.SQLiteDB, hasher)
	ownerRootEnt, err := fc.Root(ctx, owner)
	require.NoError(t, err)

	sharedFolder, err := fc.CreateFolder(ctx, ownerRootEnt, &inventory.CreateFolderParameters{
		Owner: owner.ID,
		Name:  "Family Shared",
	})
	require.NoError(t, err)

	// Grant Family group Read/Create/Update/Delete ACL and Reader user Read-only ACL.
	client.AclEntry.Create().
		SetFileID(sharedFolder.ID).
		SetSubjectType(aclentry.SubjectTypeGroup).
		SetSubjectID(familyGroup.ID).
		SetPermissions(aclPerms(types.AclPermRead, types.AclPermCreate, types.AclPermUpdate, types.AclPermDelete)).
		SaveX(ctx)
	client.AclEntry.Create().
		SetFileID(sharedFolder.ID).
		SetSubjectType(aclentry.SubjectTypeUser).
		SetSubjectID(reader.ID).
		SetPermissions(aclPerms(types.AclPermRead)).
		SaveX(ctx)

	ls := lock.NewMemLS(hasher, logger)
	newFS := func(u *ent.User) *DBFS {
		return &DBFS{
			user:                u,
			navigators:          make(map[string]Navigator),
			fileClient:          fc,
			userClient:          inventory.NewUserClient(client),
			aclClient:           inventory.NewAclClient(client, conf.SQLiteDB),
			storagePolicyClient: inventory.NewStoragePolicyClient(client, nil),
			activityClient:      inventory.NewActivityClient(client, conf.SQLiteDB),
			settingClient:       dedupSettingProvider{scope: "off"},
			hasher:              hasher,
			l:                   logger,
			ls:                  ls,
			eventHub:            stubEventHub{},
		}
	}

	sharedID := hashid.EncodeFileID(hasher, sharedFolder.ID)
	sharedUri, err := fs.NewUriFromString("cloudreve://shared_with_me/" + sharedID)
	require.NoError(t, err)

	collabFS := newFS(collab)
	parentFile, listRes, err := collabFS.List(ctx, sharedUri)
	require.NoError(t, err)
	require.Equal(t, "Family Shared", parentFile.Name())
	require.NotNil(t, listRes.StoragePolicy, "owner group must be loaded so List resolves storage_policy")
	require.Equal(t, policy.ID, listRes.StoragePolicy.ID)
	require.True(t, listRes.Props.Capability.Enabled(int(NavigatorCapabilityCreateFile)))
	require.True(t, listRes.Props.Capability.Enabled(int(NavigatorCapabilityUploadFile)))
	require.True(t, listRes.Props.Capability.Enabled(int(NavigatorCapabilityRenameFile)))
	require.True(t, listRes.Props.Capability.Enabled(int(NavigatorCapabilityDeleteFile)))

	// Capacity(ctx, owner) must use owner.Storage (0), not collab.Storage (2000000 > MaxStorage).
	capInfo, err := collabFS.Capacity(ctx, parentFile.(*File).Owner())
	require.NoError(t, err)
	require.Equal(t, int64(0), capInfo.Used)

	// Collaborator can create folder, prepare upload, rename, and delete inside shared folder.
	subUri, _ := fs.NewUriFromString("cloudreve://shared_with_me/" + sharedID + "/Albums")
	created, err := collabFS.Create(ctx, subUri, types.FileTypeFolder)
	require.NoError(t, err)
	require.Equal(t, owner.ID, created.OwnerID())

	uploadUri, _ := fs.NewUriFromString("cloudreve://shared_with_me/" + sharedID + "/Albums/photo.txt")
	sess, err := collabFS.PrepareUpload(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{Uri: uploadUri, Size: 12},
	})
	require.NoError(t, err)
	require.Equal(t, policy.ID, sess.Policy.ID)
	_ = collabFS.Unlock(ctx, sess.LockToken)

	renamedUri, _ := fs.NewUriFromString("cloudreve://shared_with_me/" + sharedID + "/Albums/photo.txt")
	renamed, _, err := collabFS.Rename(ctx, renamedUri, "vacation.txt")
	require.NoError(t, err)
	require.Equal(t, "vacation.txt", renamed.Name())

	delUri, _ := fs.NewUriFromString("cloudreve://shared_with_me/" + sharedID + "/Albums/vacation.txt")
	_, _, err = collabFS.Delete(ctx, []*fs.URI{delUri}, fs.WithSkipSoftDelete(true))
	require.NoError(t, err)

	// Read-only user can list, but cannot mutate anything.
	readerFS := newFS(reader)
	_, readList, err := readerFS.List(ctx, sharedUri)
	require.NoError(t, err)
	require.NotNil(t, readList.StoragePolicy)
	require.False(t, readList.Props.Capability.Enabled(int(NavigatorCapabilityCreateFile)))

	roSub, _ := fs.NewUriFromString("cloudreve://shared_with_me/" + sharedID + "/Forbidden")
	_, err = readerFS.Create(ctx, roSub, types.FileTypeFolder)
	require.Error(t, err)
	_, err = readerFS.PrepareUpload(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{Uri: roSub, Size: 5},
	})
	require.Error(t, err)
	albumUri, _ := fs.NewUriFromString("cloudreve://shared_with_me/" + sharedID + "/Albums")
	_, _, err = readerFS.Rename(ctx, albumUri, "Hacked")
	require.Error(t, err)
	_, _, err = readerFS.Delete(ctx, []*fs.URI{albumUri}, fs.WithSkipSoftDelete(true))
	require.Error(t, err)

	// Unauthorized outsider cannot list or mutate.
	outsiderFS := newFS(outsider)
	_, _, err = outsiderFS.List(ctx, sharedUri)
	require.Error(t, err)
	_, err = outsiderFS.Create(ctx, roSub, types.FileTypeFolder)
	require.Error(t, err)
	_, _, err = outsiderFS.Rename(ctx, albumUri, "Hacked")
	require.Error(t, err)
	_, _, err = outsiderFS.Delete(ctx, []*fs.URI{albumUri}, fs.WithSkipSoftDelete(true))
	require.Error(t, err)
}
