package user

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/auth"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/pkg/setting"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestCheckEmailAllowed(t *testing.T) {
	tests := []struct {
		name    string
		filter  *setting.EmailFilter
		email   string
		wantErr bool
		code    int
	}{
		{
			name:   "disabled filter allows any domain",
			filter: &setting.EmailFilter{Mode: setting.EmailFilterDisabled},
			email:  "a@anything.com",
		},
		{
			name: "whitelist allows listed domain",
			filter: &setting.EmailFilter{
				Mode: setting.EmailFilterWhitelist,
				List: []string{"example.com"},
			},
			email: "a@example.com",
		},
		{
			name: "whitelist allows subdomain of listed domain",
			filter: &setting.EmailFilter{
				Mode: setting.EmailFilterWhitelist,
				List: []string{"example.com"},
			},
			email: "a@mail.example.com",
		},
		{
			name: "whitelist rejects unlisted domain",
			filter: &setting.EmailFilter{
				Mode: setting.EmailFilterWhitelist,
				List: []string{"example.com"},
			},
			email:   "a@other.com",
			wantErr: true,
			code:    serializer.CodeParamErr,
		},
		{
			name: "whitelist does not suffix-match partial domain",
			filter: &setting.EmailFilter{
				Mode: setting.EmailFilterWhitelist,
				List: []string{"ample.com"},
			},
			email:   "a@example.com",
			wantErr: true,
			code:    serializer.CodeParamErr,
		},
		{
			name: "blacklist rejects listed domain",
			filter: &setting.EmailFilter{
				Mode: setting.EmailFilterBlacklist,
				List: []string{"spam.com"},
			},
			email:   "a@spam.com",
			wantErr: true,
			code:    serializer.CodeEmailProviderBaned,
		},
		{
			name: "blacklist rejects subdomain of listed domain",
			filter: &setting.EmailFilter{
				Mode: setting.EmailFilterBlacklist,
				List: []string{"spam.com"},
			},
			email:   "a@mx.spam.com",
			wantErr: true,
			code:    serializer.CodeEmailProviderBaned,
		},
		{
			name: "blacklist allows unlisted domain",
			filter: &setting.EmailFilter{
				Mode: setting.EmailFilterBlacklist,
				List: []string{"spam.com"},
			},
			email: "a@ok.com",
		},
		{
			name: "sub-address rejected when disabled",
			filter: &setting.EmailFilter{
				Mode:              setting.EmailFilterDisabled,
				DisableSubAddress: true,
			},
			email:   "a+tag@example.com",
			wantErr: true,
			code:    serializer.CodeParamErr,
		},
		{
			name: "sub-address allowed when enabled",
			filter: &setting.EmailFilter{
				Mode:              setting.EmailFilterDisabled,
				DisableSubAddress: false,
			},
			email: "a+tag@example.com",
		},
		{
			name: "custom sub-address chars rejected",
			filter: &setting.EmailFilter{
				Mode:              setting.EmailFilterDisabled,
				DisableSubAddress: true,
				SubAddressChars:   "+-.",
			},
			email:   "a-tag@example.com",
			wantErr: true,
			code:    serializer.CodeParamErr,
		},
		{
			name: "custom sub-address chars allow plain local part",
			filter: &setting.EmailFilter{
				Mode:              setting.EmailFilterDisabled,
				DisableSubAddress: true,
				SubAddressChars:   "+-.",
			},
			email: "user@example.com",
		},
		{
			name: "dot in domain not treated as sub-address",
			filter: &setting.EmailFilter{
				Mode:              setting.EmailFilterDisabled,
				DisableSubAddress: true,
				SubAddressChars:   "+-.",
			},
			email: "user@mail.example.com",
		},
		{
			name:    "invalid email rejected",
			filter:  &setting.EmailFilter{Mode: setting.EmailFilterDisabled},
			email:   "not-an-email",
			wantErr: true,
			code:    serializer.CodeParamErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckEmailAllowed(tt.filter, tt.email)
			if tt.wantErr {
				require.Error(t, err)
				if appErr, ok := err.(serializer.AppError); ok {
					require.Equal(t, tt.code, appErr.Code)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSanitizeSSORedirect(t *testing.T) {
	require.Equal(t, "", sanitizeSSORedirect(""))
	require.Equal(t, "", sanitizeSSORedirect("https://evil.com"))
	require.Equal(t, "", sanitizeSSORedirect("//evil.com"))
	require.Equal(t, "", sanitizeSSORedirect("evil.com/path"))
	require.Equal(t, "/home", sanitizeSSORedirect("/home"))
	require.Equal(t, "/share/s/abc", sanitizeSSORedirect("/share/s/abc"))
}

func TestFirstEmailClaim(t *testing.T) {
	require.Equal(t, "user@corp.com", firstEmailClaim("User@Corp.com"))
	require.Equal(t, "user@corp.com", firstEmailClaim("  User@Corp.COM  "))
	require.Equal(t, "user@corp.com", firstEmailClaim("", `CORP\user`, "user@corp.com"))
	require.Equal(t, "", firstEmailClaim("", `CORP\user`, "not-an-email"))
	require.Equal(t, "", firstEmailClaim())
}

func TestCheckLoginIPWhitelist(t *testing.T) {
	group := func(list ...string) *ent.Group {
		return &ent.Group{Settings: &types.GroupSetting{LoginIPWhitelist: list}}
	}

	// Empty whitelist allows everything.
	require.NoError(t, checkLoginIPWhitelist("1.2.3.4", nil))
	require.NoError(t, checkLoginIPWhitelist("1.2.3.4", group()))

	// Exact IP match.
	require.NoError(t, checkLoginIPWhitelist("10.0.0.5", group("10.0.0.5", "192.168.0.0/16")))
	require.Error(t, checkLoginIPWhitelist("10.0.0.6", group("10.0.0.5")))

	// CIDR ranges, v4 and v6.
	require.NoError(t, checkLoginIPWhitelist("192.168.1.9", group("192.168.0.0/16")))
	require.NoError(t, checkLoginIPWhitelist("fd00::42", group("fd00::/8")))
	require.Error(t, checkLoginIPWhitelist("8.8.8.8", group("192.168.0.0/16", "fd00::/8")))

	// Malformed entries are skipped rather than locking everyone out.
	require.NoError(t, checkLoginIPWhitelist("1.2.3.4", group("not-an-ip", "1.2.3.4")))
}

type ssoTestSettings struct {
	setting.Provider
	sso          *setting.SSO
	siteURL      *url.URL
	defaultGroup int
}

func (s *ssoTestSettings) SSO(context.Context) *setting.SSO    { return s.sso }
func (s *ssoTestSettings) SiteURL(context.Context) *url.URL     { return s.siteURL }
func (s *ssoTestSettings) DefaultGroup(context.Context) int     { return s.defaultGroup }
func (s *ssoTestSettings) SiteBasic(context.Context) *setting.SiteBasic {
	return &setting.SiteBasic{ID: "test-site-id", Name: "Test"}
}
func (s *ssoTestSettings) EmailFilter(context.Context) *setting.EmailFilter {
	return &setting.EmailFilter{Mode: setting.EmailFilterDisabled}
}
func (s *ssoTestSettings) TokenAuth(context.Context) *setting.TokenAuth {
	return &setting.TokenAuth{
		AccessTokenTTL:  time.Hour,
		RefreshTokenTTL: 24 * time.Hour,
	}
}
func (s *ssoTestSettings) AuditLogEnabled(context.Context, int) bool { return false }
func (s *ssoTestSettings) HashIDSalt(context.Context) string         { return "test-hashid-salt" }

type mockOIDCIdP struct {
	server           *httptest.Server
	pemKey           string
	jwks             *auth.JWKSet
	lastCodeVerifier string
	idTokenClaims    func(nonce string) jwt.MapClaims
	userInfoPayload  func() map[string]any
}

func newMockOIDCIdP(t *testing.T) *mockOIDCIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	jwks, err := auth.OIDCJWKSet(pemKey)
	require.NoError(t, err)

	idp := &mockOIDCIdP{pemKey: pemKey, jwks: jwks}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(auth.OIDCDiscovery{
			Issuer:                idp.server.URL,
			AuthorizationEndpoint: idp.server.URL + "/authorize",
			TokenEndpoint:         idp.server.URL + "/token",
			UserinfoEndpoint:      idp.server.URL + "/userinfo",
			JWKSURI:               idp.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(idp.jwks)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		idp.lastCodeVerifier = r.FormValue("code_verifier")
		nonce := r.FormValue("code")
		claims := idp.idTokenClaims(nonce)
		if _, ok := claims["iss"]; !ok {
			claims["iss"] = idp.server.URL
		}
		if _, ok := claims["aud"]; !ok {
			claims["aud"] = "cloudreve-client"
		}
		if _, ok := claims["exp"]; !ok {
			claims["exp"] = time.Now().Add(time.Hour).Unix()
		}
		if _, ok := claims["iat"]; !ok {
			claims["iat"] = time.Now().Unix()
		}
		if _, ok := claims["nonce"]; !ok {
			claims["nonce"] = nonce
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = idp.jwks.Keys[0].Kid
		signed, err := tok.SignedString(key)
		require.NoError(t, err)
		_ = json.NewEncoder(w).Encode(auth.OIDCTokenResponse{
			AccessToken: "at-123",
			TokenType:   "Bearer",
			ExpiresIn:   3600,
			IDToken:     signed,
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if idp.userInfoPayload == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(idp.userInfoPayload())
	})
	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

func newSSOTestHarness(t *testing.T, sso *setting.SSO) (dependency.Dep, *ent.Client, cache.Driver, *ent.Group) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { _ = client.Close() })

	ctx := context.Background()
	group, err := client.Group.Create().
		SetName("Default").
		SetPermissions(&boolset.BooleanSet{}).
		SetSettings(&types.GroupSetting{}).
		Save(ctx)
	require.NoError(t, err)

	siteURL, err := url.Parse("https://nas.example.com")
	require.NoError(t, err)
	settings := &ssoTestSettings{
		sso:          sso,
		siteURL:      siteURL,
		defaultGroup: group.ID,
	}

	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(t.TempDir()+"/conf.ini", logger)
	require.NoError(t, err)
	kv := cache.NewMemoStore("", logger)
	encoder, err := hashid.New("test-hashid-salt")
	require.NoError(t, err)
	userClient := inventory.NewUserClient(client)
	oauthClient := inventory.NewOAuthClientClient(client, conf.SQLiteDB)
	tokenAuth := auth.NewTokenAuth(encoder, settings, []byte("test-jwt-secret"), userClient, logger, kv, oauthClient)

	dep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithUserClient(userClient),
		dependency.WithKV(kv),
		dependency.WithConfigProvider(cfg),
		dependency.WithLogger(logger),
		dependency.WithSettingProvider(settings),
		dependency.WithHashIDEncoder(encoder),
		dependency.WithTokenAuth(tokenAuth),
	)
	return dep, client, kv, group
}

func ssoGinCtx(dep dependency.Dep, req *http.Request) (*gin.Context, *httptest.ResponseRecorder) {
	engine := gin.New()
	engine.ContextWithFallback = true
	w := httptest.NewRecorder()
	c := gin.CreateTestContextOnly(w, engine)
	c.Request = req
	util.WithValue(c, dependency.DepCtx{}, dep)
	return c, w
}

func runSSOFlow(t *testing.T, dep dependency.Dep, kv cache.Driver, withCookie bool) (*httptest.ResponseRecorder, *url.URL) {
	t.Helper()
	// Step 1: SSOLogin
	cLogin, wLogin := ssoGinCtx(dep, httptest.NewRequest(http.MethodGet, "/api/v4/session/sso?redirect=/files", nil))
	(&SSOLoginService{Redirect: "/files"}).SSOLogin(cLogin)
	require.Equal(t, http.StatusFound, wLogin.Code)

	authLoc, err := url.Parse(wLogin.Header().Get("Location"))
	require.NoError(t, err)
	stateKey := authLoc.Query().Get("state")
	require.NotEmpty(t, stateKey)
	codeChallenge := authLoc.Query().Get("code_challenge")
	require.NotEmpty(t, codeChallenge)
	require.Equal(t, "S256", authLoc.Query().Get("code_challenge_method"))

	rawState, ok := kv.Get(stateKey)
	require.True(t, ok)
	st := rawState.(ssoState)
	sum := sha256.Sum256([]byte(st.CodeVerifier))
	require.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:]), codeChallenge)

	// Step 2: SSOCallback (mock passes nonce back as code so token endpoint stamps it)
	reqCb := httptest.NewRequest(http.MethodGet, "/api/v4/session/sso/callback", nil)
	if withCookie {
		for _, ck := range wLogin.Result().Cookies() {
			if ck.Name == ssoStateCookieName {
				require.True(t, ck.HttpOnly)
				require.True(t, ck.Secure)
				require.Equal(t, http.SameSiteLaxMode, ck.SameSite)
				reqCb.AddCookie(ck)
			}
		}
	}
	cCb, wCb := ssoGinCtx(dep, reqCb)
	(&SSOCallbackService{Code: st.Nonce, State: stateKey}).SSOCallback(cCb)
	require.Equal(t, http.StatusFound, wCb.Code)
	cbLoc, err := url.Parse(wCb.Header().Get("Location"))
	require.NoError(t, err)
	return wCb, cbLoc
}

func TestSSOHardeningFlows(t *testing.T) {
	t.Run("PKCE, browser cookie binding, atomic ticket, and revocable session", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{
				"sub":            "idp-user-1",
				"email":          "alice@family.local",
				"email_verified": true,
				"name":           "Alice",
			}
		}
		dep, _, kv, _ := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			ClientSecret:         "secret",
			Scopes:               "openid profile email",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
		})

		_, cbLoc := runSSOFlow(t, dep, kv, true)
		require.Empty(t, cbLoc.Query().Get("sso_error"))
		ticket := cbLoc.Query().Get("ticket")
		require.NotEmpty(t, ticket)
		require.NotEmpty(t, idp.lastCodeVerifier)

		// Exchange succeeds once and fails on replay.
		cEx, _ := ssoGinCtx(dep, httptest.NewRequest(http.MethodPost, "/api/v4/session/sso/exchange", nil))
		res, err := (&SSOExchangeService{Ticket: ticket}).SSOExchange(cEx)
		require.NoError(t, err)
		loginResp := res.(*BuiltinLoginResponse)
		require.Equal(t, "alice@family.local", loginResp.User.Email)

		_, err = (&SSOExchangeService{Ticket: ticket}).SSOExchange(cEx)
		require.Error(t, err)

		// Access token is revocable and immediately invalidated by SignOut.
		verifyReq := func() error {
			cVer, _ := ssoGinCtx(dep, httptest.NewRequest(http.MethodGet, "/api/v4/user/me", nil))
			cVer.Request.Header.Set(auth.AuthorizationHeader, auth.TokenHeaderPrefix+loginResp.Token.AccessToken)
			_, err := dep.TokenAuth().VerifyAndRetrieveUser(cVer)
			return err
		}
		require.NoError(t, verifyReq())

		cOut, _ := ssoGinCtx(dep, httptest.NewRequest(http.MethodDelete, "/api/v4/session/token", nil))
		_, err = (&RefreshTokenService{RefreshToken: loginResp.Token.RefreshToken}).Delete(cOut)
		require.NoError(t, err)
		require.Error(t, verifyReq())
	})

	t.Run("missing browser cookie rejected (login CSRF blocked)", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{"sub": "u1", "email": "a@family.local", "email_verified": true}
		}
		dep, _, kv, _ := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
		})
		_, cbLoc := runSSOFlow(t, dep, kv, false)
		require.Equal(t, "sso_state_expired", cbLoc.Query().Get("sso_error"))
		require.Empty(t, cbLoc.Query().Get("ticket"))
	})

	t.Run("unverified email rejected by default", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{"sub": "u1", "email": "a@family.local", "email_verified": false}
		}
		dep, _, kv, _ := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
		})
		_, cbLoc := runSSOFlow(t, dep, kv, true)
		require.Equal(t, "sso_email_unverified", cbLoc.Query().Get("sso_error"))
	})

	t.Run("existing local account not auto-linked by email by default", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{"sub": "attacker-sub", "email": "admin@test.local", "email_verified": true}
		}
		dep, _, kv, group := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
			AutoLinkByEmail:      false,
		})
		_, err := dep.UserClient().Create(context.Background(), &inventory.NewUserArgs{
			Email:   "admin@test.local",
			Nick:    "Admin",
			Status:  user.StatusActive,
			GroupID: group.ID,
		})
		require.NoError(t, err)

		_, cbLoc := runSSOFlow(t, dep, kv, true)
		require.Equal(t, "sso_account_unavailable", cbLoc.Query().Get("sso_error"))
	})

	t.Run("permanent (issuer, subject) binding survives email change", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		email := "initial@family.local"
		sub := "stable-sub-42"
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{"sub": sub, "email": email, "email_verified": true}
		}
		dep, _, kv, _ := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
		})

		_, cb1 := runSSOFlow(t, dep, kv, true)
		cEx, _ := ssoGinCtx(dep, httptest.NewRequest(http.MethodPost, "/", nil))
		r1, err := (&SSOExchangeService{Ticket: cb1.Query().Get("ticket")}).SSOExchange(cEx)
		require.NoError(t, err)
		u1 := r1.(*BuiltinLoginResponse).User

		// Change email at IdP: same (issuer, sub) resolves the same user.
		email = "renamed@family.local"
		_, cb2 := runSSOFlow(t, dep, kv, true)
		r2, err := (&SSOExchangeService{Ticket: cb2.Query().Get("ticket")}).SSOExchange(cEx)
		require.NoError(t, err)
		require.Equal(t, u1.ID, r2.(*BuiltinLoginResponse).User.ID)

		// Different sub claiming original email cannot hijack u1.
		sub = "other-sub-99"
		email = "initial@family.local"
		_, cb3 := runSSOFlow(t, dep, kv, true)
		require.Equal(t, "sso_account_unavailable", cb3.Query().Get("sso_error"))
	})

	t.Run("userinfo subject mismatch rejected", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{"sub": "id-token-sub"}
		}
		idp.userInfoPayload = func() map[string]any {
			return map[string]any{
				"sub":            "different-userinfo-sub",
				"email":          "u@family.local",
				"email_verified": true,
			}
		}
		dep, _, kv, _ := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
		})
		_, cbLoc := runSSOFlow(t, dep, kv, true)
		require.Equal(t, "sso_token_invalid", cbLoc.Query().Get("sso_error"))
	})

	t.Run("provisioning restricted to authorized IdP groups", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		groups := []string{"guests"}
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{
				"sub":            "group-user",
				"email":          "member@family.local",
				"email_verified": true,
				"groups":         groups,
			}
		}
		dep, _, kv, _ := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
			AllowedGroups:        []string{"family", "nas-users"},
			GroupClaim:           "groups",
		})

		_, cbDenied := runSSOFlow(t, dep, kv, true)
		require.Equal(t, "sso_account_unavailable", cbDenied.Query().Get("sso_error"))

		groups = []string{"family"}
		_, cbAllowed := runSSOFlow(t, dep, kv, true)
		require.Empty(t, cbAllowed.Query().Get("sso_error"))
		require.NotEmpty(t, cbAllowed.Query().Get("ticket"))

		// Removing an already-bound user from allowed IdP groups must revoke SSO login.
		groups = []string{"guests"}
		_, cbRevoked := runSSOFlow(t, dep, kv, true)
		require.Equal(t, "sso_account_unavailable", cbRevoked.Query().Get("sso_error"))
	})

	t.Run("email auto-link also enforces allowed IdP groups", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{
				"sub":            "autolink-nonmember",
				"email":          "existing@family.local",
				"email_verified": true,
				"groups":         []string{"guests"},
			}
		}
		dep, _, kv, group := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
			AutoLinkByEmail:      true,
			AllowedGroups:        []string{"family"},
			GroupClaim:           "groups",
		})
		_, err := dep.UserClient().Create(context.Background(), &inventory.NewUserArgs{
			Email:   "existing@family.local",
			Nick:    "Existing",
			Status:  user.StatusActive,
			GroupID: group.ID,
		})
		require.NoError(t, err)

		_, cbDenied := runSSOFlow(t, dep, kv, true)
		require.Equal(t, "sso_account_unavailable", cbDenied.Query().Get("sso_error"))
	})

	t.Run("userinfo email_verified accepted when ID token supplies email only", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{
				"sub":   "userinfo-verified-sub",
				"email": "verified-via-ui@family.local",
			}
		}
		idp.userInfoPayload = func() map[string]any {
			return map[string]any{
				"sub":            "userinfo-verified-sub",
				"email":          "verified-via-ui@family.local",
				"email_verified": true,
			}
		}
		dep, _, kv, _ := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
		})
		_, cbLoc := runSSOFlow(t, dep, kv, true)
		require.Empty(t, cbLoc.Query().Get("sso_error"))
		require.NotEmpty(t, cbLoc.Query().Get("ticket"))
	})

	t.Run("missing or wrong browser cookie does not burn valid KV state", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{"sub": "cookie-check-sub", "email": "ck@family.local", "email_verified": true}
		}
		dep, _, kv, _ := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
		})
		cLogin, wLogin := ssoGinCtx(dep, httptest.NewRequest(http.MethodGet, "/api/v4/session/sso", nil))
		(&SSOLoginService{}).SSOLogin(cLogin)
		authLoc, err := url.Parse(wLogin.Header().Get("Location"))
		require.NoError(t, err)
		stateKey := authLoc.Query().Get("state")
		rawState, ok := kv.Get(stateKey)
		require.True(t, ok)
		st := rawState.(ssoState)

		// Probe without cookie must fail without deleting state.
		cBad, wBad := ssoGinCtx(dep, httptest.NewRequest(http.MethodGet, "/api/v4/session/sso/callback", nil))
		(&SSOCallbackService{Code: st.Nonce, State: stateKey}).SSOCallback(cBad)
		cbBad, _ := url.Parse(wBad.Header().Get("Location"))
		require.Equal(t, "sso_state_expired", cbBad.Query().Get("sso_error"))

		// Legitimate user callback with the original cookie still succeeds.
		reqGood := httptest.NewRequest(http.MethodGet, "/api/v4/session/sso/callback", nil)
		for _, ck := range wLogin.Result().Cookies() {
			if ck.Name == ssoStateCookieName {
				reqGood.AddCookie(ck)
			}
		}
		cGood, wGood := ssoGinCtx(dep, reqGood)
		(&SSOCallbackService{Code: st.Nonce, State: stateKey}).SSOCallback(cGood)
		cbGood, _ := url.Parse(wGood.Header().Get("Location"))
		require.Empty(t, cbGood.Query().Get("sso_error"))
		require.NotEmpty(t, cbGood.Query().Get("ticket"))
	})

	t.Run("sanitizeSSORedirect blocks backslash protocol-relative paths", func(t *testing.T) {
		require.Equal(t, "", sanitizeSSORedirect(`/\evil.com`))
		require.Equal(t, "", sanitizeSSORedirect(`//evil.com`))
		require.Equal(t, "/files", sanitizeSSORedirect("/files"))
	})

	t.Run("first OIDC user provisioned (ID=1) becomes Admin even with email auto-link disabled", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		idp.idTokenClaims = func(nonce string) jwt.MapClaims {
			return jwt.MapClaims{
				"sub":            "first-admin-sub",
				"email":          "owner@family.local",
				"email_verified": true,
				"groups":         []string{"admins"},
			}
		}
		dep, client, kv, group1 := newSSOTestHarness(t, &setting.SSO{
			Enabled:              true,
			Issuer:               idp.server.URL,
			ClientID:             "cloudreve-client",
			RegisterEnabled:      true,
			RequireVerifiedEmail: true,
			AutoLinkByEmail:      false,
			AllowedGroups:        []string{"admins"},
			GroupClaim:           "groups",
		})
		// Give group ID 1 Admin permission and create group ID 2 as DefaultGroup.
		adminPerms := &boolset.BooleanSet{}
		boolset.Set(int(types.GroupPermissionIsAdmin), true, adminPerms)
		_, err := client.Group.UpdateOneID(group1.ID).SetName("Admin").SetPermissions(adminPerms).Save(context.Background())
		require.NoError(t, err)
		userGroup, err := client.Group.Create().SetName("User").SetPermissions(&boolset.BooleanSet{}).SetSettings(&types.GroupSetting{}).Save(context.Background())
		require.NoError(t, err)
		dep.SettingProvider().(*ssoTestSettings).defaultGroup = userGroup.ID

		_, cbLoc := runSSOFlow(t, dep, kv, true)
		require.Empty(t, cbLoc.Query().Get("sso_error"))
		cEx, _ := ssoGinCtx(dep, httptest.NewRequest(http.MethodPost, "/", nil))
		res, err := (&SSOExchangeService{Ticket: cbLoc.Query().Get("ticket")}).SSOExchange(cEx)
		require.NoError(t, err)
		loginResp := res.(*BuiltinLoginResponse)
		require.NotEmpty(t, loginResp.User.ID)

		ctxGroup := context.WithValue(context.Background(), inventory.LoadUserGroup{}, true)
		created, err := dep.UserClient().GetByID(ctxGroup, 1)
		require.NoError(t, err)
		require.Equal(t, group1.ID, created.Edges.Group.ID)
		require.True(t, created.Edges.Group.Permissions.Enabled(int(types.GroupPermissionIsAdmin)))
	})
}
