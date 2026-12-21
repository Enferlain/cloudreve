package workflows

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/queue"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/mholt/archives"
	"github.com/stretchr/testify/require"
)

func TestSlaveCreateArchiveTaskPreservesLogicalModified(t *testing.T) {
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

	client := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx, _ := newRelocateTestDep(t, client)

	policy := client.StoragePolicy.Create().
		SetName("local").
		SetType(string(types.PolicyTypeLocal)).
		SetStatus(storagepolicy.StatusActive).
		SetSettings(&types.PolicySetting{}).
		SaveX(ctx)

	payload := []byte("shared-slave-archive-bytes-0123456789")
	blobPath := filepath.Join(tmp, "shared.bin")
	require.NoError(t, os.WriteFile(blobPath, payload, 0o644))

	entityTime := time.Date(2020, 2, 4, 6, 8, 10, 0, time.UTC)
	tsCopy := time.Date(2024, 8, 12, 16, 18, 20, 0, time.UTC)
	shared := client.Entity.Create().
		SetType(int(types.EntityTypeVersion)).
		SetSource(blobPath).
		SetSize(int64(len(payload))).
		SetReferenceCount(2).
		SetStoragePolicyEntities(policy.ID).
		SetUpdatedAt(entityTime).
		SaveX(ctx)

	state := &SlaveCreateArchiveTaskState{
		Entities: []SlaveCreateArchiveEntity{
			{Entity: shared, Path: "/orig.bin", Modified: entityTime},
			{Entity: shared, Path: "/copy.bin", Modified: tsCopy},
			{Entity: shared, Path: "/legacy.bin"}, // zero Modified falls back to entity.UpdatedAt()
			{Entity: shared, Path: "/unknown.bin", ModifiedUnknown: true},
		},
		Policies: map[int]*ent.StoragePolicy{
			policy.ID: policy,
		},
	}
	raw, err := json.Marshal(state)
	require.NoError(t, err)

	tk := &SlaveCreateArchiveTask{
		InMemoryTask: &queue.InMemoryTask{
			DBTask: &queue.DBTask{
				Task: &ent.Task{
					ID:           1,
					Type:         queue.SlaveCreateArchiveTaskType,
					PrivateState: string(raw),
					PublicState: &types.TaskPublicState{
						SlaveTaskProps: &types.SlaveTaskProps{
							MasterSiteID: "test-master",
						},
					},
				},
			},
		},
		l:        logging.NewConsoleLogger(logging.LevelError),
		progress: make(queue.Progresses),
	}

	status, err := tk.Do(ctx)
	require.NoError(t, err)
	require.Equal(t, task.StatusCompleted, status)
	require.NotEmpty(t, tk.state.ZipFilePath)
	t.Cleanup(func() { _ = os.RemoveAll(tk.state.TempPath) })

	zipBytes, err := os.ReadFile(tk.state.ZipFilePath)
	require.NoError(t, err)
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	require.NoError(t, err)
	require.Len(t, zr.File, 4)

	want := map[string]time.Time{
		"/orig.bin":   entityTime,
		"/copy.bin":   tsCopy,
		"/legacy.bin": entityTime,
	}
	for _, zf := range zr.File {
		rc, err := zf.Open()
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, err)
		require.Equal(t, payload, got)
		if zf.Name == "/unknown.bin" {
			require.Zero(t, zf.ModifiedDate, "/unknown.bin must leave DOS date zero")
			require.Zero(t, zf.ModifiedTime, "/unknown.bin must leave DOS time zero")
			m, c := fs.ExtractZipTimestamps(zf.Extra)
			require.Nil(t, m, "/unknown.bin must not emit extended mtime")
			require.Nil(t, c)
			continue
		}
		require.True(t, zf.Modified.UTC().Equal(want[zf.Name]), "entry %q modified = %v, want %v", zf.Name, zf.Modified.UTC(), want[zf.Name])
	}
}

func TestExtractUploadPropsRecoversSourceCreatedAnd100nsModified(t *testing.T) {
	srcMod := time.Date(2024, 3, 11, 9, 15, 37, 123456700, time.UTC)
	srcCr := time.Date(2019, 4, 3, 2, 1, 59, 654321000, time.UTC)
	pre1970 := time.Date(1969, 12, 31, 23, 59, 59, 500000000, time.UTC)
	epoch0 := time.Unix(0, 0).UTC()

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := []struct {
		name string
		mod  time.Time
		cr   *time.Time
	}{
		{name: "with-birth.txt", mod: srcMod, cr: &srcCr},
		{name: "epoch0.txt", mod: epoch0, cr: nil},
		{name: "pre1970.txt", mod: pre1970, cr: nil},
		{name: "unknown-mtime.txt", mod: time.Time{}, cr: nil},
		{name: "unknown-mtime-with-birth.txt", mod: time.Time{}, cr: &srcCr},
	}
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		fs.ApplyZipTimestamps(h, e.mod, e.cr)
		w, err := zw.CreateHeader(h)
		require.NoError(t, err)
		_, err = w.Write([]byte("payload-" + e.name))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())

	got := make(map[string]*fs.UploadProps)
	err := (archives.Zip{}).Extract(t.Context(), bytes.NewReader(buf.Bytes()), func(_ context.Context, f archives.FileInfo) error {
		uri, err := fs.NewUriFromString("cloudreve://my/" + f.NameInArchive)
		require.NoError(t, err)
		got[f.NameInArchive] = extractUploadProps(uri, f)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, got, 5)

	require.NotNil(t, got["with-birth.txt"].LastModified)
	require.True(t, got["with-birth.txt"].LastModified.Equal(srcMod))
	require.True(t, got["with-birth.txt"].LastModifiedIsSource)
	require.NotNil(t, got["with-birth.txt"].SourceCreatedAt)
	require.True(t, got["with-birth.txt"].SourceCreatedAt.Equal(srcCr))

	require.NotNil(t, got["epoch0.txt"].LastModified)
	require.True(t, got["epoch0.txt"].LastModified.Equal(epoch0))
	require.True(t, got["epoch0.txt"].LastModifiedIsSource)
	require.Nil(t, got["epoch0.txt"].SourceCreatedAt)

	require.NotNil(t, got["pre1970.txt"].LastModified)
	require.True(t, got["pre1970.txt"].LastModified.Equal(pre1970))
	require.True(t, got["pre1970.txt"].LastModifiedIsSource)
	require.Nil(t, got["pre1970.txt"].SourceCreatedAt)

	// Default DOS zero sentinel (1979-11-30) MUST NOT be mistaken for a source timestamp.
	require.Nil(t, got["unknown-mtime.txt"].LastModified)
	require.False(t, got["unknown-mtime.txt"].LastModifiedIsSource)
	require.Nil(t, got["unknown-mtime.txt"].SourceCreatedAt)

	require.Nil(t, got["unknown-mtime-with-birth.txt"].LastModified)
	require.False(t, got["unknown-mtime-with-birth.txt"].LastModifiedIsSource)
	require.NotNil(t, got["unknown-mtime-with-birth.txt"].SourceCreatedAt)
	require.True(t, got["unknown-mtime-with-birth.txt"].SourceCreatedAt.Equal(srcCr))
}
