package workflows

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/entity"
	entfile "github.com/cloudreve/Cloudreve/v4/ent/file"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	entuser "github.com/cloudreve/Cloudreve/v4/ent/user"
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
	"github.com/cloudreve/Cloudreve/v4/pkg/queue"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gofrs/uuid"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func openLifecyclePG(t *testing.T) (context.Context, dependency.Dep, *ent.Client, *sql.DB, string) {
	t.Helper()
	pgURL := os.Getenv("CLOUDREVE_TEST_PG_URL")
	if pgURL == "" {
		t.Skip("CLOUDREVE_TEST_PG_URL not set; skipping live PostgreSQL integration test")
	}

	tmp := t.TempDir()
	oldWd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmp))
	oldUseWd := util.UseWorkingDir
	util.UseWorkingDir = true
	t.Cleanup(func() {
		util.UseWorkingDir = oldUseWd
		require.NoError(t, os.Chdir(oldWd))
	})

	rawDB, err := sql.Open("postgres", pgURL)
	require.NoError(t, err)
	rawDB.SetMaxOpenConns(16)
	t.Cleanup(func() { require.NoError(t, rawDB.Close()) })
	require.NoError(t, rawDB.Ping())

	client := ent.NewClient(ent.Driver(entsql.OpenDB("postgres", rawDB)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.NoError(t, client.Schema.Create(context.Background()))

	logger := logging.NewConsoleLogger(logging.LevelError)
	cfgPath := filepath.Join(tmp, "conf.ini")
	require.NoError(t, os.WriteFile(cfgPath, []byte("[Database]\nType = postgres\n"), 0o600))
	cfg, err := conf.NewIniConfigProvider(cfgPath, logger)
	require.NoError(t, err)
	hasher, err := hashid.New("pg-lifecycle-test-salt")
	require.NoError(t, err)

	dep := dependency.NewDependency(
		dependency.WithDbClient(client),
		dependency.WithConfigProvider(cfg),
		dependency.WithKV(cache.NewMemoStore("", logger)),
		dependency.WithLogger(logger),
		dependency.WithHashIDEncoder(hasher),
	)
	ctx := context.WithValue(context.Background(), dependency.DepCtx{}, dep)
	return ctx, dep, client, rawDB, tmp
}

func seedPGUserAndPolicy(t *testing.T, ctx context.Context, client *ent.Client, suffix string) (*ent.User, *ent.File, *ent.StoragePolicy) {
	t.Helper()
	policy := client.StoragePolicy.Create().
		SetName("pg-local-" + suffix).
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("uploads/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{}).
		SaveX(ctx)
	group := client.Group.Create().
		SetName("pg-group-" + suffix).
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1 << 40).
		SetStoragePolicies(policy).
		SaveX(ctx)
	user := client.User.Create().
		SetEmail("pg-" + suffix + "@example.com").
		SetNick("pg-" + suffix).
		SetGroup(group).
		SaveX(ctx)
	user = client.User.Query().Where(entuser.ID(user.ID)).WithGroup().OnlyX(ctx)
	root := client.File.Create().
		SetName(inventory.RootFolderName).
		SetType(int(types.FileTypeFolder)).
		SetOwner(user).
		SetStoragePolicies(policy).
		SaveX(ctx)
	return user, root, policy
}

func readAllEntityBytes(t *testing.T, ctx context.Context, fm manager.FileManager, entityID int) []byte {
	t.Helper()
	es, err := fm.GetEntitySource(ctx, entityID)
	require.NoError(t, err)
	defer es.Close()
	data, err := io.ReadAll(es)
	require.NoError(t, err)
	return data
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readZipEntries(t *testing.T, zipBytes []byte) map[string]struct {
	data     []byte
	modified time.Time
} {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	require.NoError(t, err)
	out := make(map[string]struct {
		data     []byte
		modified time.Time
	}, len(zr.File))
	for _, zf := range zr.File {
		rc, err := zf.Open()
		require.NoError(t, err)
		b, err := io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, err)
		out[zf.Name] = struct {
			data     []byte
			modified time.Time
		}{data: b, modified: zf.Modified}
	}
	return out
}

func TestLifecycleDedupDownloadAndArchivePostgres(t *testing.T) {
	ctx, dep, client, _, _ := openLifecyclePG(t)
	suffix := uuid.Must(uuid.NewV4()).String()[:8]
	user, _, _ := seedPGUserAndPolicy(t, ctx, client, suffix)
	ctx = context.WithValue(ctx, inventory.UserCtx{}, user)

	fm := manager.NewFileManager(dep, user)
	defer fm.Recycle()
	hasher := dep.HashIDEncoder()
	myRoot := fs.NewMyUri(hashid.EncodeUserID(hasher, user.ID))

	// Pre-create distinct directories.
	for _, dir := range []string{"dirA", "dirB", "dirC"} {
		dirURI, err := fs.NewUriFromString(myRoot + "/" + dir)
		require.NoError(t, err)
		_, err = fm.Create(ctx, dirURI, types.FileTypeFolder)
		require.NoError(t, err)
	}

	payload := []byte("cloudreve-pg-dedup-audit-payload-0123456789abcdef")
	hash := sha256Hex(payload)
	// Exercise odd seconds, microsecond precision (PG TIMESTAMPTZ max),
	// non-UTC timezone, and pre-1970 values.
	tsA := time.Date(2020, 1, 10, 8, 0, 3, 123456000, time.UTC)
	tsB := time.Date(2023, 7, 20, 14, 30, 5, 987654000, time.FixedZone("CEST", 2*3600))
	tsC := time.Date(1969, 12, 31, 23, 59, 59, 500000000, time.UTC)
	srcCrB := time.Date(2019, 3, 2, 1, 2, 3, 456789000, time.UTC)

	makeURI := func(rel string) *fs.URI {
		u, err := fs.NewUriFromString(myRoot + "/" + rel)
		require.NoError(t, err)
		return u
	}
	uriA := makeURI("dirA/original.bin")
	uriB := makeURI("dirB/copy1.bin")
	uriC := makeURI("dirC/copy2.bin")

	// 1. Normal upload with real bytes on disk.
	sessA, err := fm.PrepareUpload(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:                  uriA,
			Size:                 int64(len(payload)),
			Hash:                 hash,
			LastModified:         &tsA,
			LastModifiedIsSource: true,
			UploadSessionID:      uuid.Must(uuid.NewV4()).String(),
			ExpireAt:             time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.False(t, sessA.Props.RapidUploaded)
	require.NoError(t, fm.Upload(ctx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(payload)),
		Props: sessA.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, sessA.Policy, sessA))
	fileA, err := fm.CompleteUpload(ctx, sessA)
	require.NoError(t, err)
	require.True(t, fileA.UpdatedAt().Equal(tsA), "fileA updated_at = %v, want %v", fileA.UpdatedAt(), tsA)

	entityID := sessA.EntityID
	origEntity := client.Entity.GetX(ctx, entityID)
	require.Equal(t, 1, origEntity.ReferenceCount)
	require.True(t, origEntity.UpdatedAt.Equal(tsA), "entity updated_at = %v, want %v", origEntity.UpdatedAt, tsA)

	// 2. Rapid uploads with identical content/hash into distinct folders and timestamps.
	sessB, err := fm.PrepareUpload(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:                  uriB,
			Size:                 int64(len(payload)),
			Hash:                 hash,
			LastModified:         &tsB,
			SourceCreatedAt:      &srcCrB,
			LastModifiedIsSource: true,
			Metadata:             map[string]string{"tag:preserved-on-rapid": "#123456"},
			UploadSessionID:      uuid.Must(uuid.NewV4()).String(),
			ExpireAt:             time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.True(t, sessB.Props.RapidUploaded)
	require.Equal(t, entityID, sessB.EntityID)

	sessC, err := fm.PrepareUpload(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:                  uriC,
			Size:                 int64(len(payload)),
			Hash:                 hash,
			LastModified:         &tsC,
			LastModifiedIsSource: true,
			UploadSessionID:      uuid.Must(uuid.NewV4()).String(),
			ExpireAt:             time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.True(t, sessC.Props.RapidUploaded)
	require.Equal(t, entityID, sessC.EntityID)

	// Verify DB invariants: independent file timestamps, untouched entity, refcount=3, logical quota=3x.
	rowA := client.File.GetX(ctx, sessA.FileID)
	rowB := client.File.GetX(ctx, sessB.FileID)
	rowC := client.File.GetX(ctx, sessC.FileID)
	require.True(t, rowA.UpdatedAt.Equal(tsA))
	require.True(t, rowB.UpdatedAt.Equal(tsB))
	require.True(t, rowC.UpdatedAt.Equal(tsC))
	entAfterRapid := client.Entity.GetX(ctx, entityID)
	require.Equal(t, 3, entAfterRapid.ReferenceCount)
	require.True(t, entAfterRapid.UpdatedAt.Equal(tsA), "entity updated_at changed after rapid upload: %v vs %v", entAfterRapid.UpdatedAt, tsA)
	require.Equal(t, int64(len(payload)*3), client.User.GetX(ctx, user.ID).Storage)

	// Verify source birth time & provenance stay independent per logical file.
	require.True(t, rowA.Props != nil && rowA.Props.LastModifiedIsSource && rowA.Props.SourceCreatedAt == nil)
	require.True(t, rowB.Props != nil && rowB.Props.LastModifiedIsSource && rowB.Props.SourceCreatedAt != nil && rowB.Props.SourceCreatedAt.Equal(srcCrB))
	require.True(t, rowC.Props != nil && rowC.Props.LastModifiedIsSource && rowC.Props.SourceCreatedAt == nil)

	// Regression: req.Props.Metadata is persisted on rapid upload and isolated to copy1.bin.
	fileBLoaded, err := fm.Get(ctx, uriB, dbfs.WithFilePublicMetadata())
	require.NoError(t, err)
	require.Equal(t, "#123456", fileBLoaded.Metadata()["tag:preserved-on-rapid"])
	fileALoadedMeta, err := fm.Get(ctx, uriA, dbfs.WithFilePublicMetadata())
	require.NoError(t, err)
	require.Empty(t, fileALoadedMeta.Metadata()["tag:preserved-on-rapid"])
	fileCLoadedMeta, err := fm.Get(ctx, uriC, dbfs.WithFilePublicMetadata())
	require.NoError(t, err)
	require.Empty(t, fileCLoadedMeta.Metadata()["tag:preserved-on-rapid"])

	// Regression: encrypted policy must never deduplicate against unencrypted entity.
	encPolicy := client.StoragePolicy.Create().
		SetName("pg-enc-" + suffix).
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetDirNameRule("enc/{uid}").
		SetFileNameRule("{uuid}_{originname}").
		SetSettings(&types.PolicySetting{Encryption: true}).
		SaveX(ctx)
	encGroup := client.Group.Create().
		SetName("pg-enc-group-" + suffix).
		SetPermissions(&boolset.BooleanSet{}).
		SetMaxStorage(1 << 40).
		SetStoragePolicies(encPolicy).
		SaveX(ctx)
	encUser := client.User.Create().
		SetEmail("pg-enc-" + suffix + "@example.com").
		SetNick("pg-enc-" + suffix).
		SetGroup(encGroup).
		SaveX(ctx)
	encUser = client.User.Query().Where(entuser.ID(encUser.ID)).WithGroup().OnlyX(ctx)
	client.File.Create().
		SetName(inventory.RootFolderName).
		SetType(int(types.FileTypeFolder)).
		SetOwner(encUser).
		SetStoragePolicies(encPolicy).
		SaveX(ctx)
	encCtx := context.WithValue(ctx, inventory.UserCtx{}, encUser)
	encFM := manager.NewFileManager(dep, encUser)
	defer encFM.Recycle()
	encURI, err := fs.NewUriFromString(fs.NewMyUri(hashid.EncodeUserID(hasher, encUser.ID)) + "/secret.bin")
	require.NoError(t, err)
	encSess, err := encFM.PrepareUpload(encCtx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             encURI,
			Size:            int64(len(payload)),
			Hash:            hash,
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.False(t, encSess.Props.RapidUploaded)
	require.NotEqual(t, entityID, encSess.EntityID)

	// 3. Upsert embedded media metadata (as mediameta/FTS do, without UpdateModifiedAt);
	//    siblings and file.updated_at stay isolated.
	require.NoError(t, dep.FileClient().UpsertMetadata(ctx, client.File.GetX(ctx, sessB.FileID), map[string]string{"music:artist": "copy1-artist"}, nil))
	aLoaded, err := fm.Get(ctx, uriA, dbfs.WithFilePublicMetadata())
	require.NoError(t, err)
	bLoaded, err := fm.Get(ctx, uriB, dbfs.WithFilePublicMetadata())
	require.NoError(t, err)
	cLoaded, err := fm.Get(ctx, uriC, dbfs.WithFilePublicMetadata())
	require.NoError(t, err)
	require.Empty(t, aLoaded.Metadata()["music:artist"])
	require.Equal(t, "copy1-artist", bLoaded.Metadata()["music:artist"])
	require.Empty(t, cLoaded.Metadata()["music:artist"])
	require.True(t, client.File.GetX(ctx, sessB.FileID).UpdatedAt.Equal(tsB))

	// 4. Verify actual downloaded bytes for every logical file.
	for _, tc := range []struct {
		name string
		f    fs.File
	}{
		{"original", aLoaded},
		{"copy1", bLoaded},
		{"copy2", cLoaded},
	} {
		got := readAllEntityBytes(t, ctx, fm, tc.f.PrimaryEntityID())
		require.Equal(t, payload, got, "%s downloaded bytes mismatch", tc.name)
	}

	// 5. Verify actual ZIP entry bytes, exact 100ns Modified timestamps (sequential & parallel),
	//    and real filesystem extraction via os.Chtimes + os.Stat.
	extractRoot := t.TempDir()
	for _, tc := range []struct {
		name string
		opts []fs.Option
	}{
		{"sequential-store", []fs.Option{fs.WithArchiveCompression(false)}},
		{"parallel-deflate", []fs.Option{fs.WithArchiveCompression(true), fs.WithArchiveWorkers(2)}},
	} {
		var buf bytes.Buffer
		failed, err := fm.CreateArchive(ctx, []*fs.URI{uriA, uriB, uriC}, &buf, tc.opts...)
		require.NoError(t, err, tc.name)
		require.Equal(t, 0, failed, tc.name)
		entries := readZipEntries(t, buf.Bytes())
		require.Len(t, entries, 3, tc.name)
		for name, wantTS := range map[string]time.Time{
			"/original.bin": tsA.UTC(),
			"/copy1.bin":    tsB.UTC(),
			"/copy2.bin":    tsC.UTC(),
		} {
			entry, ok := entries[name]
			require.True(t, ok, "%s missing zip entry %q (got %v)", tc.name, name, entries)
			require.Equal(t, payload, entry.data, "%s zip entry %q bytes mismatch", tc.name, name)
			require.True(t, entry.modified.UTC().Equal(wantTS), "%s zip entry %q modified = %v, want %v", tc.name, name, entry.modified.UTC(), wantTS)

			outPath := filepath.Join(extractRoot, tc.name+name)
			require.NoError(t, os.MkdirAll(filepath.Dir(outPath), 0o755))
			require.NoError(t, os.WriteFile(outPath, entry.data, 0o644))
			require.NoError(t, os.Chtimes(outPath, entry.modified.UTC(), entry.modified.UTC()))
			st, err := os.Stat(outPath)
			require.NoError(t, err)
			require.True(t, st.ModTime().UTC().Equal(wantTS), "%s extracted stat mtime = %v, want %v", tc.name, st.ModTime().UTC(), wantTS)
		}
	}

	// Regression: WithDryRunFile (used by SlaveCreateArchiveTask) exposes distinct logical timestamps.
	dryRunTimes := make(map[string]time.Time)
	_, err = fm.CreateArchive(ctx, []*fs.URI{uriA, uriB, uriC}, io.Discard, fs.WithDryRunFile(func(name string, f fs.File, e fs.Entity) {
		dryRunTimes[name] = f.UpdatedAt().UTC()
	}))
	require.NoError(t, err)
	require.True(t, dryRunTimes["/original.bin"].Equal(tsA), "dry-run /original.bin = %v, want %v", dryRunTimes["/original.bin"], tsA)
	require.True(t, dryRunTimes["/copy1.bin"].Equal(tsB), "dry-run /copy1.bin = %v, want %v", dryRunTimes["/copy1.bin"], tsB)
	require.True(t, dryRunTimes["/copy2.bin"].Equal(tsC), "dry-run /copy2.bin = %v, want %v", dryRunTimes["/copy2.bin"], tsC)

	// Real Cloudreve CreateArchive -> upload -> ExtractArchiveTask round-trip (verifies
	// source_created_at and logical modified timestamps survive full archive extraction).
	var archiveBuf bytes.Buffer
	failedArchive, err := fm.CreateArchive(ctx, []*fs.URI{uriA, uriB, uriC}, &archiveBuf, fs.WithArchiveCompression(true), fs.WithArchiveWorkers(2))
	require.NoError(t, err)
	require.Equal(t, 0, failedArchive)

	if unzipBin, err := exec.LookPath("unzip"); err == nil {
		zipDisk := filepath.Join(extractRoot, "pg-cloudreve.zip")
		require.NoError(t, os.WriteFile(zipDisk, archiveBuf.Bytes(), 0o644))
		unzipDir := filepath.Join(extractRoot, "pg-unzip")
		require.NoError(t, os.MkdirAll(unzipDir, 0o755))
		cmd := exec.Command(unzipBin, "-q", "-o", zipDisk, "-d", unzipDir)
		cmd.Env = append(os.Environ(), "TZ=America/New_York")
		out, err := cmd.CombinedOutput()
		if err != nil {
			// Info-ZIP exits 1 solely for leading-slash stripping warnings.
			outStr := string(out)
			if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 || !strings.Contains(outStr, "stripped absolute path spec") {
				require.NoError(t, err, "unzip failed: %s", outStr)
			}
		}
		for name, wantTS := range map[string]time.Time{
			"original.bin": tsA.UTC(),
			"copy1.bin":    tsB.UTC(),
			// Info-ZIP unzip ignores NTFS 0x000a and cannot restore pre-1970
			// timestamps from 0x5455; the DOS fallback is clamped to 1980-01-01
			// (no 2098 wraparound), which unzip interprets as local time under
			// TZ=America/New_York (EST = UTC-5 -> 05:00:00 UTC). Cloudreve's
			// ExtractArchiveTask below verifies exact 1969-12-31 23:59:59.500 UTC.
			"copy2.bin": time.Date(1980, 1, 1, 5, 0, 0, 0, time.UTC),
		} {
			st, err := os.Stat(filepath.Join(unzipDir, name))
			require.NoError(t, err)
			require.Equal(t, wantTS.Unix(), st.ModTime().UTC().Unix(), "unzip %s mtime = %v, want %v", name, st.ModTime().UTC(), wantTS)
		}
	}

	zipURI := makeURI("bundle.zip")
	zipSess, err := fm.PrepareUpload(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             zipURI,
			Size:            int64(archiveBuf.Len()),
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.NoError(t, fm.Upload(ctx, &fs.UploadRequest{
		File:  io.NopCloser(bytes.NewReader(archiveBuf.Bytes())),
		Props: zipSess.Props.Copy(),
		Mode:  fs.ModeOverwrite,
	}, zipSess.Policy, zipSess))
	_, err = fm.CompleteUpload(ctx, zipSess)
	require.NoError(t, err)

	extractDst := makeURI("extracted")
	_, err = fm.Create(ctx, extractDst, types.FileTypeFolder)
	require.NoError(t, err)
	extractTask, err := NewExtractArchiveTask(ctx, zipURI.String(), extractDst.String(), "", "", nil, nil, NodeSelection{})
	require.NoError(t, err)
	et := extractTask.(*ExtractArchiveTask)
	et.l = dep.Logger()
	et.state = &ExtractArchiveTaskState{Uri: zipURI.String(), Dst: extractDst.String()}
	et.progress = make(queue.Progresses)
	extractStatus, err := et.masterExtractArchive(ctx, dep)
	require.NoError(t, err)
	require.Equal(t, task.StatusCompleted, extractStatus)

	extractedB, err := fm.Get(ctx, makeURI("extracted/copy1.bin"))
	require.NoError(t, err)
	require.True(t, extractedB.UpdatedAt().UTC().Equal(tsB.UTC()), "extracted copy1.bin updated_at = %v, want %v", extractedB.UpdatedAt().UTC(), tsB.UTC())
	extBInfo := extractedB.(fs.FileTimestampInfo)
	require.True(t, extBInfo.LastModifiedIsSource())
	require.NotNil(t, extBInfo.SourceCreatedAt(), "extracted copy1.bin must recover source_created_at from ZIP extra fields")
	require.True(t, extBInfo.SourceCreatedAt().UTC().Equal(srcCrB.UTC()), "extracted copy1.bin source_created_at = %v, want %v", extBInfo.SourceCreatedAt().UTC(), srcCrB.UTC())

	extractedC, err := fm.Get(ctx, makeURI("extracted/copy2.bin"))
	require.NoError(t, err)
	require.True(t, extractedC.UpdatedAt().UTC().Equal(tsC.UTC()), "extracted copy2.bin (pre-1970) updated_at = %v, want %v", extractedC.UpdatedAt().UTC(), tsC.UTC())
	require.True(t, extractedC.(fs.FileTimestampInfo).LastModifiedIsSource())
	require.NoError(t, fm.Delete(ctx, []*fs.URI{zipURI, extractDst}, fs.WithSysSkipSoftDelete(true)))

	// Mandatory invariant: Cloudreve-only metadata edits (tags, colors) MUST NOT change mtime.
	require.NoError(t, fm.PatchMedata(ctx, []*fs.URI{uriB},
		fs.MetadataPatch{Key: "tag:group", Value: "#00ff00"},
		fs.MetadataPatch{Key: "customize:icon_color", Value: "#112233"},
	))
	tagUpdated := client.File.GetX(ctx, sessB.FileID).UpdatedAt
	require.True(t, tagUpdated.Equal(tsB), "metadata edit mutated copy1.bin updated_at: got %v, want %v", tagUpdated.UTC(), tsB.UTC())

	// Mandatory invariant: omitted LastModified sets LastModifiedIsSource=false; epoch 0 sets true.
	epochTS := time.Unix(0, 0).UTC()
	epochURI := makeURI("dirA/epoch.bin")
	epochSess, err := fm.PrepareUpload(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:                  epochURI,
			Size:                 int64(len(payload)),
			LastModified:         &epochTS,
			LastModifiedIsSource: true,
			UploadSessionID:      uuid.Must(uuid.NewV4()).String(),
			ExpireAt:             time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.NoError(t, fm.Upload(ctx, &fs.UploadRequest{File: io.NopCloser(bytes.NewReader(payload)), Props: epochSess.Props.Copy(), Mode: fs.ModeOverwrite}, epochSess.Policy, epochSess))
	epochFile, err := fm.CompleteUpload(ctx, epochSess)
	require.NoError(t, err)
	require.True(t, epochFile.UpdatedAt().UTC().Equal(epochTS))
	require.True(t, client.File.GetX(ctx, epochSess.FileID).Props.LastModifiedIsSource)

	noTimeURI := makeURI("dirA/no-source-time.bin")
	noTimeSess, err := fm.PrepareUpload(ctx, &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             noTimeURI,
			Size:            int64(len(payload)),
			UploadSessionID: uuid.Must(uuid.NewV4()).String(),
			ExpireAt:        time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	require.NoError(t, fm.Upload(ctx, &fs.UploadRequest{File: io.NopCloser(bytes.NewReader(payload)), Props: noTimeSess.Props.Copy(), Mode: fs.ModeOverwrite}, noTimeSess.Policy, noTimeSess))
	noTimeFile, err := fm.CompleteUpload(ctx, noTimeSess)
	require.NoError(t, err)
	require.False(t, client.File.GetX(ctx, noTimeSess.FileID).Props.LastModifiedIsSource, "server-generated mtime must not claim source provenance")
	require.False(t, noTimeFile.UpdatedAt().IsZero())

	// Mandatory invariant: version restoration restores the selected logical version's mtime,
	// and same-mtime/same-size replacement produces a new primary_entity ETag for sync.
	if user.Settings == nil {
		user.Settings = &types.UserSetting{}
	}
	user.Settings.VersionRetention = true
	user.Settings.VersionRetentionMax = 5
	user = client.User.UpdateOne(user).SetSettings(user.Settings).SaveX(ctx)
	user = client.User.Query().Where(entuser.ID(user.ID)).WithGroup().OnlyX(ctx)
	verFM := manager.NewFileManager(dep, user)
	defer verFM.Recycle()
	verURI := makeURI("dirA/versioned.bin")
	v1Bytes := []byte("version-1-bytes!")
	v2Bytes := []byte("version-2-bytes!")
	v3Bytes := []byte("version-3-bytes!")
	tsV1 := time.Date(2021, 2, 3, 4, 5, 7, 100000000, time.UTC)
	tsV2 := time.Date(2024, 5, 6, 7, 8, 9, 200000000, time.UTC)

	verUpload := func(data []byte, ts time.Time) fs.File {
		et := types.EntityTypeVersion
		s, err := verFM.PrepareUpload(ctx, &fs.UploadRequest{
			Props: &fs.UploadProps{
				Uri:                  verURI,
				Size:                 int64(len(data)),
				EntityType:           &et,
				LastModified:         &ts,
				LastModifiedIsSource: true,
				UploadSessionID:      uuid.Must(uuid.NewV4()).String(),
				ExpireAt:             time.Now().Add(time.Hour),
			},
		})
		require.NoError(t, err)
		require.NoError(t, verFM.Upload(ctx, &fs.UploadRequest{File: io.NopCloser(bytes.NewReader(data)), Props: s.Props.Copy(), Mode: fs.ModeOverwrite}, s.Policy, s))
		f, err := verFM.CompleteUpload(ctx, s)
		require.NoError(t, err)
		return f
	}
	v1 := verUpload(v1Bytes, tsV1)
	require.True(t, v1.UpdatedAt().UTC().Equal(tsV1))
	v2 := verUpload(v2Bytes, tsV2)
	require.True(t, v2.UpdatedAt().UTC().Equal(tsV2))
	require.NotEqual(t, v1.PrimaryEntityID(), v2.PrimaryEntityID())
	// Replace with identical mtime & size but different bytes -> new primary_entity ETag.
	v3 := verUpload(v3Bytes, tsV2)
	require.True(t, v3.UpdatedAt().UTC().Equal(tsV2))
	require.NotEqual(t, v2.PrimaryEntityID(), v3.PrimaryEntityID(), "same-mtime/same-size replacement must change ETag/primary_entity")
	// Restore v1 -> logical file mtime restores tsV1 (NOT time.Now() and NOT tsV2).
	require.NoError(t, verFM.SetCurrentVersion(ctx, verURI, v1.PrimaryEntityID()))
	restoredVer := client.File.GetX(ctx, v1.ID())
	require.Equal(t, v1.PrimaryEntityID(), restoredVer.PrimaryEntity)
	require.True(t, restoredVer.UpdatedAt.UTC().Equal(tsV1), "version restore updated_at = %v, want %v", restoredVer.UpdatedAt.UTC(), tsV1)
	require.Equal(t, v1Bytes, readAllEntityBytes(t, ctx, verFM, restoredVer.PrimaryEntity))

	// Cleanup extra test files so quota assertions for A/B/C stay exact.
	require.NoError(t, fm.Delete(ctx, []*fs.URI{epochURI, noTimeURI, verURI}, fs.WithSysSkipSoftDelete(true)))

	// Regression: trash (SoftDelete) -> Restore preserves copy2.bin's logical updated_at.
	require.NoError(t, fm.Delete(ctx, []*fs.URI{uriC}))
	trashedC := client.File.GetX(ctx, sessC.FileID)
	require.True(t, trashedC.UpdatedAt.Equal(tsC), "SoftDelete mutated copy2.bin updated_at: got %v, want %v", trashedC.UpdatedAt.UTC(), tsC)
	trashURI, err := fs.NewUriFromString("cloudreve://trash/" + trashedC.Name)
	require.NoError(t, err)
	require.NoError(t, fm.Restore(ctx, trashURI))
	restoredC := client.File.GetX(ctx, sessC.FileID)
	require.True(t, restoredC.UpdatedAt.Equal(tsC), "Restore mutated copy2.bin updated_at: got %v, want %v", restoredC.UpdatedAt.UTC(), tsC)
	require.Equal(t, payload, readAllEntityBytes(t, ctx, fm, restoredC.PrimaryEntity))

	// 6. Independent hard deletion + verify actual downloaded bytes and untouched entity.updated_at.
	require.NoError(t, fm.Delete(ctx, []*fs.URI{uriB}, fs.WithSysSkipSoftDelete(true)))
	require.False(t, client.File.Query().Where(entfile.ID(sessB.FileID)).ExistX(ctx))
	entAfterDelB := client.Entity.GetX(ctx, entityID)
	require.Equal(t, 2, entAfterDelB.ReferenceCount)
	require.True(t, entAfterDelB.UpdatedAt.Equal(tsA), "Delete mutated entity.updated_at: got %v, want %v", entAfterDelB.UpdatedAt.UTC(), tsA)
	require.Equal(t, int64(len(payload)*2), client.User.GetX(ctx, user.ID).Storage)
	require.True(t, client.File.GetX(ctx, sessA.FileID).UpdatedAt.Equal(tsA))
	require.True(t, client.File.GetX(ctx, sessC.FileID).UpdatedAt.Equal(tsC))
	require.Equal(t, payload, readAllEntityBytes(t, ctx, fm, client.File.GetX(ctx, sessA.FileID).PrimaryEntity))
	require.Equal(t, payload, readAllEntityBytes(t, ctx, fm, client.File.GetX(ctx, sessC.FileID).PrimaryEntity))

	require.NoError(t, fm.Delete(ctx, []*fs.URI{uriA}, fs.WithSysSkipSoftDelete(true)))
	require.False(t, client.File.Query().Where(entfile.ID(sessA.FileID)).ExistX(ctx))
	require.Equal(t, 1, client.Entity.GetX(ctx, entityID).ReferenceCount)
	require.Equal(t, int64(len(payload)), client.User.GetX(ctx, user.ID).Storage)
	require.True(t, client.File.GetX(ctx, sessC.FileID).UpdatedAt.Equal(tsC))
	require.Equal(t, payload, readAllEntityBytes(t, ctx, fm, client.File.GetX(ctx, sessC.FileID).PrimaryEntity))

	require.NoError(t, fm.Delete(ctx, []*fs.URI{uriC}, fs.WithSysSkipSoftDelete(true)))
	require.False(t, client.File.Query().Where(entfile.ID(sessC.FileID)).ExistX(ctx))
	require.Equal(t, 0, client.Entity.GetX(ctx, entityID).ReferenceCount)
	require.Equal(t, int64(0), client.User.GetX(ctx, user.ID).Storage)
}

func TestConcurrentDedupCopyDeleteAndRecycleGuardPostgres(t *testing.T) {
	ctx, dep, client, rawDB, tmp := openLifecyclePG(t)
	suffix := uuid.Must(uuid.NewV4()).String()[:8]
	user, root, policy := seedPGUserAndPolicy(t, ctx, client, suffix)
	ctx = context.WithValue(ctx, inventory.UserCtx{}, user)

	fc := inventory.NewFileClient(client, conf.PostgresDB, dep.HashIDEncoder())
	fm := manager.NewFileManager(dep, user)
	defer fm.Recycle()

	payload := []byte("pg-concurrent-race-payload-abcdef0123456789")
	hash := sha256Hex(payload)
	blobPath := filepath.Join(tmp, "pg-concurrent-"+suffix+".bin")
	require.NoError(t, os.WriteFile(blobPath, payload, 0o644))

	origEntTime := time.Date(2021, 6, 15, 12, 0, 0, 0, time.UTC)
	liveEnt := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource(blobPath).
		SetSize(int64(len(payload))).
		SetHash(hash).
		SetReferenceCount(1).
		SetCreatedBy(user.ID).
		SetStoragePolicyEntities(policy.ID).
		SetProps(&types.EntityProps{HashVerified: true}).
		SetUpdatedAt(origEntTime).
		SaveX(ctx)
	seedFile := client.File.Create().
		SetName("seed.bin").
		SetType(int(types.FileTypeFile)).
		SetOwner(user).
		SetParent(root).
		SetSize(int64(len(payload))).
		SetPrimaryEntity(liveEnt.ID).
		SetStoragePolicies(policy).
		SetUpdatedAt(origEntTime).
		AddEntities(liveEnt).
		SaveX(ctx)
	seedFile = client.File.Query().Where(entfile.ID(seedFile.ID)).WithMetadata().WithEntities().OnlyX(ctx)

	dstDir := client.File.Create().
		SetName("copies").
		SetType(int(types.FileTypeFolder)).
		SetOwner(user).
		SetParent(root).
		SetStoragePolicies(policy).
		SaveX(ctx)

	// 1. Concurrent rapid-upload CreateFile + Copy against the same live entity.
	const numRapid = 8
	const numCopy = 4
	var wg sync.WaitGroup
	errs := make(chan error, numRapid+numCopy)
	rapidFiles := make([]*ent.File, numRapid)
	rapidTimes := make([]time.Time, numRapid)
	copiedFiles := make([]*ent.File, numCopy)

	for i := 0; i < numRapid; i++ {
		i := i
		ts := time.Date(2022, 1, 1+i, 10, i, 0, 0, time.UTC)
		rapidTimes[i] = ts
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, _, _, err := fc.CreateFile(ctx, root, &inventory.CreateFileParameters{
				FileType:        types.FileTypeFile,
				Name:            fmt.Sprintf("rapid-%d.bin", i),
				StoragePolicyID: policy.ID,
				EntityParameters: &inventory.EntityParameters{
					LinkedEntityID: liveEnt.ID,
					ModifiedAt:     &ts,
				},
			})
			if err != nil {
				errs <- fmt.Errorf("rapid-%d: %w", i, err)
				return
			}
			rapidFiles[i] = f
		}()
	}

	for i := 0; i < numCopy; i++ {
		i := i
		subDir := client.File.Create().
			SetName(fmt.Sprintf("copy-dir-%d", i)).
			SetType(int(types.FileTypeFolder)).
			SetOwner(user).
			SetParent(dstDir).
			SetStoragePolicies(policy).
			SaveX(ctx)
		wg.Add(1)
		go func() {
			defer wg.Done()
			dstMap, _, err := fc.Copy(ctx, &inventory.CopyParameter{
				Files:  []*ent.File{seedFile},
				DstMap: map[int][]*ent.File{root.ID: {subDir}},
			})
			if err != nil {
				errs <- fmt.Errorf("copy-%d: %w", i, err)
				return
			}
			copiedFiles[i] = dstMap[seedFile.ID][0]
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	// Refcount must match exact join table row count.
	var joinCount int
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_entities WHERE entity_id = $1`, liveEnt.ID).Scan(&joinCount))
	reloadedEnt := client.Entity.GetX(ctx, liveEnt.ID)
	require.Equal(t, 1+numRapid+numCopy, joinCount)
	require.Equal(t, joinCount, reloadedEnt.ReferenceCount)

	// Every rapid-uploaded file kept its own exact timestamp.
	for i, rf := range rapidFiles {
		got := client.File.GetX(ctx, rf.ID)
		require.True(t, got.UpdatedAt.Equal(rapidTimes[i]), "rapid-%d updated_at = %v, want %v", i, got.UpdatedAt, rapidTimes[i])
	}
	// Download bytes through a copied file and confirm Copy preserved source updated_at.
	require.Equal(t, payload, readAllEntityBytes(t, ctx, fm, copiedFiles[0].PrimaryEntity))
	for i, cf := range copiedFiles {
		got := client.File.GetX(ctx, cf.ID)
		require.True(t, got.UpdatedAt.Equal(origEntTime), "copy-%d updated_at = %v, want %v", i, got.UpdatedAt.UTC(), origEntTime)
	}

	// Regression: concurrent rapid+Copy must not mutate entity.UpdatedAt.
	require.True(t, reloadedEnt.UpdatedAt.Equal(origEntTime), "entity.updated_at mutated after concurrent rapid+Copy: got %v, want %v", reloadedEnt.UpdatedAt.UTC(), origEntTime)

	// 2. Delete all linked files concurrently; refcount and join rows must both reach 0.
	allFiles := append([]*ent.File{seedFile}, rapidFiles...)
	allFiles = append(allFiles, copiedFiles...)
	delErrs := make(chan error, len(allFiles))
	for _, f := range allFiles {
		f := f
		wg.Add(1)
		go func() {
			defer wg.Done()
			loaded, err := client.File.Query().Where(entfile.ID(f.ID)).WithEntities().Only(ctx)
			if err != nil {
				delErrs <- err
				return
			}
			_, _, err = fc.Delete(ctx, []*ent.File{loaded}, nil)
			if err != nil {
				delErrs <- err
			}
		}()
	}
	wg.Wait()
	close(delErrs)
	for err := range delErrs {
		require.NoError(t, err)
	}

	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_entities WHERE entity_id = $1`, liveEnt.ID).Scan(&joinCount))
	require.Equal(t, 0, joinCount)
	require.Equal(t, 0, client.Entity.GetX(ctx, liveEnt.ID).ReferenceCount)
	require.NoError(t, fc.RemoveUnreferencedEntitiesByID(ctx, liveEnt.ID))
	require.False(t, client.Entity.Query().Where(entity.ID(liveEnt.ID)).ExistX(ctx))

	// 3. Stale entity (reference_count = 0): concurrent transactional CreateFile + Copy must
	//    both abort on PG via `WHERE reference_count > 0`, rolling back file inserts.
	staleEnt := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource("stale-" + suffix).
		SetSize(16).
		SetHash(hash).
		SetReferenceCount(0).
		SetCreatedBy(user.ID).
		SetStoragePolicyEntities(policy.ID).
		SaveX(ctx)
	staleFile := client.File.Create().
		SetName("stale.bin").
		SetType(int(types.FileTypeFile)).
		SetOwner(user).
		SetParent(root).
		SetSize(16).
		SetPrimaryEntity(staleEnt.ID).
		SetStoragePolicies(policy).
		AddEntities(staleEnt).
		SaveX(ctx)
	staleFile = client.File.Query().Where(entfile.ID(staleFile.ID)).WithMetadata().WithEntities().OnlyX(ctx)

	staleErrs := make([]error, 2)
	var staleWG sync.WaitGroup
	staleWG.Add(2)
	go func() {
		defer staleWG.Done()
		txFC, tx, txCtx, err := inventory.WithTx(ctx, fc)
		if err != nil {
			staleErrs[0] = err
			return
		}
		_, _, _, err = txFC.CreateFile(txCtx, root, &inventory.CreateFileParameters{
			FileType:        types.FileTypeFile,
			Name:            "should-fail-rapid-" + suffix + ".bin",
			StoragePolicyID: policy.ID,
			EntityParameters: &inventory.EntityParameters{
				LinkedEntityID: staleEnt.ID,
			},
		})
		_ = inventory.Rollback(tx)
		staleErrs[0] = err
	}()
	go func() {
		defer staleWG.Done()
		txFC, tx, txCtx, err := inventory.WithTx(ctx, fc)
		if err != nil {
			staleErrs[1] = err
			return
		}
		_, _, err = txFC.Copy(txCtx, &inventory.CopyParameter{
			Files:  []*ent.File{staleFile},
			DstMap: map[int][]*ent.File{root.ID: {dstDir}},
		})
		_ = inventory.Rollback(tx)
		staleErrs[1] = err
	}()
	staleWG.Wait()
	for i, err := range staleErrs {
		require.Error(t, err, "stale guard op %d unexpectedly succeeded", i)
		require.Contains(t, err.Error(), "no longer referenced")
	}
	require.Equal(t, 0, client.Entity.GetX(ctx, staleEnt.ID).ReferenceCount)
	require.False(t, client.File.Query().Where(entfile.Name("should-fail-rapid-"+suffix+".bin")).ExistX(ctx))
}
