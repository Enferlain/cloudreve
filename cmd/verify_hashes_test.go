package cmd

import (
	"context"
	"crypto/sha256"
	stdsql "database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/workflows"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestRunVerifyHashesCLI(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "verify.db")
	sqlDB, err := stdsql.Open("sqlite3", dbPath+"?_fk=1")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, sqlDB)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	ctx := context.Background()
	require.NoError(t, client.Schema.Create(ctx))

	logger := logging.NewConsoleLogger(logging.LevelError)
	kv := cache.NewMemoStore("", logger)
	hasher, err := hashid.New("verify-cli-salt")
	require.NoError(t, err)
	cfg, err := conf.NewIniConfigProvider(filepath.Join(t.TempDir(), "conf.ini"), logger)
	require.NoError(t, err)

	dep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithConfigProvider(cfg),
		dependency.WithLogger(logger),
		dependency.WithKV(kv),
		dependency.WithHashIDEncoder(hasher),
		dependency.WithFileClient(inventory.NewFileClient(client, conf.SQLiteDB, hasher)),
		dependency.WithSettingClient(inventory.NewSettingClient(client, kv)),
	)

	dataDir := t.TempDir()
	policy := client.StoragePolicy.Create().
		SetName("local-cli").
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule(filepath.ToSlash(dataDir)).
		SetFileNameRule("{uuid}").
		SetSettings(&types.PolicySetting{}).
		SaveX(ctx)

	goodBytes := []byte("CLI-GOOD-CONTENT")
	goodSum := sha256.Sum256(goodBytes)
	goodHash := hex.EncodeToString(goodSum[:])
	goodPath := filepath.Join(dataDir, "good.bin")
	require.NoError(t, os.WriteFile(goodPath, goodBytes, 0o644))
	goodEnt := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource(goodPath).
		SetSize(int64(len(goodBytes))).
		SetHash(goodHash).
		SetReferenceCount(1).
		SetStoragePolicyEntities(policy.ID).
		SaveX(ctx)

	// Dry-run reports WouldVerify=1 without mutating DB.
	dryState, err := runVerifyHashes(ctx, dep, workflows.EntityHashVerifyState{
		PolicyID:     policy.ID,
		BatchSize:    1,
		MarkVerified: false,
	}, 0, nil)
	require.NoError(t, err)
	require.Equal(t, 1, dryState.WouldVerify)
	require.Equal(t, 0, dryState.Verified)
	require.Nil(t, client.Entity.GetX(ctx, goodEnt.ID).Props)

	// Apply marks exact match HashVerified=true.
	applyState, err := runVerifyHashes(ctx, dep, workflows.EntityHashVerifyState{
		PolicyID:     policy.ID,
		BatchSize:    1,
		MarkVerified: true,
	}, 0, nil)
	require.NoError(t, err)
	require.Equal(t, 1, applyState.Verified)
	require.True(t, client.Entity.GetX(ctx, goodEnt.ID).Props.HashVerified)

	// Corrupt disk bytes and run --apply --reverify: must demote HashVerified=false
	// without overwriting historical hash or disk bytes.
	badBytes := []byte("CLI-CORR-CONTENT")
	require.NoError(t, os.WriteFile(goodPath, badBytes, 0o644))
	reverifyState, err := runVerifyHashes(ctx, dep, workflows.EntityHashVerifyState{
		PolicyID:     policy.ID,
		BatchSize:    1,
		MarkVerified: true,
		Reverify:     true,
	}, 0, nil)
	require.NoError(t, err)
	require.Equal(t, 1, reverifyState.DemotedCount)
	require.Equal(t, 1, reverifyState.MismatchCount)
	after := client.Entity.GetX(ctx, goodEnt.ID)
	require.False(t, after.Props.HashVerified)
	require.Equal(t, goodHash, after.Hash)
}

func TestExecuteVerifyHashesPreservesCachePersistAndInitializesDB(t *testing.T) {
	oldW := util.UseWorkingDir
	util.UseWorkingDir = true
	t.Cleanup(func() { util.UseWorkingDir = oldW })

	workDir := t.TempDir()
	t.Chdir(workDir)
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, "data"), 0o755))
	persistFile := filepath.Join(workDir, "data", cache.DefaultCacheFile)
	require.NoError(t, os.WriteFile(persistFile, []byte("sentinel-cache"), 0o600))

	dbFile := filepath.Join(workDir, "cloudreve.db")
	iniPath := filepath.Join(workDir, "conf.ini")
	ini := "[System]\nMode = master\n[Database]\nType = sqlite\nDBFile = " + filepath.ToSlash(dbFile) + "\n"
	require.NoError(t, os.WriteFile(iniPath, []byte(ini), 0o600))

	origConf := confPath
	origPolicy := verifyHashPolicyID
	origApply := verifyHashApply
	origJSON := verifyHashJSON
	t.Cleanup(func() {
		confPath = origConf
		verifyHashPolicyID = origPolicy
		verifyHashApply = origApply
		verifyHashJSON = origJSON
	})
	confPath = iniPath
	verifyHashPolicyID = 1
	verifyHashApply = false
	verifyHashJSON = true

	// Must not panic in applyPatches("") and must leave data/cache_persist.bin intact.
	code := executeVerifyHashes()
	require.Equal(t, 0, code)
	gotCache, err := os.ReadFile(persistFile)
	require.NoError(t, err, "verify-hashes must never delete server data/cache_persist.bin")
	require.Equal(t, []byte("sentinel-cache"), gotCache)
}
