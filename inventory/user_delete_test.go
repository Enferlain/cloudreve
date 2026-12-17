package inventory

import (
	"context"
	stdsql "database/sql"
	"path/filepath"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/aclentry"
	"github.com/cloudreve/Cloudreve/v4/ent/credittxn"
	"github.com/cloudreve/Cloudreve/v4/ent/davaccount"
	"github.com/cloudreve/Cloudreve/v4/ent/file"
	"github.com/cloudreve/Cloudreve/v4/ent/fsevent"
	"github.com/cloudreve/Cloudreve/v4/ent/giftcode"
	"github.com/cloudreve/Cloudreve/v4/ent/groupmembership"
	"github.com/cloudreve/Cloudreve/v4/ent/oauthgrant"
	"github.com/cloudreve/Cloudreve/v4/ent/passkey"
	"github.com/cloudreve/Cloudreve/v4/ent/paymentorder"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/schema"
	"github.com/cloudreve/Cloudreve/v4/ent/share"
	"github.com/cloudreve/Cloudreve/v4/ent/sharepurchase"
	"github.com/cloudreve/Cloudreve/v4/ent/sku"
	"github.com/cloudreve/Cloudreve/v4/ent/ssobinding"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/ent/usergrant"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
)

func openFKEnabledSQLite(t *testing.T) *ent.Client {
	t.Helper()
	db, err := stdsql.Open("sqlite3", filepath.Join(t.TempDir(), "user_delete.db")+"?_fk=1")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.NoError(t, client.Schema.Create(context.Background()))
	return client
}

func TestUserDeleteCleansBindingsMembershipsAndFKs(t *testing.T) {
	client := openFKEnabledSQLite(t)
	ctx := context.Background()

	uc := NewUserClient(client)
	fc := NewFileClient(client, conf.SQLiteDB, nil)
	sb := NewSsoBindingClient(client, conf.SQLiteDB)

	grp := client.Group.Create().SetName("user").SetPermissions(&boolset.BooleanSet{}).SaveX(ctx)
	extraGrp := client.Group.Create().SetName("family").SetPermissions(&boolset.BooleanSet{}).SaveX(ctx)
	policy := client.StoragePolicy.Create().
		SetName("local").
		SetType(string(types.PolicyTypeLocal)).
		SetDirNameRule("uploads").
		SetFileNameRule("{originname}").
		SetSettings(&types.PolicySetting{}).
		SaveX(ctx)

	owner := client.User.Create().SetEmail("owner@family.local").SetNick("Owner").SetGroupID(grp.ID).SaveX(ctx)
	collab := client.User.Create().SetEmail("collab@family.local").SetNick("Collab").SetGroupID(grp.ID).SaveX(ctx)
	buyer := client.User.Create().SetEmail("buyer@family.local").SetNick("Buyer").SetGroupID(grp.ID).SaveX(ctx)

	// SSO bindings (both active and previously unbound).
	provider := OIDCProviderKey("https://auth.family.local")
	_, err := sb.Bind(ctx, collab.ID, provider, "sub-collab")
	require.NoError(t, err)
	_, err = sb.Bind(ctx, collab.ID, SsoProviderQQ, "qq-temp")
	require.NoError(t, err)
	require.NoError(t, sb.Unbind(ctx, collab.ID, SsoProviderQQ))

	// Existing user-scoped rows.
	client.DavAccount.Create().SetName("dav").SetURI("cloudreve://my").SetPassword("pw").SetOptions(&boolset.BooleanSet{}).SetOwnerID(collab.ID).SaveX(ctx)
	client.Passkey.Create().SetCredentialID("cred-1").SetName("key").SetCredential(&webauthn.Credential{ID: []byte("1")}).SetUserID(collab.ID).SaveX(ctx)
	client.Task.Create().SetType("upload").SetPublicState(&types.TaskPublicState{}).SetUserTasks(collab.ID).SaveX(ctx)
	oauthApp := client.OAuthClient.Create().SetGUID("app-1").SetSecret("sec").SetName("App").SetRedirectUris([]string{}).SetScopes([]string{}).SetProps(&types.OAuthClientProps{}).SaveX(ctx)
	client.OAuthGrant.Create().SetUserID(collab.ID).SetClientID(oauthApp.ID).SetScopes([]string{"read"}).SaveX(ctx)

	// Previously missed FK-constrained rows referencing users.id.
	require.NoError(t, uc.UpsertMembership(ctx, collab.ID, extraGrp.ID, nil))
	client.UserGrant.Create().SetUserID(collab.ID).SetType(usergrant.TypeStorage).SetAmount(1024).SaveX(ctx)
	client.CreditTxn.Create().SetUserID(collab.ID).SetAmount(100).SetType(credittxn.TypeAdjust).SaveX(ctx)
	s := client.Sku.Create().SetName("Pack").SetType(sku.TypeStreamTraffic).SetAmount(1024).SetPrice(500).SaveX(ctx)
	client.PaymentOrder.Create().SetUserID(collab.ID).SetSkuID(s.ID).SetAmount(500).SaveX(ctx)
	client.FsEvent.Create().SetEvent("{}").SetSubscriber(uuid.Must(uuid.NewV4())).SetUserFsevent(collab.ID).SaveX(ctx)
	redeemedCode := client.GiftCode.Create().SetCode("GIFT-1").SetType(giftcode.TypePoints).SetAmount(50).SetUsedByID(collab.ID).SetUsedAt(time.Now()).SaveX(ctx)

	// Files: owner shared folder, file uploaded by collaborator into shared folder,
	// shared deduplicated entity, and collaborator's own root + file + symbolic shortcut.
	ownerRoot := client.File.Create().SetName(RootFolderName).SetType(int(types.FileTypeFolder)).SetOwnerID(owner.ID).SaveX(ctx)
	sharedDir := client.File.Create().SetName("Family Shared").SetType(int(types.FileTypeFolder)).SetOwnerID(owner.ID).SetParent(ownerRoot).SaveX(ctx)

	// Owner's file & collab's personal file share dedupEntity (refcount = 2).
	dedupEntity := client.Entity.Create().SetType(int(types.EntityTypeVersion)).SetSource("data/dedup.bin").SetSize(100).SetReferenceCount(2).SetCreatedBy(owner.ID).SetStoragePolicyEntities(policy.ID).SaveX(ctx)
	ownerFile := client.File.Create().SetName("owner.txt").SetType(int(types.FileTypeFile)).SetOwnerID(owner.ID).SetParent(sharedDir).SetSize(100).AddEntities(dedupEntity).SetPrimaryEntity(dedupEntity.ID).SaveX(ctx)

	// File uploaded by collab into owner's shared folder: File.OwnerID = owner, Entity.CreatedBy = collab.
	collabUploadEntity := client.Entity.Create().SetType(int(types.EntityTypeVersion)).SetSource("data/collab-in-shared.bin").SetSize(200).SetReferenceCount(1).SetCreatedBy(collab.ID).SetStoragePolicyEntities(policy.ID).SaveX(ctx)
	collabUploadFile := client.File.Create().SetName("collab-in-shared.txt").SetType(int(types.FileTypeFile)).SetOwnerID(owner.ID).SetParent(sharedDir).SetSize(200).AddEntities(collabUploadEntity).SetPrimaryEntity(collabUploadEntity.ID).SaveX(ctx)

	// Collab's own files and symbolic shortcut pointing to sharedDir.
	collabRoot := client.File.Create().SetName(RootFolderName).SetType(int(types.FileTypeFolder)).SetOwnerID(collab.ID).SaveX(ctx)
	collabOwnFile := client.File.Create().SetName("mine.txt").SetType(int(types.FileTypeFile)).SetOwnerID(collab.ID).SetParent(collabRoot).SetSize(100).AddEntities(dedupEntity).SetPrimaryEntity(dedupEntity.ID).SaveX(ctx)
	client.File.Create().SetName("shortcut").SetType(int(types.FileTypeFolder)).SetOwnerID(collab.ID).SetParent(sharedDir).SetIsSymbolic(true).SaveX(ctx)

	// ACL entries on sharedDir: group grant (kept) and user grant for collab (cleaned).
	perms := &boolset.BooleanSet{}
	boolset.Set(int(types.AclPermRead), true, perms)
	groupACL := client.AclEntry.Create().SetFileID(sharedDir.ID).SetSubjectType(aclentry.SubjectTypeGroup).SetSubjectID(extraGrp.ID).SetPermissions(perms).SaveX(ctx)
	userACL := client.AclEntry.Create().SetFileID(sharedDir.ID).SetSubjectType(aclentry.SubjectTypeUser).SetSubjectID(collab.ID).SetPermissions(perms).SaveX(ctx)

	// Shares & SharePurchases:
	// 1) owner shares ownerFile, bought by collab (buyer_id = collab.ID).
	ownerShare := client.Share.Create().SetUser(owner).SetFile(ownerFile).SaveX(ctx)
	client.SharePurchase.Create().SetShare(ownerShare).SetBuyer(collab).SetPoints(10).SetTicket("t-collab").SaveX(ctx)
	// 2) collab shares collabOwnFile, bought by buyer (share_id = collabShare.ID).
	collabShare := client.Share.Create().SetUser(collab).SetFile(collabOwnFile).SaveX(ctx)
	client.SharePurchase.Create().SetShare(collabShare).SetBuyer(buyer).SetPoints(10).SetTicket("t-buyer").SaveX(ctx)
	// 3) collab multi-file share (file_shares is nil, relies on user_shares).
	client.Share.Create().SetUser(collab).AddFiles(collabOwnFile).SaveX(ctx)

	// Run deletion in the same transaction flow as BatchUserService.Delete.
	txFC, tx, txCtx, err := WithTx(ctx, fc)
	require.NoError(t, err)
	txUC, _, txCtx, err := WithTx(txCtx, uc)
	require.NoError(t, err)

	require.NoError(t, txFC.DeleteByUser(txCtx, collab.ID))
	require.NoError(t, txUC.Delete(txCtx, collab.ID))
	require.NoError(t, Commit(tx))

	hardCtx := schema.SkipSoftDelete(ctx)

	// Collab user and all user-owned / user-linked FK rows must be gone.
	exists, err := client.User.Query().Where(user.ID(collab.ID)).Exist(hardCtx)
	require.NoError(t, err)
	require.False(t, exists)
	require.Zero(t, client.SsoBinding.Query().Where(ssobinding.UserID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.DavAccount.Query().Where(davaccount.OwnerID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.Passkey.Query().Where(passkey.UserID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.Task.Query().Where(task.UserTasks(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.OAuthGrant.Query().Where(oauthgrant.UserID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.GroupMembership.Query().Where(groupmembership.UserID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.UserGrant.Query().Where(usergrant.UserID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.CreditTxn.Query().Where(credittxn.UserID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.PaymentOrder.Query().Where(paymentorder.UserID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.SharePurchase.Query().Where(sharepurchase.BuyerID(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.Share.Query().Where(share.HasUserWith(user.ID(collab.ID))).CountX(hardCtx))
	require.Zero(t, client.FsEvent.Query().Where(fsevent.UserFsevent(collab.ID)).CountX(hardCtx))
	require.Zero(t, client.AclEntry.Query().Where(aclentry.ID(userACL.ID)).CountX(hardCtx))
	require.Zero(t, client.File.Query().Where(file.OwnerID(collab.ID)).CountX(hardCtx))

	// Files owned by owner — including the file uploaded by collab into sharedDir — are preserved!
	gotSharedDir, err := client.File.Get(ctx, sharedDir.ID)
	require.NoError(t, err)
	require.Equal(t, owner.ID, gotSharedDir.OwnerID)

	gotOwnerFile, err := client.File.Get(ctx, ownerFile.ID)
	require.NoError(t, err)
	require.Equal(t, owner.ID, gotOwnerFile.OwnerID)

	gotCollabUpload, err := client.File.Get(ctx, collabUploadFile.ID)
	require.NoError(t, err)
	require.Equal(t, owner.ID, gotCollabUpload.OwnerID)

	gotDedup := client.Entity.GetX(ctx, dedupEntity.ID)
	require.Equal(t, 1, gotDedup.ReferenceCount)

	gotCollabUploadEnt := client.Entity.GetX(ctx, collabUploadEntity.ID)
	require.Equal(t, 1, gotCollabUploadEnt.ReferenceCount)
	require.Zero(t, gotCollabUploadEnt.CreatedBy)

	// Group ACL, owner share, and gift code audit row remain intact.
	require.Equal(t, 1, client.AclEntry.Query().Where(aclentry.ID(groupACL.ID)).CountX(ctx))
	require.Equal(t, 1, client.Share.Query().Where(share.ID(ownerShare.ID)).CountX(ctx))
	gotGift := client.GiftCode.GetX(ctx, redeemedCode.ID)
	require.Zero(t, gotGift.UsedByID)

	// Same OIDC identity can be bound to a re-provisioned user immediately.
	reprovisioned := client.User.Create().SetEmail("collab2@family.local").SetNick("Collab2").SetGroupID(grp.ID).SaveX(ctx)
	rebound, err := sb.Bind(ctx, reprovisioned.ID, provider, "sub-collab")
	require.NoError(t, err)
	require.Equal(t, reprovisioned.ID, rebound.UserID)
}
