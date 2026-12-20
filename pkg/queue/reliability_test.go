package queue

import (
	"context"
	stdsql "database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/cloudreve/Cloudreve/v4/ent"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/gofrs/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

type testDep struct {
	l logging.Logger
}

func (d *testDep) ForkWithLogger(ctx context.Context, l logging.Logger) context.Context {
	return context.WithValue(ctx, logging.LoggerCtx{}, l)
}

type scriptTaskClient struct {
	inventory.TaskClient
	mu        sync.Mutex
	failCount map[task.Status]int
	failErr   error
	calls     map[task.Status]int
}

func (f *scriptTaskClient) Update(ctx context.Context, model *ent.Task, args *inventory.TaskArgs) (*ent.Task, error) {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[task.Status]int{}
	}
	f.calls[args.Status]++
	rem := f.failCount[args.Status]
	if rem > 0 {
		f.failCount[args.Status] = rem - 1
		err := f.failErr
		f.mu.Unlock()
		return nil, err
	}
	f.mu.Unlock()
	return f.TaskClient.Update(ctx, model, args)
}

type stubDBTask struct {
	*DBTask
	doFn      func(ctx context.Context) (task.Status, error)
	cleanedUp atomic.Bool
}

func (s *stubDBTask) Do(ctx context.Context) (task.Status, error) {
	return s.doFn(ctx)
}

func (s *stubDBTask) Cleanup(ctx context.Context) error {
	s.cleanedUp.Store(true)
	return nil
}

func openQueueTestDB(t *testing.T) (*ent.Client, inventory.TaskClient, *ent.User) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "queue.db")
	db, err := stdsql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	db.SetMaxOpenConns(2)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	require.NoError(t, client.Schema.Create(ctx))
	grp, err := client.Group.Create().SetName("user").SetPermissions(&boolset.BooleanSet{}).Save(ctx)
	require.NoError(t, err)
	u, err := client.User.Create().SetEmail("q@example.com").SetNick("q").SetGroupID(grp.ID).Save(ctx)
	require.NoError(t, err)
	return client, inventory.NewTaskClient(client, conf.SQLiteDB, nil), u
}

// Regression for Stage 2: inventory.taskClient.Update must NOT mutate in-memory
// fields before stm.Exec succeeds, and must persist args.PrivateState & args.Status.
// Also verifies taskClient.New stores uuid.Nil instead of SQL NULL for correlation_id.
func TestTaskClientUpdatePreservesInMemoryOnErrorAndUpdatesPrivateState(t *testing.T) {
	ctx := context.Background()
	client, tc, u := openQueueTestDB(t)

	// Passing uuid.Nil must not produce SQL NULL scan errors on read.
	created, err := tc.New(ctx, &inventory.TaskArgs{
		Status:       task.StatusQueued,
		Type:         MediaMetaTaskType,
		OwnerID:      u.ID,
		PublicState:  &types.TaskPublicState{},
		PrivateState: `{"step":1}`,
	})
	require.NoError(t, err)

	// Force Exec failure cleanly.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = tc.Update(canceledCtx, created, &inventory.TaskArgs{
		Status:       task.StatusProcessing,
		PublicState:  &types.TaskPublicState{RetryCount: 1},
		PrivateState: `{"step":2}`,
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "failed to create task")

	// In-memory model must remain completely unchanged.
	require.Equal(t, task.StatusQueued, created.Status)
	require.Equal(t, 0, created.PublicState.RetryCount)
	require.Equal(t, `{"step":1}`, created.PrivateState)

	// DB must still hold queued & step 1.
	persisted, err := client.Task.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, task.StatusQueued, persisted.Status)
	require.Equal(t, `{"step":1}`, persisted.PrivateState)

	// Successful update applies args.PrivateState and args.Status.
	_, err = tc.Update(ctx, persisted, &inventory.TaskArgs{
		Status:       task.StatusProcessing,
		PublicState:  &types.TaskPublicState{RetryCount: 2},
		PrivateState: `{"step":2}`,
	})
	require.NoError(t, err)
	reloaded, err := client.Task.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, task.StatusProcessing, reloaded.Status)
	require.Equal(t, `{"step":2}`, reloaded.PrivateState)
	require.Equal(t, 2, reloaded.PublicState.RetryCount)
}

func TestQueueWorkPersistenceLifecycleAndRecovery(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewConsoleLogger(logging.LevelError)
	// Typed transient DB error (PG deadlock 40P01).
	transientErr := &pq.Error{Code: "40P01", Message: "deadlock detected"}

	t.Run("transient_processing_failure_requeues_without_panic_or_cleanup", func(t *testing.T) {
		taskCtx := context.WithValue(ctx, logging.CorrelationIDCtx{}, uuid.Must(uuid.NewV4()))
		client, rawTC, u := openQueueTestDB(t)
		ftc := &scriptTaskClient{
			TaskClient: rawTC,
			failCount:  map[task.Status]int{task.StatusProcessing: 10}, // exhaust retries
			failErr:    transientErr,
		}
		q := New(logger, ftc, nil, &testDep{l: logger},
			WithName("test-q"),
			WithWorkerCount(1),
			WithMaxTaskExecution(5*time.Second),
		).(*queue)

		doCalled := atomic.Bool{}
		tk := &stubDBTask{
			DBTask: &DBTask{
				DirectOwner: u,
				Task:        &ent.Task{Type: MediaMetaTaskType, PublicState: &types.TaskPublicState{}},
			},
			doFn: func(ctx context.Context) (task.Status, error) {
				doCalled.Store(true)
				return task.StatusCompleted, nil
			},
		}
		require.NoError(t, q.QueueTask(taskCtx, tk))
		popped, err := q.scheduler.Request()
		require.NoError(t, err)
		q.metric.IncBusyWorker()
		q.work(popped)

		require.False(t, doCalled.Load(), "Do() must not run if processing state was not persisted")
		require.False(t, tk.cleanedUp.Load(), "Cleanup() must not run when Do() never started")
		require.Equal(t, 0, q.FailureTasks(), "transient DB error must not increment FailureTasks")
		require.Equal(t, 0, q.BusyWorkers())
		require.Equal(t, 4, ftc.calls[task.StatusProcessing], "should retry idempotent Update up to maxAttempts")

		persisted, err := client.Task.Get(ctx, tk.ID())
		require.NoError(t, err)
		require.Equal(t, task.StatusQueued, persisted.Status)
		require.Equal(t, task.StatusQueued, tk.Status(), "in-memory status must stay queued")
	})

	t.Run("transient_completed_failure_recovers_via_retry_and_updates_metric_after_persist", func(t *testing.T) {
		taskCtx := context.WithValue(ctx, logging.CorrelationIDCtx{}, uuid.Must(uuid.NewV4()))
		client, rawTC, u := openQueueTestDB(t)
		ftc := &scriptTaskClient{
			TaskClient: rawTC,
			failCount:  map[task.Status]int{task.StatusCompleted: 2}, // succeeds on 3rd attempt
			failErr:    transientErr,
		}
		q := New(logger, ftc, nil, &testDep{l: logger},
			WithName("test-q"),
			WithWorkerCount(1),
			WithMaxTaskExecution(5*time.Second),
		).(*queue)

		tk := &stubDBTask{
			DBTask: &DBTask{
				DirectOwner: u,
				Task:        &ent.Task{Type: MediaMetaTaskType, PublicState: &types.TaskPublicState{}},
			},
			doFn: func(ctx context.Context) (task.Status, error) {
				return task.StatusCompleted, nil
			},
		}
		require.NoError(t, q.QueueTask(taskCtx, tk))
		popped, err := q.scheduler.Request()
		require.NoError(t, err)
		q.metric.IncBusyWorker()
		q.work(popped)

		require.Equal(t, 3, ftc.calls[task.StatusCompleted])
		require.Equal(t, 1, q.SuccessTasks())
		require.True(t, tk.cleanedUp.Load())
		persisted, err := client.Task.Get(ctx, tk.ID())
		require.NoError(t, err)
		require.Equal(t, task.StatusCompleted, persisted.Status)
	})

	t.Run("permanent_completed_persist_failure_does_not_claim_success_or_rerun_do", func(t *testing.T) {
		taskCtx := context.WithValue(ctx, logging.CorrelationIDCtx{}, uuid.Must(uuid.NewV4()))
		client, rawTC, u := openQueueTestDB(t)
		ftc := &scriptTaskClient{
			TaskClient: rawTC,
			failCount:  map[task.Status]int{task.StatusCompleted: 10},
			failErr:    transientErr,
		}
		q := New(logger, ftc, nil, &testDep{l: logger},
			WithName("test-q"),
			WithWorkerCount(1),
			WithMaxTaskExecution(5*time.Second),
		).(*queue)

		var runs atomic.Int32
		tk := &stubDBTask{
			DBTask: &DBTask{
				DirectOwner: u,
				Task:        &ent.Task{Type: ExplicitEntityRecycleTaskType, PublicState: &types.TaskPublicState{}},
			},
			doFn: func(ctx context.Context) (task.Status, error) {
				runs.Add(1)
				return task.StatusCompleted, nil
			},
		}
		require.NoError(t, q.QueueTask(taskCtx, tk))
		popped, err := q.scheduler.Request()
		require.NoError(t, err)
		q.metric.IncBusyWorker()
		q.work(popped)

		require.Equal(t, int32(1), runs.Load(), "destructive task must never be re-executed after DB persist failure")
		require.Equal(t, 0, q.SuccessTasks(), "must not claim success when completed status failed to persist")
		require.False(t, tk.cleanedUp.Load())
		persisted, err := client.Task.Get(ctx, tk.ID())
		require.NoError(t, err)
		require.Equal(t, task.StatusProcessing, persisted.Status)
	})

	t.Run("persistent_suspending_failure_does_not_inflate_suspending_metric_or_duplicate", func(t *testing.T) {
		taskCtx := context.WithValue(ctx, logging.CorrelationIDCtx{}, uuid.Must(uuid.NewV4()))
		client, rawTC, u := openQueueTestDB(t)
		ftc := &scriptTaskClient{
			TaskClient: rawTC,
			failCount:  map[task.Status]int{task.StatusSuspending: 10},
			failErr:    transientErr,
		}
		q := New(logger, ftc, nil, &testDep{l: logger},
			WithName("test-q"),
			WithWorkerCount(1),
			WithMaxTaskExecution(5*time.Second),
			WithMaxRetry(1),
			WithRetryDelay(10*time.Millisecond),
		).(*queue)

		tk := &stubDBTask{
			DBTask: &DBTask{
				DirectOwner: u,
				Task:        &ent.Task{Type: MediaMetaTaskType, PublicState: &types.TaskPublicState{}},
			},
			doFn: func(ctx context.Context) (task.Status, error) {
				return task.StatusError, errors.New("transient extraction error")
			},
		}
		require.NoError(t, q.QueueTask(taskCtx, tk))
		popped, err := q.scheduler.Request()
		require.NoError(t, err)
		q.metric.IncBusyWorker()
		q.work(popped)

		require.Equal(t, 0, q.SuspendingTasks(), "must not increment SuspendingTasks when persist failed")
		persisted, err := client.Task.Get(ctx, tk.ID())
		require.NoError(t, err)
		require.Equal(t, task.StatusProcessing, persisted.Status)
	})

	t.Run("restart_resumes_stuck_processing_and_queued_tasks", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "restart.db")
		open := func() (*ent.Client, inventory.TaskClient) {
			db, err := stdsql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			db.SetMaxOpenConns(1)
			c := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
			return c, inventory.NewTaskClient(c, conf.SQLiteDB, nil)
		}

		c1, tc1 := open()
		require.NoError(t, c1.Schema.Create(ctx))
		grp, err := c1.Group.Create().SetName("user").SetPermissions(&boolset.BooleanSet{}).Save(ctx)
		require.NoError(t, err)
		u, err := c1.User.Create().SetEmail("r@example.com").SetNick("r").SetGroupID(grp.ID).Save(ctx)
		require.NoError(t, err)

		// Simulate tasks left mid-flight across process kill:
		// 1) queued, 2) processing, 3) suspending (ready now), 4) completed (must NOT resume).
		tQueued, err := tc1.New(ctx, &inventory.TaskArgs{Status: task.StatusQueued, Type: "repro_resume_test", OwnerID: u.ID, PublicState: &types.TaskPublicState{}})
		require.NoError(t, err)
		tProc, err := tc1.New(ctx, &inventory.TaskArgs{Status: task.StatusProcessing, Type: "repro_resume_test", OwnerID: u.ID, PublicState: &types.TaskPublicState{}})
		require.NoError(t, err)
		tSusp, err := tc1.New(ctx, &inventory.TaskArgs{Status: task.StatusSuspending, Type: "repro_resume_test", OwnerID: u.ID, PublicState: &types.TaskPublicState{ResumeTime: 0}})
		require.NoError(t, err)
		tDone, err := tc1.New(ctx, &inventory.TaskArgs{Status: task.StatusCompleted, Type: "repro_resume_test", OwnerID: u.ID, PublicState: &types.TaskPublicState{}})
		require.NoError(t, err)
		require.NoError(t, c1.Close())

		var executed sync.Map
		var wg sync.WaitGroup
		wg.Add(3)
		RegisterResumableTaskFactory("repro_resume_test", func(model *ent.Task) Task {
			return &stubDBTask{
				DBTask: &DBTask{Task: model},
				doFn: func(ctx context.Context) (task.Status, error) {
					executed.Store(model.ID, true)
					wg.Done()
					return task.StatusCompleted, nil
				},
			}
		})

		c2, tc2 := open()
		defer c2.Close()
		q := New(logger, tc2, nil, &testDep{l: logger},
			WithName("resume-q"),
			WithWorkerCount(2),
			WithMaxTaskExecution(5*time.Second),
			WithResumeTaskType("repro_resume_test"),
			WithTaskPullInterval(10*time.Millisecond),
		)
		q.Start()
		doneCh := make(chan struct{})
		go func() { wg.Wait(); close(doneCh) }()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for resumed tasks")
		}
		q.Shutdown()

		// Wait briefly for terminal DB writes to finish.
		require.Eventually(t, func() bool {
			for _, id := range []int{tQueued.ID, tProc.ID, tSusp.ID, tDone.ID} {
				row, gerr := c2.Task.Get(ctx, id)
				if gerr != nil || row.Status != task.StatusCompleted {
					return false
				}
			}
			return true
		}, 2*time.Second, 20*time.Millisecond)

		_, ok := executed.Load(tDone.ID)
		require.False(t, ok, "already-completed task must not re-run")
	})
}

// Regression for Stage 2: min-heap scheduler pops ready tasks in FIFO order
// even when future suspended tasks are present.
func TestSchedulerNoHeadOfLineBlockingAndFIFOOrder(t *testing.T) {
	s := NewFifoScheduler(0, logging.NewConsoleLogger(logging.LevelError))

	ready1 := &stubDBTask{DBTask: &DBTask{Task: &ent.Task{ID: 1, PublicState: &types.TaskPublicState{ResumeTime: 0}}}}
	delayed := &stubDBTask{DBTask: &DBTask{Task: &ent.Task{ID: 2, PublicState: &types.TaskPublicState{ResumeTime: time.Now().Add(time.Hour).Unix()}}}}
	ready2 := &stubDBTask{DBTask: &DBTask{Task: &ent.Task{ID: 3, PublicState: &types.TaskPublicState{ResumeTime: 0}}}}

	require.NoError(t, s.Queue(ready1))
	require.NoError(t, s.Queue(delayed))
	require.NoError(t, s.Queue(ready2))

	got1, err := s.Request()
	require.NoError(t, err)
	require.Equal(t, 1, got1.ID())

	got2, err := s.Request()
	require.NoError(t, err)
	require.Equal(t, 3, got2.ID())

	got3, err := s.Request()
	require.Nil(t, got3)
	require.ErrorIs(t, err, ErrNoTaskInQueue)
}

// Regression for Flash review finding: concurrent CancelTask vs work must
// serialize per-task transitions so a canceled task is never resurrected and
// SuspendingTasks never underflows.
func TestCancelTaskVsWorkNoRaceOrUnderflow(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewConsoleLogger(logging.LevelError)
	client, rawTC, u := openQueueTestDB(t)
	reg := NewTaskRegistry()
	q := New(logger, rawTC, reg, &testDep{l: logger},
		WithName("cancel-race-q"),
		WithWorkerCount(1),
		WithMaxTaskExecution(5*time.Second),
	).(*queue)

	for i := 0; i < 20; i++ {
		doCalled := atomic.Bool{}
		tk := &stubDBTask{
			DBTask: &DBTask{
				DirectOwner: u,
				Task:        &ent.Task{Type: MediaMetaTaskType, PublicState: &types.TaskPublicState{}},
			},
			doFn: func(ctx context.Context) (task.Status, error) {
				doCalled.Store(true)
				return task.StatusCompleted, nil
			},
		}
		require.NoError(t, q.QueueTask(ctx, tk))
		// Mark suspending in DB & memory to exercise DecSuspendingTask path.
		res, err := rawTC.Update(ctx, snapshotTaskModel(tk), &inventory.TaskArgs{
			Status:      task.StatusSuspending,
			PublicState: &types.TaskPublicState{},
		})
		require.NoError(t, err)
		tk.OnPersisted(res)
		q.metric.IncSuspendingTask()

		var wg sync.WaitGroup
		var canceled atomic.Bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			canceled.Store(q.CancelTask(ctx, tk.ID()))
		}()
		go func() {
			defer wg.Done()
			q.metric.IncBusyWorker()
			q.work(tk)
		}()
		wg.Wait()

		// SuspendingTasks must never underflow (go negative / huge uint64).
		require.Equal(t, 0, q.SuspendingTasks(), "SuspendingTasks must return to exactly 0 on iteration %d", i)

		persisted, err := client.Task.Get(ctx, tk.ID())
		require.NoError(t, err)
		if canceled.Load() {
			require.False(t, doCalled.Load(), "canceled task must never execute Do() (iter %d)", i)
			require.Equal(t, task.StatusCanceled, persisted.Status)
		} else {
			require.True(t, doCalled.Load())
			require.Equal(t, task.StatusCompleted, persisted.Status)
		}
	}
}

type fastCompleteScheduler struct {
	inner Scheduler
	runFn func(Task)
	err   error
}

func (s *fastCompleteScheduler) Queue(t Task) error {
	if s.err != nil {
		return s.err
	}
	if err := s.inner.Queue(t); err != nil {
		return err
	}
	// Simulate a fast worker popping, finishing, and deleting from registry
	// synchronously before QueueTask returns.
	if popped, err := s.inner.Request(); err == nil && popped != nil {
		s.runFn(popped)
	}
	return nil
}

func (s *fastCompleteScheduler) Request() (Task, error) { return s.inner.Request() }
func (s *fastCompleteScheduler) Shutdown() error        { return s.inner.Shutdown() }

// Regression: QueueTask must register tasks before scheduling so a fast worker
// completing before QueueTask returns cannot leak the finished task in registry.
func TestQueueTaskRegistersBeforeSchedulingNoRegistryLeak(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewConsoleLogger(logging.LevelError)
	_, rawTC, u := openQueueTestDB(t)
	reg := NewTaskRegistry()
	q := New(logger, rawTC, reg, &testDep{l: logger},
		WithName("reg-leak-q"),
		WithWorkerCount(1),
		WithMaxTaskExecution(5*time.Second),
	).(*queue)

	q.scheduler = &fastCompleteScheduler{
		inner: q.scheduler,
		runFn: func(taskObj Task) {
			q.metric.IncBusyWorker()
			q.work(taskObj)
		},
	}

	tk := &stubDBTask{
		DBTask: &DBTask{
			DirectOwner: u,
			Task:        &ent.Task{Type: MediaMetaTaskType, PublicState: &types.TaskPublicState{}},
		},
		doFn: func(ctx context.Context) (task.Status, error) {
			return task.StatusCompleted, nil
		},
	}
	require.NoError(t, q.QueueTask(ctx, tk))
	_, stillRegistered := reg.Get(tk.ID())
	require.False(t, stillRegistered, "completed task must not leak in queue registry")

	// Also verify enqueue failure removes the pre-registered entry.
	q.scheduler = &fastCompleteScheduler{err: ErrMaxCapacity}
	tkFail := &stubDBTask{
		DBTask: &DBTask{
			DirectOwner: u,
			Task:        &ent.Task{Type: MediaMetaTaskType, PublicState: &types.TaskPublicState{}},
		},
	}
	require.ErrorIs(t, q.QueueTask(ctx, tkFail), ErrMaxCapacity)
	_, stillRegistered = reg.Get(tkFail.ID())
	require.False(t, stillRegistered, "failed-to-enqueue task must be removed from queue registry")
}
