package admin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	stdsql "database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/aclentry"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/schema"
	"github.com/cloudreve/Cloudreve/v4/ent/ssobinding"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/auth"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs/dbfs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/setting"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	usersvc "github.com/cloudreve/Cloudreve/v4/service/user"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

type deleteLifecycleSettings struct {
	setting.Provider
	sso          *setting.SSO
	siteURL      *url.URL
	defaultGroup int
}

func (s *deleteLifecycleSettings) SSO(context.Context) *setting.SSO { return s.sso }
func (s *deleteLifecycleSettings) SiteURL(context.Context) *url.URL  { return s.siteURL }
func (s *deleteLifecycleSettings) DefaultGroup(context.Context) int  { return s.defaultGroup }
func (s *deleteLifecycleSettings) SiteBasic(context.Context) *setting.SiteBasic {
	return &setting.SiteBasic{ID: "nas-test", Name: "NAS"}
}
func (s *deleteLifecycleSettings) EmailFilter(context.Context) *setting.EmailFilter {
	return &setting.EmailFilter{Mode: setting.EmailFilterDisabled}
}
func (s *deleteLifecycleSettings) TokenAuth(context.Context) *setting.TokenAuth {
	return &setting.TokenAuth{
		AccessTokenTTL:  time.Hour,
		RefreshTokenTTL: 24 * time.Hour,
	}
}
func (s *deleteLifecycleSettings) DBFS(context.Context) *setting.DBFS {
	return &setting.DBFS{}
}
func (s *deleteLifecycleSettings) AuditLogEnabled(context.Context, int) bool { return false }
func (s *deleteLifecycleSettings) HashIDSalt(context.Context) string         { return "admin-delete-salt" }

func startTestOIDCIdP(t *testing.T, sub, email string, groupsFn func() []string) *httptest.Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	jwks, err := auth.OIDCJWKSet(pemKey)
	require.NoError(t, err)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(auth.OIDCDiscovery{
			Issuer:                srv.URL,
			AuthorizationEndpoint: srv.URL + "/authorize",
			TokenEndpoint:         srv.URL + "/token",
			UserinfoEndpoint:      srv.URL + "/userinfo",
			JWKSURI:               srv.URL + "/jwks.json",
		})
	})
	mux.HandleFunc("/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwks)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		nonce := r.FormValue("code")
		claims := jwt.MapClaims{
			"iss":            srv.URL,
			"aud":            "cloudreve-client",
			"sub":            sub,
			"nonce":          nonce,
			"email":          email,
			"email_verified": true,
			"groups":         groupsFn(),
			"exp":            time.Now().Add(5 * time.Minute).Unix(),
			"iat":            time.Now().Unix(),
		}
		if verifier := r.FormValue("code_verifier"); verifier != "" {
			sum := sha256.Sum256([]byte(verifier))
			claims["pkce_s256"] = base64.RawURLEncoding.EncodeToString(sum[:])
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = jwks.Keys[0].Kid
		signed, err := tok.SignedString(key)
		require.NoError(t, err)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at",
			"token_type":   "Bearer",
			"id_token":     signed,
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sub":            sub,
			"email":          email,
			"email_verified": true,
			"groups":         groupsFn(),
		})
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestDeleteOIDCCollaboratorPreservesSharedUploadsAndAllowsReprovision(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldW := util.UseWorkingDir
	util.UseWorkingDir = true
	t.Cleanup(func() { util.UseWorkingDir = oldW })
	t.Chdir(t.TempDir())

	db, err := stdsql.Open("sqlite3", filepath.Join(t.TempDir(), "nas.db")+"?_fk=1")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	require.NoError(t, client.Schema.Create(ctx))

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
	adminGroup := client.Group.Create().SetName("Admin").SetPermissions(adminPerms).
		SetMaxStorage(10 * 1024 * 1024).SetStoragePolicies(policy).SaveX(ctx)
	familyGroup := client.Group.Create().SetName("Family").SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(10 * 1024 * 1024).SetStoragePolicies(policy).SaveX(ctx)

	// User ID 1 is the local Admin who owns the shared folder.
	adminUser := client.User.Create().SetEmail("admin@family.local").SetNick("Admin").
		SetStatus(user.StatusActive).SetGroup(adminGroup).SaveX(ctx)

	idpGroups := []string{"family"}
	idp := startTestOIDCIdP(t, "authelia-sub-user2", "alice@family.local", func() []string { return idpGroups })

	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(t.TempDir()+"/conf.ini", logger)
	require.NoError(t, err)
	kv := cache.NewMemoStore("", logger)
	encoder, err := hashid.New("admin-delete-salt")
	require.NoError(t, err)
	siteURL, _ := url.Parse("https://nas.example.com")
	baseDep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithKV(kv),
		dependency.WithConfigProvider(cfg),
		dependency.WithLogger(logger),
		dependency.WithSettingClient(inventory.NewSettingClient(client, kv)),
	)
	settings := &deleteLifecycleSettings{
		Provider: baseDep.SettingProvider(),
		sso: &setting.SSO{
			Enabled:              true,
			Issuer:               idp.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
			AllowedGroups:        []string{"family"},
			GroupClaim:           "groups",
		},
		siteURL:      siteURL,
		defaultGroup: familyGroup.ID,
	}

	userClient := inventory.NewUserClient(client)
	fileClient := inventory.NewFileClient(client, conf.SQLiteDB, encoder)
	oauthClient := inventory.NewOAuthClientClient(client, conf.SQLiteDB)
	tokenAuth := auth.NewTokenAuth(encoder, settings, []byte("test-jwt-secret"), userClient, logger, kv, oauthClient)

	dep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithUserClient(userClient),
		dependency.WithFileClient(fileClient),
		dependency.WithSettingClient(inventory.NewSettingClient(client, kv)),
		dependency.WithKV(kv),
		dependency.WithConfigProvider(cfg),
		dependency.WithLogger(logger),
		dependency.WithSettingProvider(settings),
		dependency.WithHashIDEncoder(encoder),
		dependency.WithTokenAuth(tokenAuth),
	)

	// Admin root + shared folder with Family group ACL (R/C/U/D).
	_, err = fileClient.CreateFolder(ctx, nil, &inventory.CreateFolderParameters{Owner: adminUser.ID, Name: inventory.RootFolderName})
	require.NoError(t, err)
	adminRoot, err := fileClient.Root(ctx, adminUser)
	require.NoError(t, err)
	sharedFolder, err := fileClient.CreateFolder(ctx, adminRoot, &inventory.CreateFolderParameters{
		Owner: adminUser.ID,
		Name:  "Family Shared",
	})
	require.NoError(t, err)
	fullACL := &boolset.BooleanSet{}
	for _, p := range []types.AclPermission{types.AclPermRead, types.AclPermCreate, types.AclPermUpdate, types.AclPermDelete} {
		boolset.Set(int(p), true, fullACL)
	}
	client.AclEntry.Create().SetFileID(sharedFolder.ID).SetSubjectType(aclentry.SubjectTypeGroup).
		SetSubjectID(familyGroup.ID).SetPermissions(fullACL).SaveX(ctx)

	newCtx := func(req *http.Request, actor *ent.User) (*gin.Context, *httptest.ResponseRecorder) {
		engine := gin.New()
		engine.ContextWithFallback = true
		w := httptest.NewRecorder()
		c := gin.CreateTestContextOnly(w, engine)
		c.Request = req
		util.WithValue(c, dependency.DepCtx{}, dep)
		if actor != nil {
			util.WithValue(c, inventory.UserCtx{}, actor)
		}
		return c, w
	}

	// Admin also has a file in Family Shared, plus sharedFolder has Family group ACL.
	loadCtx := context.WithValue(ctx, inventory.LoadUserGroup{}, true)
	loadedAdmin, err := userClient.GetByID(loadCtx, adminUser.ID)
	require.NoError(t, err)
	ownerFM := manager.NewFileManager(dep, loadedAdmin)
	defer ownerFM.Recycle()
	ownerNoteURI, err := fs.NewUriFromString("cloudreve://my/Family Shared/owner-note.txt")
	require.NoError(t, err)
	const ownerContent = "owned by admin"
	_, err = ownerFM.Update(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{Uri: ownerNoteURI, Size: int64(len(ownerContent))},
		File:  io.NopCloser(strings.NewReader(ownerContent)),
	})
	require.NoError(t, err)

	oidcFlow := func() (*url.URL, string) {
		cLogin, wLogin := newCtx(httptest.NewRequest(http.MethodGet, "/api/v4/session/sso", nil), nil)
		(&usersvc.SSOLoginService{}).SSOLogin(cLogin)
		authLoc, err := url.Parse(wLogin.Header().Get("Location"))
		require.NoError(t, err)
		stateKey := authLoc.Query().Get("state")
		nonce := authLoc.Query().Get("nonce")
		require.NotEmpty(t, nonce)

		reqCB := httptest.NewRequest(http.MethodGet, "/api/v4/session/sso/callback", nil)
		for _, ck := range wLogin.Result().Cookies() {
			reqCB.AddCookie(ck)
		}
		cCB, wCB := newCtx(reqCB, nil)
		(&usersvc.SSOCallbackService{Code: nonce, State: stateKey}).SSOCallback(cCB)
		cbLoc, err := url.Parse(wCB.Header().Get("Location"))
		require.NoError(t, err)
		return cbLoc, cbLoc.Query().Get("ticket")
	}

	oidcLogin := func() *ent.User {
		cbLoc, ticket := oidcFlow()
		require.Empty(t, cbLoc.Query().Get("sso_error"))
		require.NotEmpty(t, ticket)

		cEx, _ := newCtx(httptest.NewRequest(http.MethodPost, "/", nil), nil)
		res, err := (&usersvc.SSOExchangeService{Ticket: ticket}).SSOExchange(cEx)
		require.NoError(t, err)
		loginResp := res.(*usersvc.BuiltinLoginResponse)

		uid, err := encoder.Decode(loginResp.User.ID, hashid.UserID)
		require.NoError(t, err)
		loadCtx := context.WithValue(ctx, inventory.LoadUserGroup{}, true)
		u, err := userClient.GetByID(loadCtx, uid)
		require.NoError(t, err)
		return u
	}

	// 1. OIDC provisions collaborator User ID 2 with sso_bindings row.
	collab := oidcLogin()
	require.Equal(t, 2, collab.ID)
	require.Equal(t, 1, client.SsoBinding.Query().Where(ssobinding.UserID(collab.ID)).CountX(ctx))

	// 2. Collaborator uploads a file into Admin's shared folder AND creates a personal file.
	collabFM := manager.NewFileManager(dep, collab)
	defer collabFM.Recycle()
	sharedURI, err := fs.NewUriFromString("cloudreve://shared_with_me/" + hashid.EncodeFileID(encoder, sharedFolder.ID) + "/shared-note.txt")
	require.NoError(t, err)
	const sharedContent = "uploaded by collaborator before deletion"
	_, err = collabFM.Update(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:  sharedURI,
			Size: int64(len(sharedContent)),
		},
		File: io.NopCloser(strings.NewReader(sharedContent)),
	})
	require.NoError(t, err)

	myURI, err := fs.NewUriFromString("cloudreve://my/personal.txt")
	require.NoError(t, err)
	_, err = collabFM.Update(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:  myURI,
			Size: 7,
		},
		File: io.NopCloser(strings.NewReader("private")),
	})
	require.NoError(t, err)

	// 3. Admin deletes User ID 2 via BatchUserService.Delete.
	cDel, _ := newCtx(httptest.NewRequest(http.MethodDelete, "/api/v3/admin/user", nil), loadedAdmin)
	require.NoError(t, (&BatchUserService{IDs: []int{collab.ID}}).Delete(cDel))

	// Verify collaborator and their SSO binding are gone.
	hardCtx := schema.SkipSoftDelete(ctx)
	exists, err := client.User.Query().Where(user.ID(collab.ID)).Exist(hardCtx)
	require.NoError(t, err)
	require.False(t, exists)
	require.Zero(t, client.SsoBinding.Query().Where(ssobinding.UserID(collab.ID)).CountX(hardCtx))

	// 4. Both Admin's own file and the file uploaded by deleted collaborator into
	// Admin's shared folder remain intact and readable by Admin; collaborator's personal file is gone.
	adminFM := manager.NewFileManager(dep, loadedAdmin)
	defer adminFM.Recycle()
	for uriStr, expected := range map[string]string{
		"cloudreve://my/Family Shared/owner-note.txt":  ownerContent,
		"cloudreve://my/Family Shared/shared-note.txt": sharedContent,
	} {
		parsedURI, err := fs.NewUriFromString(uriStr)
		require.NoError(t, err)
		f, err := adminFM.Get(ctx, parsedURI, dbfs.WithFileEntities())
		require.NoError(t, err)
		require.Equal(t, adminUser.ID, f.OwnerID())
		src, err := adminFM.GetEntitySource(ctx, f.PrimaryEntityID())
		require.NoError(t, err)
		body, err := io.ReadAll(src)
		require.NoError(t, src.Close())
		require.NoError(t, err)
		require.Equal(t, expected, string(body))
	}

	// 5. Re-provisioning fails if the user is no longer in an authorized IdP group.
	idpGroups = []string{"guests"}
	cbDenied, deniedTicket := oidcFlow()
	require.Equal(t, "sso_account_unavailable", cbDenied.Query().Get("sso_error"))
	require.Empty(t, deniedTicket)
	require.Equal(t, 1, client.User.Query().CountX(hardCtx))

	// 6. Same OIDC identity can provision a fresh account again once authorized by IdP.
	idpGroups = []string{"family"}
	reprovisioned := oidcLogin()
	require.Equal(t, "alice@family.local", reprovisioned.Email)
	require.Equal(t, 1, client.SsoBinding.Query().Where(ssobinding.UserID(reprovisioned.ID)).CountX(ctx))
}
