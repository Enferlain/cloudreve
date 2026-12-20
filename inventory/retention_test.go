package inventory

import (
	"context"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/schema"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/stretchr/testify/require"
)

func TestActivityDeleteBeforeBatchedHardDelete(t *testing.T) {
	ctx := context.Background()
	client, _, _ := openTestSQLiteWAL(t, 1)
	ac := NewActivityClient(client, conf.SQLiteDB)

	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	newTime := time.Now().Add(-1 * time.Hour)

	const (
		oldCount = deleteBatchLimit + 250 // spans 2 batches
		newCount = 15
	)
	bulk := make([]*ent.ActivityEventCreate, 0, oldCount+newCount)
	for i := 0; i < oldCount; i++ {
		bulk = append(bulk, client.ActivityEvent.Create().SetType(1).SetCreatedAt(oldTime))
	}
	for i := 0; i < newCount; i++ {
		bulk = append(bulk, client.ActivityEvent.Create().SetType(1).SetCreatedAt(newTime))
	}
	_, err := client.ActivityEvent.CreateBulk(bulk...).Save(ctx)
	require.NoError(t, err)

	deleted, err := ac.DeleteBefore(ctx, time.Now().Add(-24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, oldCount, deleted)

	// Verify physical deletion (no soft-deleted rows left behind).
	remaining, err := client.ActivityEvent.Query().Count(schema.SkipSoftDelete(ctx))
	require.NoError(t, err)
	require.Equal(t, newCount, remaining)
}

func TestTaskDeleteByBatchedHardDeletePreservesNonTerminal(t *testing.T) {
	ctx := context.Background()
	client, _, _ := openTestSQLiteWAL(t, 1)
	u, _, _ := seedReliabilityFixture(t, client)
	tc := NewTaskClient(client, conf.SQLiteDB, nil)

	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	newTime := time.Now().Add(-1 * time.Hour)

	const oldDone = deleteBatchLimit + 120 // spans 2 batches
	bulk := make([]*ent.TaskCreate, 0, oldDone+5)
	for i := 0; i < oldDone; i++ {
		st := task.StatusCompleted
		if i%10 == 0 {
			st = task.StatusCanceled
		}
		bulk = append(bulk, client.Task.Create().
			SetType("media_meta").SetStatus(st).SetPublicState(&types.TaskPublicState{}).
			SetUserID(u.ID).SetCreatedAt(oldTime))
	}
	// Recent completed task must survive.
	bulk = append(bulk, client.Task.Create().
		SetType("media_meta").SetStatus(task.StatusCompleted).SetPublicState(&types.TaskPublicState{}).
		SetUserID(u.ID).SetCreatedAt(newTime))
	// Old non-terminal / error tasks must survive.
	for _, st := range []task.Status{task.StatusError, task.StatusProcessing, task.StatusQueued, task.StatusSuspending} {
		bulk = append(bulk, client.Task.Create().
			SetType("media_meta").SetStatus(st).SetPublicState(&types.TaskPublicState{}).
			SetUserID(u.ID).SetCreatedAt(oldTime))
	}
	_, err := client.Task.CreateBulk(bulk...).Save(ctx)
	require.NoError(t, err)

	require.NoError(t, tc.DeleteBy(ctx, &DeleteTaskArgs{
		NotAfter: time.Now().Add(-24 * time.Hour),
		Status:   []task.Status{task.StatusCompleted, task.StatusCanceled},
	}))

	// Verify physical deletion with SkipSoftDelete.
	remaining, err := client.Task.Query().Count(schema.SkipSoftDelete(ctx))
	require.NoError(t, err)
	require.Equal(t, 5, remaining, "only recent completed + old error/processing/queued/suspending should remain")

	// Verify DeleteByIDs also hard-deletes physically.
	oneID, err := client.Task.Query().Where(task.StatusEQ(task.StatusCompleted)).FirstID(ctx)
	require.NoError(t, err)
	require.NoError(t, tc.DeleteByIDs(ctx, oneID))
	remaining, err = client.Task.Query().Count(schema.SkipSoftDelete(ctx))
	require.NoError(t, err)
	require.Equal(t, 4, remaining)
}
