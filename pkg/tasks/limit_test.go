// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"sync"
	"testing"
	"time"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// stuckWorker is a transport on which peer "stuck" reads nothing until it is freed.
type stuckWorker struct {
	captureSend
	free chan struct{}
}

func (s *stuckWorker) send(peerID string, opcode uint16, body []byte) error {
	if peerID == "stuck" {
		<-s.free
	}
	return s.fn(peerID, opcode, body)
}

func (s *stuckWorker) took(peerID string) int {
	n := 0
	for _, c := range s.snapshot() {
		if c.peerID == peerID {
			n++
		}
	}
	return n
}

// A worker that does not read holds up nobody: its task goes to a worker that does,
// other queues go on, and it is given work again once it reads.
func TestStuckWorkerHoldsUpNobody(t *testing.T) {
	w := &stuckWorker{free: make(chan struct{})}
	d := newDispatcher()
	d.send, d.limit = w.send, 20*time.Millisecond
	for _, s := range []struct{ peer, queue string }{{"stuck", "q"}, {"stuck", "alone"}, {"live", "q"}, {"live", "other"}} {
		if _, err := d.Subscribe(s.peer, "ns", s.queue, kindWorkflow); err != nil {
			t.Fatal(err)
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		var all sync.WaitGroup
		for _, q := range []string{"q", "q", "alone", "other"} {
			all.Go(func() { d.EnqueueWorkflowTask(Principal{}, "ns", q, "wf-"+q, newRandID(), "T", 1, nil) })
		}
		all.Wait()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("starting work waits for the worker that does not read")
	}
	if n := w.took("live"); n != 3 {
		t.Fatalf("the live worker took %d tasks, want the 2 of its shared queue and 1 of its own", n)
	}
	if d.HasSubscribers("ns", "alone", kindWorkflow) {
		t.Fatal("a worker that does not read counts as one that takes tasks")
	}

	close(w.free)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		d.mu.Lock()
		left, stalled := len(d.pending), len(d.stalled)
		d.mu.Unlock()
		if left == 0 && stalled == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the worker reads again and %d queues still wait", left)
		}
	}
	if !d.HasSubscribers("ns", "alone", kindWorkflow) {
		t.Fatal("a worker that reads again gets no tasks")
	}
}

// bounds records whether each call to the backend carries a limit.
type bounds struct {
	backend
	free []string
}

func (b *bounds) see(ctx context.Context, op string) {
	if _, ok := ctx.Deadline(); !ok {
		b.free = append(b.free, op)
	}
}

func (b *bounds) put(ctx context.Context, _ Principal, _ string, _ []byte) error {
	b.see(ctx, "put")
	return nil
}

func (b *bounds) get(ctx context.Context, _ Principal, _ string) ([]byte, bool, error) {
	b.see(ctx, "get")
	return nil, false, nil
}

func (b *bounds) del(ctx context.Context, _ Principal, _ string) error {
	b.see(ctx, "del")
	return nil
}

func (b *bounds) write(ctx context.Context, _ Principal, _ []storepkg.Row, _ []string) error {
	b.see(ctx, "write")
	return nil
}

func (b *bounds) list(ctx context.Context, _ Principal, _ string, _ func(string, []byte) error) error {
	b.see(ctx, "list")
	return nil
}

func (b *bounds) scan(ctx context.Context, _ Principal, _, _ string, _ int, _ func(string, []byte) error) error {
	b.see(ctx, "scan")
	return nil
}

func (b *bounds) every(ctx context.Context, _ string, _ func(Principal, string, []byte) error) error {
	b.see(ctx, "every")
	return nil
}

func (b *bounds) tenants(ctx context.Context) ([]Principal, error) {
	b.see(ctx, "tenants")
	return nil, nil
}

func (b *bounds) mutateActivity(ctx context.Context, _ Principal, _, _, _ string, _ storepkg.ActivityMutator) ([]byte, *storepkg.ActivityWakeup, error) {
	b.see(ctx, "mutateActivity")
	return nil, nil, nil
}

func (b *bounds) hasPausedKey(ctx context.Context, _ Principal, _, _, _, _ string) bool {
	b.see(ctx, "hasPausedKey")
	return false
}

// A reply that never comes ends the call and not the scheduler: every call to the
// store carries a limit, shorter than the term of a lock for a single operation.
func TestStoreCallsAreLimited(t *testing.T) {
	b := &bounds{}
	s := &store{be: b}
	_ = s.put("k", 1)
	_, _ = s.get("k", new(int))
	_ = s.del("k")
	_ = s.write(nil, nil)
	_ = s.list("k", nil)
	_ = s.scan("k", "", 1, nil)
	_ = s.listEveryTenant("k", nil)
	_, _ = s.tenants()
	_, _, _ = s.mutateActivity("ns", "a", "r", nil)
	_ = s.hasPausedKey("ns", "a", "", "")
	if len(b.free) > 0 {
		t.Fatalf("calls without a limit: %v", b.free)
	}
	if opLimit >= defaultTiming.lock {
		t.Fatalf("an operation may take %s, longer than a lock is held for (%s)", opLimit, defaultTiming.lock)
	}
}

// Health follows the scheduler: a schedule that is due and does not fire is a fault, and
// a sweep that reads the schedules ends it.
func TestHealthFollowsTheScheduler(t *testing.T) {
	en := newEngine(newStore())
	if err := en.health(); err != nil {
		t.Fatalf("a new engine is late: %v", err)
	}
	en.due.Store(time.Now().Add(-2 * lateLimit).UnixNano())
	if en.health() == nil {
		t.Fatal("the scheduler is late and health says nothing")
	}
	en.sweepOnce()
	if err := en.health(); err != nil {
		t.Fatalf("after a sweep: %v", err)
	}
}
