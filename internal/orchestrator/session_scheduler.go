package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// SessionScheduler serializes operations targeting the same sessionKey (FIFO
// mailbox per session) while running operations across distinct sessionKeys in
// parallel. This isolates Chief delivery, dispatch lifecycle mutations, and
// future L3 Chief turn orchestration against per-session reentrancy races.
type SessionScheduler struct {
	mu      sync.Mutex
	closed  bool
	queues  map[string]*sessionMailbox
	wg      sync.WaitGroup
	baseCtx context.Context
	cancel  context.CancelFunc
}

type mailboxTask struct {
	ctx  context.Context
	fn   func(context.Context) error
	done chan error
}

type sessionMailbox struct {
	key     string
	mu      sync.Mutex
	queue   []mailboxTask
	running bool
}

// NewSessionScheduler creates a per-session FIFO mailbox scheduler bound to parent ctx.
func NewSessionScheduler(parent context.Context) *SessionScheduler {
	if parent == nil {
		parent = context.Background()
	}
	baseCtx, cancel := context.WithCancel(parent)
	return &SessionScheduler{
		queues:  make(map[string]*sessionMailbox),
		baseCtx: baseCtx,
		cancel:  cancel,
	}
}

// Do enqueues fn onto sessionKey's serial mailbox and blocks until fn finishes
// or ctx is canceled before execution begins.
func (s *SessionScheduler) Do(ctx context.Context, sessionKey string, fn func(context.Context) error) error {
	if s == nil || fn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		key = "default"
	}

	task := mailboxTask{
		ctx:  ctx,
		fn:   fn,
		done: make(chan error, 1),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return context.Canceled
	}
	mb, ok := s.queues[key]
	if !ok {
		mb = &sessionMailbox{key: key}
		s.queues[key] = mb
	}
	mb.mu.Lock()
	mb.queue = append(mb.queue, task)
	startWorker := !mb.running
	if startWorker {
		mb.running = true
		s.wg.Add(1)
	}
	mb.mu.Unlock()
	s.mu.Unlock()

	if startWorker {
		go s.drainMailbox(mb)
	}

	select {
	case err := <-task.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Submit enqueues fn onto sessionKey's serial mailbox asynchronously.
func (s *SessionScheduler) Submit(sessionKey string, fn func(context.Context)) bool {
	if s == nil || fn == nil {
		return false
	}
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		key = "default"
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	mb, ok := s.queues[key]
	if !ok {
		mb = &sessionMailbox{key: key}
		s.queues[key] = mb
	}
	mb.mu.Lock()
	mb.queue = append(mb.queue, mailboxTask{
		ctx: s.baseCtx,
		fn: func(c context.Context) error {
			fn(c)
			return nil
		},
	})
	startWorker := !mb.running
	if startWorker {
		mb.running = true
		s.wg.Add(1)
	}
	mb.mu.Unlock()
	s.mu.Unlock()

	if startWorker {
		go s.drainMailbox(mb)
	}
	return true
}

func (s *SessionScheduler) drainMailbox(mb *sessionMailbox) {
	defer s.wg.Done()
	for {
		mb.mu.Lock()
		if len(mb.queue) == 0 {
			mb.running = false
			mb.mu.Unlock()
			s.cleanupEmptyMailbox(mb)
			return
		}
		task := mb.queue[0]
		mb.queue[0] = mailboxTask{}
		mb.queue = mb.queue[1:]
		mb.mu.Unlock()

		var err error
		if task.ctx != nil && task.ctx.Err() != nil {
			err = task.ctx.Err()
		} else if s.baseCtx.Err() != nil {
			err = s.baseCtx.Err()
		} else {
			err = s.runTaskSafe(task.ctx, task.fn)
		}
		if task.done != nil {
			task.done <- err
		}
	}
}

func (s *SessionScheduler) runTaskSafe(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("session_scheduler panic: %v", r)
		}
	}()
	return fn(ctx)
}

func (s *SessionScheduler) cleanupEmptyMailbox(mb *sessionMailbox) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mb.mu.Lock()
	empty := !mb.running && len(mb.queue) == 0
	mb.mu.Unlock()
	if empty && s.queues[mb.key] == mb {
		delete(s.queues, mb.key)
	}
}

// Close rejects new tasks, cancels the scheduler context, and waits for in-flight
// mailbox workers to drain.
func (s *SessionScheduler) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	s.cancel()
	s.wg.Wait()
}
