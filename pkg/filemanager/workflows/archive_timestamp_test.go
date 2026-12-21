package workflows

import (
	"archive/zip"
	"bytes"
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
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/queue"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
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
	require.Len(t, zr.File, 3)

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
		require.True(t, zf.Modified.UTC().Equal(want[zf.Name]), "entry %q modified = %v, want %v", zf.Name, zf.Modified.UTC(), want[zf.Name])
	}
}
