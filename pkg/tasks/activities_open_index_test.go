// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenActivityIndex_BackfillSkipsTerminal(t *testing.T) {
	en, ns := engineFixture(t)
	now := time.Now().UTC().Format(time.RFC3339)

	// Seed 200 terminal act/ rows and 2 open rows without actidx/<ns> to
	// simulate upgrading a shard with historical terminal activities.
	statuses := []string{activityStateFailed, activityStateCompleted, activityStateCanceled}
	for i := range 200 {
		id := fmt.Sprintf("term-%03d", i)
		run := "r1"
		a := StandaloneActivity{
			Execution: ExecutionRef{WorkflowId: id, RunId: run},
			Type:      TypeRef{Name: "Echo"},
			TaskQueue: "gpu",
			Status:    statuses[i%len(statuses)],
			StartTime: now,
		}
		if err := en.store.put(actKey(ns, id, run), a); err != nil {
			t.Fatalf("seed terminal %s: %v", id, err)
		}
	}
	if err := en.store.put(actKey(ns, "open-started", "r1"), StandaloneActivity{
		Execution:   ExecutionRef{WorkflowId: "open-started", RunId: "r1"},
		Type:        TypeRef{Name: "Echo"},
		TaskQueue:   "gpu",
		Status:      activityStateStarted,
		StartTime:   now,
		LeaseExpiry: time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("seed open-started: %v", err)
	}
	if err := en.store.put(actKey(ns, "open-sched", "r1"), StandaloneActivity{
		Execution: ExecutionRef{WorkflowId: "open-sched", RunId: "r1"},
		Type:      TypeRef{Name: "Echo"},
		TaskQueue: "gpu",
		Status:    activityStateScheduled,
		StartTime: now,
	}); err != nil {
		t.Fatalf("seed open-sched: %v", err)
	}

	got, ok, err := en.ClaimNextActivity(ns, "gpu", "worker-1", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("ClaimNextActivity: ok=%v err=%v", ok, err)
	}
	if got.Execution.WorkflowId != "open-sched" {
		t.Fatalf("claimed %q, want open-sched", got.Execution.WorkflowId)
	}

	var built string
	if idxOK, err := en.store.get(actOpenIndexKey(ns), &built); err != nil || !idxOK || built == "" {
		t.Fatalf("actidx/%s not persisted: ok=%v err=%v", ns, idxOK, err)
	}

	openRows, err := listInto[openActivityEntry](en.store, actOpenPrefix(ns))
	if err != nil {
		t.Fatalf("list actopen: %v", err)
	}
	if len(openRows) != 2 {
		t.Fatalf("actopen count=%d, want 2 (terminal rows must be skipped)", len(openRows))
	}

	if err := en.CompleteActivity(ns, "open-sched", "r1", "done", "worker-1"); err != nil {
		t.Fatalf("CompleteActivity: %v", err)
	}
	openRows, err = listInto[openActivityEntry](en.store, actOpenPrefix(ns))
	if err != nil {
		t.Fatalf("list actopen after complete: %v", err)
	}
	if len(openRows) != 1 || openRows[0].Execution.WorkflowId != "open-started" {
		t.Fatalf("unexpected remaining actopen entries after complete: %+v", openRows)
	}
}

func TestOpenActivityIndex_LifecycleAndDeferredWake(t *testing.T) {
	en, ns := engineFixture(t)
	retry := &RetryPolicy{
		InitialInterval:    "30ms",
		BackoffCoefficient: 1.0,
		MaximumAttempts:    3,
	}
	a, err := en.StartActivity(ns, "life-1", "", TypeRef{Name: "Run"}, "q", nil, retry, "", "", "", "", "caller", "")
	if err != nil {
		t.Fatalf("StartActivity: %v", err)
	}
	run := a.Execution.RunId

	// Claim and release with short deferral, then verify ClaimNextActivityWait wakes on NotBefore.
	claimed, ok, err := en.ClaimNextActivity(ns, "q", "w1", 2*time.Second)
	if err != nil || !ok || claimed.Status != activityStateStarted {
		t.Fatalf("first claim: ok=%v err=%v", ok, err)
	}
	if err := en.HeartbeatActivity(ns, "life-1", run, "hb"); err != nil {
		t.Fatalf("HeartbeatActivity: %v", err)
	}
	if err := en.ReleaseActivity(ns, "life-1", run, "busy", "w1", 40*time.Millisecond); err != nil {
		t.Fatalf("ReleaseActivity: %v", err)
	}
	reclaimed, ok, err := en.ClaimNextActivityWait(context.Background(), ns, "q", "w2", 2*time.Second, time.Second)
	if err != nil || !ok || reclaimed.Identity != "w2" {
		t.Fatalf("ClaimNextActivityWait after Release: ok=%v err=%v got=%+v", ok, err, reclaimed)
	}

	// Retryable failure defers via NotBefore, then wakes ClaimNextActivityWait.
	if err := en.FailActivity(ns, "life-1", run, "transient", "w2"); err != nil {
		t.Fatalf("FailActivity retryable: %v", err)
	}
	retried, ok, err := en.ClaimNextActivityWait(context.Background(), ns, "q", "w3", 2*time.Second, time.Second)
	if err != nil || !ok || retried.Attempt != 2 {
		t.Fatalf("ClaimNextActivityWait after Fail retry: ok=%v err=%v got=%+v", ok, err, retried)
	}

	// Simulate expired lease so reapExpiredLeases transitions attempt 2 -> 3.
	cur, ok, err := en.DescribeActivity(ns, "life-1", run)
	if err != nil || !ok {
		t.Fatalf("DescribeActivity: ok=%v err=%v", ok, err)
	}
	cur.LeaseExpiry = time.Now().UTC().Add(-time.Second).Format(time.RFC3339)
	if err := en.store.put(actKey(ns, "life-1", run), *cur); err != nil {
		t.Fatalf("backdate act lease: %v", err)
	}
	if err := en.putOpenActivity(ns, cur); err != nil {
		t.Fatalf("backdate open lease: %v", err)
	}
	finalClaim, ok, err := en.ClaimNextActivity(ns, "q", "w4", 5*time.Second)
	if err != nil || !ok || finalClaim.Attempt != 3 {
		t.Fatalf("ClaimNextActivity after lease expiry: ok=%v err=%v got=%+v", ok, err, finalClaim)
	}

	if err := en.CompleteActivity(ns, "life-1", run, "ok", "w4"); err != nil {
		t.Fatalf("CompleteActivity: %v", err)
	}
	openRows, err := listInto[openActivityEntry](en.store, actOpenPrefix(ns))
	if err != nil {
		t.Fatalf("list actopen: %v", err)
	}
	if len(openRows) != 0 {
		t.Fatalf("expected 0 actopen rows after completion, got %+v", openRows)
	}
}

func TestOpenActivityIndex_SelfHealsStaleEntry(t *testing.T) {
	en, ns := engineFixture(t)
	now := time.Now().UTC().Format(time.RFC3339)

	// Mark index ready and seed stale entries (terminal act/ + missing act/).
	if err := en.store.put(actOpenIndexKey(ns), now); err != nil {
		t.Fatalf("seed actidx: %v", err)
	}
	if err := en.store.put(actKey(ns, "done-1", "r1"), StandaloneActivity{
		Execution: ExecutionRef{WorkflowId: "done-1", RunId: "r1"},
		Type:      TypeRef{Name: "Echo"},
		TaskQueue: "q",
		Status:    activityStateCompleted,
		StartTime: now,
	}); err != nil {
		t.Fatalf("seed done act: %v", err)
	}
	for _, id := range []string{"done-1", "ghost-1"} {
		if err := en.store.put(actOpenKey(ns, id, "r1"), openActivityEntry{
			Execution: ExecutionRef{WorkflowId: id, RunId: "r1"},
			TaskQueue: "q",
			Status:    activityStateScheduled,
			StartTime: now,
		}); err != nil {
			t.Fatalf("seed stale actopen %s: %v", id, err)
		}
	}

	if got, ok, err := en.ClaimNextActivity(ns, "q", "w1", 10*time.Second); err != nil || ok || got != nil {
		t.Fatalf("ClaimNextActivity: got=%+v ok=%v err=%v, want (nil,false,nil)", got, ok, err)
	}
	openRows, err := listInto[openActivityEntry](en.store, actOpenPrefix(ns))
	if err != nil {
		t.Fatalf("list actopen: %v", err)
	}
	if len(openRows) != 0 {
		t.Fatalf("expected stale actopen rows pruned, got %+v", openRows)
	}
}

func TestWaitActivity_EventDriven(t *testing.T) {
	en, ns := engineFixture(t)
	a, err := en.StartActivity(ns, "wait-1", "", TypeRef{Name: "Run"}, "q", nil, nil, "", "", "", "", "caller", "")
	if err != nil {
		t.Fatalf("StartActivity: %v", err)
	}
	run := a.Execution.RunId

	type res struct {
		a   *StandaloneActivity
		err error
	}
	done := make(chan res, 1)
	go func() {
		out, werr := en.WaitActivity(context.Background(), ns, "wait-1", run)
		done <- res{out, werr}
	}()

	time.Sleep(25 * time.Millisecond)
	if err := en.CompleteActivity(ns, "wait-1", run, map[string]any{"ok": true}, "w1"); err != nil {
		t.Fatalf("CompleteActivity: %v", err)
	}

	select {
	case r := <-done:
		if r.err != nil || r.a == nil || r.a.Status != activityStateCompleted {
			t.Fatalf("WaitActivity returned a=%+v err=%v", r.a, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitActivity timed out waiting for completion event")
	}

	// Context cancellation path must return immediately without hanging.
	_, err = en.StartActivity(ns, "wait-2", "", TypeRef{Name: "Run"}, "q", nil, nil, "", "", "", "", "caller", "")
	if err != nil {
		t.Fatalf("StartActivity wait-2: %v", err)
	}
	cctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := en.WaitActivity(cctx, ns, "wait-2", a.Execution.RunId); err == nil {
		// wait-2 has a different runID so WaitActivity immediately hits not found; test active activity below.
	}
	a2, _, _ := en.ListActivities(ns, "", 10)
	var run2 string
	for _, item := range a2 {
		if item.Execution.WorkflowId == "wait-2" {
			run2 = item.Execution.RunId
		}
	}
	cctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if _, err := en.WaitActivity(cctx2, ns, "wait-2", run2); err != context.DeadlineExceeded {
		t.Fatalf("WaitActivity canceled err=%v, want DeadlineExceeded", err)
	}
}

func TestClaim_ConcurrentWorkersNoDuplicates(t *testing.T) {
	en, ns := engineFixture(t)
	const (
		totalTasks = 50
		workers    = 100
	)
	for i := range totalTasks {
		id := fmt.Sprintf("conc-%03d", i)
		if _, err := en.StartActivity(ns, id, "", TypeRef{Name: "Work"}, "q", nil, nil, "", "", "", "30s", "", ""); err != nil {
			t.Fatalf("StartActivity %s: %v", id, err)
		}
	}

	var mu sync.Mutex
	claimed := make(map[string]int, totalTasks)
	var claimCount atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(workerID int) {
			defer wg.Done()
			id := fmt.Sprintf("worker-%d", workerID)
			for {
				a, ok, err := en.ClaimNextActivity(ns, "q", id, 30*time.Second)
				if err != nil {
					t.Errorf("worker %s error: %v", id, err)
					return
				}
				if !ok {
					return
				}
				mu.Lock()
				claimed[a.Execution.WorkflowId]++
				mu.Unlock()
				claimCount.Add(1)
				if err := en.CompleteActivity(ns, a.Execution.WorkflowId, a.Execution.RunId, "ok", id); err != nil {
					t.Errorf("complete %s: %v", a.Execution.WorkflowId, err)
				}
			}
		}(w)
	}
	wg.Wait()

	if got := int(claimCount.Load()); got != totalTasks {
		t.Fatalf("claimed %d activities across %d workers, want %d", got, workers, totalTasks)
	}
	for k, c := range claimed {
		if c != 1 {
			t.Fatalf("activity %s claimed %d times, want 1", k, c)
		}
	}
	openRows, err := listInto[openActivityEntry](en.store, actOpenPrefix(ns))
	if err != nil {
		t.Fatalf("list actopen: %v", err)
	}
	if len(openRows) != 0 {
		t.Fatalf("expected 0 actopen rows after concurrent completion, got %d", len(openRows))
	}
}
