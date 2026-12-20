package inventory

import (
	"context"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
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

type interceptDeleteDriver struct {
	dialect.Driver
	onBeforeDelete func(ctx context.Context) error
	fired          bool
}

func (d *interceptDeleteDriver) Exec(ctx context.Context, query string, args, v any) error {
	if !d.fired && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "DELETE ") {
		d.fired = true
		if err := d.onBeforeDelete(ctx); err != nil {
			return err
		}
	}
	return d.Driver.Exec(ctx, query, args, v)
}

func TestTaskDeleteByReappliesPredicatesOnConcurrentStatusChange(t *testing.T) {
	ctx := context.Background()
	_, rawDB, _ := openTestSQLiteWAL(t, 1)
	baseDrv := entsql.OpenDB(dialect.SQLite, rawDB)
	var targetID, victimID int
	drv := &interceptDeleteDriver{
		Driver: baseDrv,
		onBeforeDelete: func(ctx context.Context) error {
			// Flip target from completed -> queued AFTER ID selection and RIGHT BEFORE DELETE executes!
			_, err := rawDB.ExecContext(ctx, "UPDATE tasks SET status = 'queued' WHERE id = ?", targetID)
			return err
		},
	}
	client := ent.NewClient(ent.Driver(drv))
	t.Cleanup(func() { _ = client.Close() })
	u, _, _ := seedReliabilityFixture(t, client)
	tc := NewTaskClient(client, conf.SQLiteDB, nil)

	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	target, err := client.Task.Create().
		SetType("media_meta").SetStatus(task.StatusCompleted).SetPublicState(&types.TaskPublicState{}).
		SetUserID(u.ID).SetCreatedAt(oldTime).Save(ctx)
	require.NoError(t, err)
	targetID = target.ID
	victim, err := client.Task.Create().
		SetType("media_meta").SetStatus(task.StatusCompleted).SetPublicState(&types.TaskPublicState{}).
		SetUserID(u.ID).SetCreatedAt(oldTime).Save(ctx)
	require.NoError(t, err)
	victimID = victim.ID

	// DeleteBy must delete only victim and spare target even though target was in the selected IDs!
	require.NoError(t, tc.DeleteBy(ctx, &DeleteTaskArgs{
		NotAfter: time.Now().Add(-24 * time.Hour),
		Types:    []string{"media_meta"},
		Status:   []task.Status{task.StatusCompleted},
	}))
	require.True(t, drv.fired, "interceptor must have fired between SELECT and DELETE")

	var cnt int
	require.NoError(t, rawDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE id = ?", victimID).Scan(&cnt))
	require.Equal(t, 0, cnt)
	require.NoError(t, rawDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE id = ?", targetID).Scan(&cnt))
	require.Equal(t, 1, cnt, "task transitioned completed->queued before DELETE must not be deleted")
}

func TestActivityDeleteBeforeReappliesPredicatesOnConcurrentChange(t *testing.T) {
	ctx := context.Background()
	_, rawDB, _ := openTestSQLiteWAL(t, 1)
	baseDrv := entsql.OpenDB(dialect.SQLite, rawDB)
	var keptID, deletedID int
	drv := &interceptDeleteDriver{
		Driver: baseDrv,
		onBeforeDelete: func(ctx context.Context) error {
			// Move kept event into the retention window AFTER ID selection and before DELETE.
			_, err := rawDB.ExecContext(ctx, "UPDATE activity_events SET created_at = ? WHERE id = ?", time.Now(), keptID)
			return err
		},
	}
	client := ent.NewClient(ent.Driver(drv))
	t.Cleanup(func() { _ = client.Close() })
	ac := NewActivityClient(client, conf.SQLiteDB)

	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	kept, err := client.ActivityEvent.Create().SetType(1).SetCreatedAt(oldTime).Save(ctx)
	require.NoError(t, err)
	keptID = kept.ID
	del, err := client.ActivityEvent.Create().SetType(1).SetCreatedAt(oldTime).Save(ctx)
	require.NoError(t, err)
	deletedID = del.ID

	n, err := ac.DeleteBefore(ctx, time.Now().Add(-24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.True(t, drv.fired)

	var cnt int
	require.NoError(t, rawDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM activity_events WHERE id = ?", deletedID).Scan(&cnt))
	require.Equal(t, 0, cnt)
	require.NoError(t, rawDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM activity_events WHERE id = ?", keptID).Scan(&cnt))
	require.Equal(t, 1, cnt)
}
