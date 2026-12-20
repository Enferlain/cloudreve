package queue

import (
	"container/heap"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
)

var (
	// ErrQueueShutdown the queue is released and closed.
	ErrQueueShutdown = errors.New("queue has been closed and released")
	// ErrMaxCapacity Maximum size limit reached
	ErrMaxCapacity = errors.New("golang-queue: maximum size limit reached")
	// ErrNoTaskInQueue there is nothing in the queue
	ErrNoTaskInQueue = errors.New("golang-queue: no Task in queue")
)

type (
	Scheduler interface {
		// Queue add a new Task into the queue
		Queue(task Task) error
		// Request get a new Task from the queue
		Request() (Task, error)
		// Shutdown stop all worker
		Shutdown() error
	}
	scheduledTask struct {
		task       Task
		resumeTime int64
		seq        uint64
	}
	fifoScheduler struct {
		sync.Mutex
		taskQueue taskHeap
		capacity  int
		nextSeq   uint64
		logger    logging.Logger
		stopFlag  int32
	}
	taskHeap []scheduledTask
)

// Queue adds a Task to the min-heap ordered by (ResumeTime, submission seq).
func (s *fifoScheduler) Queue(task Task) error {
	if atomic.LoadInt32(&s.stopFlag) == 1 {
		return ErrQueueShutdown
	}

	s.Lock()
	defer s.Unlock()
	if s.capacity > 0 && len(s.taskQueue) >= s.capacity {
		return ErrMaxCapacity
	}

	s.nextSeq++
	heap.Push(&s.taskQueue, scheduledTask{
		task:       task,
		resumeTime: task.ResumeTime(),
		seq:        s.nextSeq,
	})

	return nil
}

// Request pops the earliest-ready Task (smallest ResumeTime, FIFO tie-break).
// Delayed tasks in the future never head-of-line block ready tasks.
func (s *fifoScheduler) Request() (Task, error) {
	if atomic.LoadInt32(&s.stopFlag) == 1 {
		return nil, ErrQueueShutdown
	}

	s.Lock()
	defer s.Unlock()
	if len(s.taskQueue) == 0 {
		return nil, ErrNoTaskInQueue
	}
	if s.taskQueue[0].resumeTime > time.Now().Unix() {
		return nil, ErrNoTaskInQueue
	}

	item := heap.Pop(&s.taskQueue).(scheduledTask)
	return item.task, nil
}

// Shutdown stops the scheduler.
func (s *fifoScheduler) Shutdown() error {
	if !atomic.CompareAndSwapInt32(&s.stopFlag, 0, 1) {
		return ErrQueueShutdown
	}

	return nil
}

// NewFifoScheduler creates a new min-heap scheduler ordered by ResumeTime then FIFO order.
func NewFifoScheduler(queueSize int, logger logging.Logger) Scheduler {
	return &fifoScheduler{
		taskQueue: make(taskHeap, 0),
		capacity:  queueSize,
		logger:    logger,
	}
}

// Implement heap.Interface
func (h taskHeap) Len() int {
	return len(h)
}

func (h taskHeap) Less(i, j int) bool {
	if h[i].resumeTime != h[j].resumeTime {
		return h[i].resumeTime < h[j].resumeTime
	}
	return h[i].seq < h[j].seq
}

func (h taskHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
}

func (h *taskHeap) Push(x any) {
	*h = append(*h, x.(scheduledTask))
}

func (h *taskHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}
