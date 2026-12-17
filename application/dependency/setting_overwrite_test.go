package dependency

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	_ "modernc.org/sqlite"
	"github.com/stretchr/testify/require"
)

func TestMasterModeOptionOverwrite(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "conf.ini")
	require.NoError(t, os.WriteFile(confPath, []byte(`
[System]
Mode = master
Listen = :5212

[OptionOverwrite]
register_enabled = 0
sso_enabled = 1
sso_display_name = Authelia
remote_download_enabled = 0
`), 0600))

	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(confPath, logger)
	require.NoError(t, err)
	kv := cache.NewMemoStore("", logger)
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { _ = db.Close() })

	sc := inventory.NewSettingClient(db, kv)
	ctx := context.Background()
	require.NoError(t, sc.Set(ctx, map[string]string{
		"register_enabled": "1",
		"sso_enabled":      "0",
		"sso_display_name": "DB-SSO",
		"siteName":         "FromDB",
	}))

	t.Setenv("CR_SETTING_sso_display_name", "EnvAuthelia")

	dep := NewDependency(
		WithConfigProvider(cfg),
		WithKV(kv),
		WithDbClient(db),
		WithSettingClient(sc),
		WithLogger(logger),
	)
	sp := dep.SettingProvider()

	// Env overrides [OptionOverwrite], [OptionOverwrite] overrides DB/KV, and
	// unset keys fall back to DB.
	require.False(t, sp.RegisterEnabled(ctx))
	require.False(t, sp.RemoteDownloadEnabled(ctx))
	require.True(t, sp.SSO(ctx).Enabled)
	require.Equal(t, "EnvAuthelia", sp.SSO(ctx).DisplayName)
	require.Equal(t, "FromDB", sp.SiteBasic(ctx).Name)
}
