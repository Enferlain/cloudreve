package admin

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestExplorerDefaultsPreProcessor(t *testing.T) {
	require.NoError(t, explorerDefaultsPreProcessor(context.Background(), map[string]string{
		"default_explorer_order":           "name",
		"default_explorer_order_direction": "asc",
		"default_explorer_layout":          "grid",
		"default_explorer_page_size":       "100",
		"default_share_order":              "updated_at",
		"default_share_order_direction":    "desc",
	}))

	for key, value := range map[string]string{
		"default_explorer_order":           "bogus",
		"default_explorer_order_direction": "sideways",
		"default_explorer_layout":          "mosaic",
		"default_explorer_page_size":       "49",
		"default_share_order":              "bogus",
		"default_share_order_direction":    "sideways",
	} {
		require.Error(t, explorerDefaultsPreProcessor(context.Background(), map[string]string{key: value}), key)
	}
}

func TestSetSettingDelegatedAllowlist(t *testing.T) {
	gin.SetMode(gin.TestMode)
	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { _ = client.Close() })

	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(t.TempDir()+"/conf.ini", logger)
	require.NoError(t, err)
	kv := cache.NewMemoStore("", logger)
	dep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithSettingClient(inventory.NewSettingClient(client, kv)),
		dependency.WithKV(kv),
		dependency.WithConfigProvider(cfg),
		dependency.WithLogger(logger),
	)

	makeCtx := func(permBits ...types.GroupPermission) *gin.Context {
		bs := &boolset.BooleanSet{}
		for _, b := range permBits {
			boolset.Set(int(b), true, bs)
		}
		engine := gin.New()
		engine.ContextWithFallback = true
		c := gin.CreateTestContextOnly(httptest.NewRecorder(), engine)
		c.Request = httptest.NewRequest("PATCH", "/api/v4/admin/settings", nil)
		util.WithValue(c, dependency.DepCtx{}, dep)
		util.WithValue(c, inventory.UserCtx{}, &ent.User{
			ID: 2,
			Edges: ent.UserEdges{
				Group: &ent.Group{Permissions: bs},
			},
		})
		return c
	}

	// Privileged keys must be rejected for delegated settings admins.
	for _, key := range []string{
		"thumb_ffmpeg_path",
		"sso_issuer",
		"sso_client_secret",
		"secret_key",
		"headless_footer_html",
		"sidebar_bottom_html",
		"disable_delegated_admin",
		"siteURL",
	} {
		svc := &SetSettingService{Settings: map[string]string{key: "pwned"}}
		_, err := svc.SetSetting(makeCtx(types.GroupPermissionAdminSettings))
		var appErr serializer.AppError
		require.ErrorAs(t, err, &appErr, key)
		require.Equal(t, serializer.CodeNoPermissionErr, appErr.Code, key)
	}

	// Safe appearance settings succeed for delegated settings admins.
	svc := &SetSettingService{Settings: map[string]string{"siteName": "Family NAS"}}
	res, err := svc.SetSetting(makeCtx(types.GroupPermissionAdminSettings))
	require.NoError(t, err)
	require.Equal(t, "Family NAS", res["siteName"])

	// Full admin can modify non-allowlisted keys.
	svcAdmin := &SetSettingService{Settings: map[string]string{
		"sso_issuer":  "https://auth.family.local",
		"sms_headers": `{"Authorization":"Bearer secret"}`,
	}}
	resAdmin, err := svcAdmin.SetSetting(makeCtx(types.GroupPermissionIsAdmin))
	require.NoError(t, err)
	require.Equal(t, "https://auth.family.local", resAdmin["sso_issuer"])

	// Delegated settings admins can only read allowlisted appearance settings via GetSetting.
	getDelegated, err := (&GetSettingService{Keys: []string{"siteName", "sms_headers", "sso_issuer"}}).GetSetting(makeCtx(types.GroupPermissionAdminSettings))
	require.NoError(t, err)
	require.Equal(t, "Family NAS", getDelegated["siteName"])
	require.NotContains(t, getDelegated, "sms_headers")
	require.NotContains(t, getDelegated, "sso_issuer")

	getFull, err := (&GetSettingService{Keys: []string{"siteName", "sms_headers", "sso_issuer"}}).GetSetting(makeCtx(types.GroupPermissionIsAdmin))
	require.NoError(t, err)
	require.Equal(t, `{"Authorization":"Bearer secret"}`, getFull["sms_headers"])
	require.Equal(t, "https://auth.family.local", getFull["sso_issuer"])
}
