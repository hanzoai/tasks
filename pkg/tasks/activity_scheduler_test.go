// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/tasks/internal/dbtest"
	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// TestActivityScheduler_IdleZeroQueriesAndLowAllocs verifies that idle workers
// parked in ClaimNextActivityWait issue ZERO continuous DB queries while idle,
// consume negligible CPU, and stay well within the <= 50 MB / 60s alloc budget.
func TestActivityScheduler_IdleZeroQueriesAndLowAllocs(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		db := open()
		st, err := newSharedStore(context.Background(), db)
		if err != nil {
			t.Fatalf("newSharedStore: %v", err)
		}
		t.Cleanup(func() { _ = st.close() })
		en := newEngine(st)
		t.Cleanup(en.actNotify.Close)
		regDefaultNS(t, en)

		// On Postgres, listener starts lazily on first ClaimNextActivityWait.
		if st.shared.Postgres() {
			if st.shared.ListenHealthy() {
				t.Fatalf("expected lazy Postgres LISTEN not started before wait")
			}
			en.ensureActivityListener()
			deadline := time.Now().Add(3 * time.Second)
			for !st.shared.ListenHealthy() && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !st.shared.ListenHealthy() {
				t.Fatalf("expected Postgres LISTEN connection to be healthy")
			}
		}

		// Seed 50 completed historical activities to confirm completed rows do
		// not trigger scans or wakeups while workers sit idle.
		for i := 0; i < 50; i++ {
			id := fmt.Sprintf("hist-%03d", i)
			a, err := en.StartActivity("default", id, "", TypeRef{Name: "noop"}, "gpu", nil, nil, "", "", "", "", "", "")
			if err != nil {
				t.Fatalf("start %s: %v", id, err)
			}
			if err := en.CompleteActivity("default", id, a.Execution.RunId, "done", "seed"); err != nil {
				t.Fatalf("complete %s: %v", id, err)
			}
		}

		qSeeded := st.shared.ActivityQueryCount()
		const numWorkers = 64
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		for i := 0; i < numWorkers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, _, _ = en.ClaimNextActivityWait(ctx, "default", "gpu", fmt.Sprintf("idle-w-%d", idx), 30*time.Second, 60*time.Second)
			}(i)
		}

		// Wait until all 64 workers are registered AND have completed their
		// single initial indexed probe (especially under -race + GOMAXPROCS=2).
		waitDeadline := time.Now().Add(15 * time.Second)
		for (en.actNotify.WaiterCount() < numWorkers || st.shared.ActivityQueryCount() < qSeeded+numWorkers) && time.Now().Before(waitDeadline) {
			time.Sleep(10 * time.Millisecond)
		}
		// Let any remaining in-flight startup probe finish.
		lastQ := st.shared.ActivityQueryCount()
		for i := 0; i < 20; i++ {
			time.Sleep(25 * time.Millisecond)
			curQ := st.shared.ActivityQueryCount()
			if curQ == lastQ {
				break
			}
			lastQ = curQ
		}

		runtime.GC()
		var mBefore, mAfter runtime.MemStats
		runtime.ReadMemStats(&mBefore)
		qBefore := st.shared.ActivityQueryCount()

		// Idle window: 1.5s with 64 idle workers parked.
		const idleWindow = 1500 * time.Millisecond
		time.Sleep(idleWindow)

		qAfter := st.shared.ActivityQueryCount()
		runtime.ReadMemStats(&mAfter)

		cancel()
		wg.Wait()

		if qDelta := qAfter - qBefore; qDelta != 0 {
			t.Fatalf("idle workers issued %d DB queries during %s idle window, want 0", qDelta, idleWindow)
		}
		if en.actNotify.WaiterCount() != 0 {
			t.Fatalf("waiter leak after cancel: count=%d want 0", en.actNotify.WaiterCount())
		}

		allocBytes := mAfter.TotalAlloc - mBefore.TotalAlloc
		allocPer60sMB := float64(allocBytes) * (60.0 / idleWindow.Seconds()) / (1024 * 1024)
		t.Logf("idle_workers=%d window=%s query_delta=%d alloc_bytes=%d extrapolated_60s=%.3fMB",
			numWorkers, idleWindow, qAfter-qBefore, allocBytes, allocPer60sMB)
		if allocPer60sMB > 50.0 {
			t.Fatalf("idle allocs extrapolated to %.2f MB/60s, exceeds 50 MB/60s budget", allocPer60sMB)
		}
	})
}

// TestActivityScheduler_NoLostTasksNoDoubleClaims verifies under -race across
// concurrent workers and replicas that every activity is claimed and completed
// exactly once with zero simultaneous valid claims.
func TestActivityScheduler_NoLostTasksNoDoubleClaims(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		a, b := podPair(t, open)
		t.Cleanup(a.en.actNotify.Close)
		t.Cleanup(b.en.actNotify.Close)

		const totalTasks = 120
		const numWorkers = 40

		var (
			mu         sync.Mutex
			inFlight   = make(map[string]int)
			completed  = make(map[string]int)
			doubleSeen atomic.Int64
			doneCount  atomic.Int64
		)

		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()

		// Start workers BEFORE enqueuing so event-driven wakeup + FOR UPDATE SKIP LOCKED
		// are both hammered concurrently.
		var wg sync.WaitGroup
		for i := 0; i < numWorkers; i++ {
			p := a
			if i%2 == 1 {
				p = b
			}
			wg.Add(1)
			go func(pod *pod, wid string) {
				defer wg.Done()
				for ctx.Err() == nil && doneCount.Load() < totalTasks {
					act, ok, err := pod.en.ClaimNextActivityWait(ctx, "default", "fleet", wid, 30*time.Second, 2*time.Second)
					if err != nil {
						t.Errorf("claim %s: %v", wid, err)
						return
					}
					if !ok {
						continue
					}
					key := act.Execution.WorkflowId + "/" + act.Execution.RunId
					mu.Lock()
					inFlight[key]++
					if inFlight[key] > 1 {
						doubleSeen.Add(1)
					}
					mu.Unlock()

					// Brief simulated work.
					time.Sleep(time.Millisecond)

					if err := pod.en.CompleteActivityFenced("default", act.Execution.WorkflowId, act.Execution.RunId, "ok", wid, act.LeaseEpoch, act.LeaseToken); err != nil {
						t.Errorf("complete %s by %s (epoch=%d): %v", key, wid, act.LeaseEpoch, err)
						return
					}

					mu.Lock()
					inFlight[key]--
					completed[key]++
					mu.Unlock()
					if doneCount.Add(1) >= totalTasks {
						cancel()
						return
					}
				}
			}(p, fmt.Sprintf("w-%02d", i))
		}

		// Enqueue tasks concurrently from both pods with mixed priorities.
		var enqWG sync.WaitGroup
		for i := 0; i < totalTasks; i++ {
			enqWG.Add(1)
			go func(idx int) {
				defer enqWG.Done()
				p := a
				if idx%2 == 1 {
					p = b
				}
				_, err := p.en.StartActivityWithOptions("default", StartActivityOptions{
					ActivityID:       fmt.Sprintf("task-%03d", idx),
					Type:             TypeRef{Name: "work"},
					TaskQueue:        "fleet",
					Priority:         idx % 5,
					HeartbeatTimeout: "30s",
				})
				if err != nil {
					t.Errorf("enqueue %d: %v", idx, err)
				}
			}(i)
		}
		enqWG.Wait()
		wg.Wait()

		if doubleSeen.Load() != 0 {
			t.Fatalf("simultaneous valid claims detected: %d", doubleSeen.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(completed) != totalTasks {
			t.Fatalf("completed %d tasks, want %d (lost %d)", len(completed), totalTasks, totalTasks-len(completed))
		}
		for k, n := range completed {
			if n != 1 {
				t.Fatalf("task %s completed %d times, want 1", k, n)
			}
		}
	})
}

// TestActivityScheduler_LeaseFencingRejectsStaleWorkers proves that lease epoch
// and lease token fencing rejects stale completions, heartbeats, fails, and
// releases after lease expiry or re-claim, both via engine API and HTTP 409.
func TestActivityScheduler_LeaseFencingRejectsStaleWorkers(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		st, err := newSharedStore(context.Background(), open())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.close() })
		en := newEngine(st)
		t.Cleanup(en.actNotify.Close)
		regDefaultNS(t, en)

		// 600ms lease so expiry tests stay fast yet resilient under nice -n19 -race.
		a, err := en.StartActivity("default", "fenced-1", "", TypeRef{Name: "compute"}, "gpu", nil, nil, "", "", "", "600ms", "", "")
		if err != nil {
			t.Fatal(err)
		}
		run := a.Execution.RunId

		// Worker A claims: epoch=1, non-empty token.
		claimA, ok, err := en.ClaimNextActivity("default", "gpu", "worker-a", 0)
		if err != nil || !ok {
			t.Fatalf("claimA: ok=%v err=%v", ok, err)
		}
		if claimA.LeaseEpoch != 1 || claimA.LeaseToken == "" {
			t.Fatalf("expected epoch=1 and non-empty token, got epoch=%d token=%q", claimA.LeaseEpoch, claimA.LeaseToken)
		}

		// Wait for worker A's lease to expire.
		time.Sleep(700 * time.Millisecond)

		// Even BEFORE worker B reclaims, worker A's expired fenced completion must be rejected!
		if err := en.CompleteActivityFenced("default", "fenced-1", run, "late-a", "worker-a", claimA.LeaseEpoch, claimA.LeaseToken); !errors.Is(err, ErrStaleLease) {
			t.Fatalf("expired fenced complete: err=%v want ErrStaleLease", err)
		}

		// Worker B reaps and claims: epoch=2, fresh token.
		claimB, ok, err := en.ClaimNextActivity("default", "gpu", "worker-b", 0)
		if err != nil || !ok {
			t.Fatalf("claimB: ok=%v err=%v", ok, err)
		}
		if claimB.LeaseEpoch != 2 || claimB.LeaseToken == "" || claimB.LeaseToken == claimA.LeaseToken {
			t.Fatalf("expected epoch=2 and distinct token, got epoch=%d token=%q", claimB.LeaseEpoch, claimB.LeaseToken)
		}
		if claimB.Attempt != 2 {
			t.Fatalf("attempt=%d want 2", claimB.Attempt)
		}

		// Worker A's stale operations MUST all be rejected with ErrStaleLease.
		if err := en.CompleteActivityFenced("default", "fenced-1", run, "stale", "worker-a", claimA.LeaseEpoch, claimA.LeaseToken); !errors.Is(err, ErrStaleLease) {
			t.Fatalf("stale CompleteActivityFenced: err=%v want ErrStaleLease", err)
		}
		if err := en.HeartbeatActivityFenced("default", "fenced-1", run, "hb", "worker-a", claimA.LeaseEpoch, claimA.LeaseToken); !errors.Is(err, ErrStaleLease) {
			t.Fatalf("stale HeartbeatActivityFenced: err=%v want ErrStaleLease", err)
		}
		if err := en.FailActivityFenced("default", "fenced-1", run, "boom", "worker-a", claimA.LeaseEpoch, claimA.LeaseToken); !errors.Is(err, ErrStaleLease) {
			t.Fatalf("stale FailActivityFenced: err=%v want ErrStaleLease", err)
		}
		if err := en.ReleaseActivityFenced("default", "fenced-1", run, "busy", "worker-a", 0, claimA.LeaseEpoch, claimA.LeaseToken); !errors.Is(err, ErrStaleLease) {
			t.Fatalf("stale ReleaseActivityFenced: err=%v want ErrStaleLease", err)
		}
		// Unfenced completion from mismatched identity is also rejected!
		if err := en.CompleteActivity("default", "fenced-1", run, "stale-unfenced", "worker-a"); !errors.Is(err, ErrStaleLease) {
			t.Fatalf("stale unfenced CompleteActivity: err=%v want ErrStaleLease", err)
		}
		// Wrong token with current epoch is also rejected!
		if err := en.CompleteActivityFenced("default", "fenced-1", run, "forged", "worker-b", claimB.LeaseEpoch, "wrong-token"); !errors.Is(err, ErrStaleLease) {
			t.Fatalf("wrong token complete: err=%v want ErrStaleLease", err)
		}

		// Worker B's valid fenced heartbeat & completion succeed.
		if err := en.HeartbeatActivityFenced("default", "fenced-1", run, "alive", "worker-b", claimB.LeaseEpoch, claimB.LeaseToken); err != nil {
			t.Fatalf("valid heartbeat: %v", err)
		}
		if err := en.CompleteActivityFenced("default", "fenced-1", run, "winner-b", "worker-b", claimB.LeaseEpoch, claimB.LeaseToken); err != nil {
			t.Fatalf("valid complete: %v", err)
		}
		got, ok, _ := en.DescribeActivity("default", "fenced-1", run)
		if !ok || got.Status != activityStateCompleted || got.Result != "winner-b" {
			t.Fatalf("final state=%+v, want COMPLETED with winner-b", got)
		}
	})
}

// TestActivityScheduler_ExactNextDueDeferredAndLeaseExpiry verifies that a
// waiting worker sleeps with zero intermediate DB polls until exact NotBefore
// or active LeaseExpiry matures, then immediately claims the activity.
func TestActivityScheduler_ExactNextDueDeferredAndLeaseExpiry(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		st, err := newSharedStore(context.Background(), open())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.close() })
		en := newEngine(st)
		t.Cleanup(en.actNotify.Close)
		regDefaultNS(t, en)

		// 1. Deferred NotBefore: schedule 300ms in the future.
		due := time.Now().UTC().Add(300 * time.Millisecond)
		if _, err := en.StartActivityWithOptions("default", StartActivityOptions{
			ActivityID: "delayed-1",
			Type:       TypeRef{Name: "later"},
			TaskQueue:  "q-due",
			NotBefore:  due,
		}); err != nil {
			t.Fatal(err)
		}

		qBefore := st.shared.ActivityQueryCount()
		t0 := time.Now()
		got, ok, err := en.ClaimNextActivityWait(context.Background(), "default", "q-due", "w1", 250*time.Millisecond, 3*time.Second)
		elapsed := time.Since(t0)
		qUsed := st.shared.ActivityQueryCount() - qBefore
		if err != nil || !ok || got.Execution.WorkflowId != "delayed-1" {
			t.Fatalf("deferred claim: ok=%v err=%v got=%+v", ok, err, got)
		}
		if elapsed < 250*time.Millisecond || elapsed > 1200*time.Millisecond {
			t.Fatalf("deferred claim elapsed=%s, want ~300ms", elapsed)
		}
		// Exact next-due: 1 initial probe (returns empty+NextDue) + 1 probe at due time (+ at most 1 jitter retry) = <= 3!
		if qUsed > 4 {
			t.Fatalf("deferred wait issued %d DB queries, want <= 4 (no tight polling loop)", qUsed)
		}

		// 2. Active lease expiry wakeup: w1 "crashes" without heartbeating its
		// 250ms lease; w2 waits in ClaimNextActivityWait and must wake at expiry.
		qBefore2 := st.shared.ActivityQueryCount()
		t1 := time.Now()
		reclaimed, ok, err := en.ClaimNextActivityWait(context.Background(), "default", "q-due", "w2", 30*time.Second, 3*time.Second)
		elapsed2 := time.Since(t1)
		qUsed2 := st.shared.ActivityQueryCount() - qBefore2
		if err != nil || !ok || reclaimed.Execution.WorkflowId != "delayed-1" || reclaimed.Attempt != 2 {
			t.Fatalf("lease-expiry reclaim: ok=%v err=%v got=%+v", ok, err, reclaimed)
		}
		if elapsed2 < 200*time.Millisecond || elapsed2 > 1200*time.Millisecond {
			t.Fatalf("lease-expiry reclaim elapsed=%s, want ~250ms", elapsed2)
		}
		if qUsed2 > 4 {
			t.Fatalf("lease-expiry wait issued %d DB queries, want <= 4", qUsed2)
		}
	})
}

// TestActivityScheduler_FairnessAndPriority verifies strict priority ordering
// combined with per-tenant fair scheduling so a noisy tenant flooding tasks
// never starves smaller tenants.
func TestActivityScheduler_FairnessAndPriority(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		st, err := newSharedStore(context.Background(), open())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.close() })
		en := newEngine(st)
		t.Cleanup(en.actNotify.Close)

		orgHeavy := Org("org-heavy")
		orgLight := Org("org-light")
		orgVIP := Org("org-vip")
		for _, p := range []Principal{orgHeavy, orgLight, orgVIP} {
			if err := en.As(p).RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
				t.Fatal(err)
			}
		}

		// org-heavy floods 30 normal-priority tasks.
		for i := 0; i < 30; i++ {
			if _, err := en.As(orgHeavy).StartActivityWithOptions("default", StartActivityOptions{
				ActivityID: fmt.Sprintf("heavy-%02d", i),
				Type:       TypeRef{Name: "job"},
				TaskQueue:  "shared-gpu",
				Priority:   0,
			}); err != nil {
				t.Fatal(err)
			}
		}
		// org-light submits 6 normal-priority tasks AFTER org-heavy.
		for i := 0; i < 6; i++ {
			if _, err := en.As(orgLight).StartActivityWithOptions("default", StartActivityOptions{
				ActivityID: fmt.Sprintf("light-%02d", i),
				Type:       TypeRef{Name: "job"},
				TaskQueue:  "shared-gpu",
				Priority:   0,
			}); err != nil {
				t.Fatal(err)
			}
		}
		// org-vip submits 3 high-priority tasks LAST.
		for i := 0; i < 3; i++ {
			if _, err := en.As(orgVIP).StartActivityWithOptions("default", StartActivityOptions{
				ActivityID: fmt.Sprintf("vip-%02d", i),
				Type:       TypeRef{Name: "job"},
				TaskQueue:  "shared-gpu",
				Priority:   10,
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Claim sequentially with 1 worker (completing each before claiming next)
		// to prove both priority preemption AND sequential round-robin fairness.
		var order []Principal
		for i := 0; i < 15; i++ {
			p, a, ok, err := en.ClaimNextActivityFair(context.Background(), "default", "shared-gpu", "fair-w1", 30*time.Second, 0)
			if err != nil || !ok {
				t.Fatalf("fair claim %d: ok=%v err=%v", i, ok, err)
			}
			order = append(order, p)
			if err := en.As(p).CompleteActivityFenced("default", a.Execution.WorkflowId, a.Execution.RunId, "ok", "fair-w1", a.LeaseEpoch, a.LeaseToken); err != nil {
				t.Fatalf("complete %d: %v", i, err)
			}
		}

		// First 3 claims MUST all be org-vip (priority=10).
		for i := 0; i < 3; i++ {
			if order[i] != orgVIP {
				t.Fatalf("claim %d = %s, want %s (priority=10 preemption)", i, order[i], orgVIP)
			}
		}
		// Remaining 12 claims (indices 3..14) MUST give org-light all 6 of its tasks
		// interleaved fairly with org-heavy (zero starvation behind 30 heavy tasks).
		lightCount := 0
		heavyCount := 0
		for _, p := range order[3:] {
			switch p {
			case orgLight:
				lightCount++
			case orgHeavy:
				heavyCount++
			}
		}
		if lightCount != 6 || heavyCount != 6 {
			t.Fatalf("fairness split after VIP: light=%d heavy=%d, want 6/6 (order=%v)", lightCount, heavyCount, order[3:])
		}
	})
}

// TestActivityScheduler_BackpressureAndCancellation verifies waiter cap
// backpressure (ErrTooManyWaiters / HTTP 429), wakeup forwarding on cancel,
// and activity cancellation preventing claims and rejecting completions.
func TestActivityScheduler_BackpressureAndCancellation(t *testing.T) {
	en, h := httpFixture(t)
	en.actNotify.SetMaxWaiters(3)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, _ = en.ClaimNextActivityWait(ctx, "default", "bp-q", fmt.Sprintf("w-%d", idx), 30*time.Second, 5*time.Second)
		}(i)
	}
	deadline := time.Now().Add(2 * time.Second)
	for en.actNotify.WaiterCount() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// 4th waiter hits backpressure immediately -> ErrTooManyWaiters & HTTP 429.
	if _, _, err := en.ClaimNextActivityWait(context.Background(), "default", "bp-q", "w-overflow", 30*time.Second, 5*time.Second); !errors.Is(err, ErrTooManyWaiters) {
		t.Fatalf("overflow waiter err=%v want ErrTooManyWaiters", err)
	}
	code, _ := httpDo(t, h, "POST", "/v1/tasks/namespaces/default/activities/claim", map[string]any{
		"taskQueue":   "bp-q",
		"identity":    "w-http-overflow",
		"waitSeconds": 5,
	})
	if code != http.StatusTooManyRequests {
		t.Fatalf("overflow HTTP status=%d want 429", code)
	}

	cancel()
	wg.Wait()
	if en.actNotify.WaiterCount() != 0 {
		t.Fatalf("waiters after cancel=%d want 0", en.actNotify.WaiterCount())
	}

	// Activity cancellation: canceled SCHEDULED task must never be claimed.
	a, err := en.StartActivity("default", "cancel-sched", "", TypeRef{Name: "noop"}, "c-q", nil, nil, "", "", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := en.CancelActivity("default", "cancel-sched", a.Execution.RunId, "aborted", "op"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := en.ClaimNextActivity("default", "c-q", "w1", 30*time.Second); err != nil || ok {
		t.Fatalf("claimed canceled activity: ok=%v err=%v", ok, err)
	}

	// Activity cancellation while STARTED rejects subsequent fenced completion.
	b, err := en.StartActivity("default", "cancel-run", "", TypeRef{Name: "noop"}, "c-q", nil, nil, "", "", "", "30s", "", "")
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := en.ClaimNextActivity("default", "c-q", "w1", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("claim cancel-run: ok=%v err=%v", ok, err)
	}
	if err := en.CancelActivity("default", "cancel-run", b.Execution.RunId, "stop", "op"); err != nil {
		t.Fatal(err)
	}
	if err := en.CompleteActivityFenced("default", "cancel-run", b.Execution.RunId, "late", "w1", claimed.LeaseEpoch, claimed.LeaseToken); err == nil {
		t.Fatal("expected completion of canceled activity to be rejected")
	}
}

// TestActivityScheduler_PostgresListenNotifyAndMissedRecovery verifies live
// cross-replica PostgreSQL LISTEN/NOTIFY wakeups, reconnect reconciliation,
// silent missed-NOTIFY recovery, and index usage (no full tasks_kv scans).
func TestActivityScheduler_PostgresListenNotifyAndMissedRecovery(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		a, b := podPair(t, open)
		t.Cleanup(a.en.actNotify.Close)
		t.Cleanup(b.en.actNotify.Close)

		if !a.en.store.shared.Postgres() {
			t.Skip("PostgreSQL-specific LISTEN/NOTIFY & EXPLAIN test")
		}

		// Pod B's single LISTEN connection, which starts with its first waiting worker.
		b.en.ensureActivityListener()
		dl := time.Now().Add(3 * time.Second)
		for !b.en.store.shared.ListenHealthy() && time.Now().Before(dl) {
			time.Sleep(10 * time.Millisecond)
		}
		if !b.en.store.shared.ListenHealthy() {
			t.Fatal("Pod B Postgres LISTEN connection did not become healthy")
		}

		// 1. Cross-replica Postgres LISTEN/NOTIFY wakeup (NO in-process Relay/Hear).
		type res struct {
			a   *StandaloneActivity
			ok  bool
			err error
			d   time.Duration
		}
		ch := make(chan res, 1)
		go func() {
			t0 := time.Now()
			act, ok, err := b.en.ClaimNextActivityWait(context.Background(), "default", "pg-q", "pod-b-w1", 30*time.Second, 5*time.Second)
			ch <- res{act, ok, err, time.Since(t0)}
		}()
		for b.en.actNotify.WaiterCount() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		tPush := time.Now()
		if _, err := a.en.StartActivity("default", "pg-notify-1", "", TypeRef{Name: "pg"}, "pg-q", nil, nil, "", "", "", "", "", ""); err != nil {
			t.Fatal(err)
		}
		got := <-ch
		wakeLatency := time.Since(tPush)
		if got.err != nil || !got.ok || got.a.Execution.WorkflowId != "pg-notify-1" {
			t.Fatalf("cross-replica LISTEN/NOTIFY claim failed: %+v", got)
		}
		if wakeLatency > 1500*time.Millisecond {
			t.Fatalf("cross-replica LISTEN/NOTIFY wake latency=%s, want <1500ms (vs 5s wait)", wakeLatency)
		}

		// 2. Missed-NOTIFY recovery via LISTEN reconnect.
		a.en.store.shared.SetDisableNotifyForTest(true)
		defer a.en.store.shared.SetDisableNotifyForTest(false)

		ch2 := make(chan res, 1)
		go func() {
			act, ok, err := b.en.ClaimNextActivityWait(context.Background(), "default", "pg-q", "pod-b-w2", 30*time.Second, 5*time.Second)
			ch2 <- res{act, ok, err, 0}
		}()
		for b.en.actNotify.WaiterCount() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		if _, err := a.en.StartActivity("default", "pg-missed-reconnect", "", TypeRef{Name: "pg"}, "pg-q", nil, nil, "", "", "", "", "", ""); err != nil {
			t.Fatal(err)
		}
		// Force LISTEN drop -> reconnect triggers Reconcile wakeup -> task claimed!
		b.en.store.shared.ForceReconnectListenerForTest()
		got2 := <-ch2
		if got2.err != nil || !got2.ok || got2.a.Execution.WorkflowId != "pg-missed-reconnect" {
			t.Fatalf("reconnect missed-NOTIFY recovery failed: %+v", got2)
		}

		// 3. Silent missed-NOTIFY recovery (no disconnect) at wait deadline.
		ch3 := make(chan res, 1)
		go func() {
			act, ok, err := b.en.ClaimNextActivityWait(context.Background(), "default", "pg-q", "pod-b-w3", 30*time.Second, 250*time.Millisecond)
			ch3 <- res{act, ok, err, 0}
		}()
		for b.en.actNotify.WaiterCount() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		if _, err := a.en.StartActivity("default", "pg-missed-deadline", "", TypeRef{Name: "pg"}, "pg-q", nil, nil, "", "", "", "", "", ""); err != nil {
			t.Fatal(err)
		}
		got3 := <-ch3
		if got3.err != nil || !got3.ok || got3.a.Execution.WorkflowId != "pg-missed-deadline" {
			t.Fatalf("silent missed-NOTIFY deadline recovery failed: %+v", got3)
		}

		// 4. Verify PostgreSQL uses the partial composite index on tasks_activity_queue
		// and NEVER performs a Seq Scan over tasks_kv even with 500 completed rows.
		a.en.store.shared.SetDisableNotifyForTest(false)
		for i := 0; i < 500; i++ {
			id := fmt.Sprintf("plan-hist-%03d", i)
			act, err := a.en.StartActivity("default", id, "", TypeRef{Name: "noop"}, "plan-q", nil, nil, "", "", "", "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := a.en.CompleteActivity("default", id, act.Execution.RunId, "ok", "seed"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.en.StartActivity("default", "plan-ready", "", TypeRef{Name: "noop"}, "plan-q", nil, nil, "", "", "", "", "", ""); err != nil {
			t.Fatal(err)
		}
		planDB := open()
		_, _ = planDB.Exec(`ANALYZE tasks_kv; ANALYZE tasks_activity_queue;`)
		// Step 1: claim query only touches tasks_activity_queue (never tasks_kv).
		rows, err := planDB.Query(`EXPLAIN
			SELECT activity_id, run_id, task_queue, lease_epoch
			FROM tasks_activity_queue
			WHERE principal = $1
			  AND namespace = $2
			  AND task_queue = $3
			  AND status = 'ACTIVITY_TASK_STATE_SCHEDULED'
			  AND run_at_ns <= $4
			ORDER BY priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC
			LIMIT 1
			FOR UPDATE SKIP LOCKED`, "", "default", "plan-q", time.Now().UTC().UnixNano()+int64(time.Minute))
		if err != nil {
			t.Fatalf("EXPLAIN claim: %v", err)
		}
		var planLines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			planLines = append(planLines, line)
		}
		_ = rows.Close()
		plan := strings.Join(planLines, "\n")
		t.Logf("PG claim EXPLAIN plan:\n%s", plan)
		if strings.Contains(plan, "tasks_kv") {
			t.Fatalf("claim query must not scan tasks_kv:\n%s", plan)
		}

		// Step 2: document fetch uses exact 3-column PK lookup on tasks_kv_pkey.
		rows2, err := planDB.Query(`EXPLAIN
			SELECT value FROM tasks_kv WHERE kind = 'act' AND principal = $1 AND key = $2`,
			"", "act/default/plan-ready/r1")
		if err != nil {
			t.Fatalf("EXPLAIN kv: %v", err)
		}
		var kvPlanLines []string
		for rows2.Next() {
			var line string
			if err := rows2.Scan(&line); err != nil {
				_ = rows2.Close()
				t.Fatal(err)
			}
			kvPlanLines = append(kvPlanLines, line)
		}
		_ = rows2.Close()
		kvPlan := strings.Join(kvPlanLines, "\n")
		t.Logf("PG kv PK EXPLAIN plan:\n%s", kvPlan)
		if !strings.Contains(kvPlan, "tasks_kv_pkey") || strings.Contains(kvPlan, "Seq Scan") {
			t.Fatalf("expected exact tasks_kv_pkey lookup:\n%s", kvPlan)
		}
	})
}

// TestActivityScheduler_BackfillAndBoundedPool verifies that OpenShared
// backfills pre-existing act/ rows from tasks_kv into tasks_activity_queue
// and enforces bounded shared DB pool defaults.
func TestActivityScheduler_BackfillAndBoundedPool(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		db := open()
		sh, err := storepkg.OpenSharedWithPool(context.Background(), db, storepkg.PoolConfig{MaxOpenConns: 12})
		if err != nil {
			t.Fatal(err)
		}
		if stats := sh.PoolStats(); stats.MaxOpenConnections != 12 {
			t.Fatalf("MaxOpenConnections=%d want 12", stats.MaxOpenConnections)
		}

		// Simulate legacy pre-migration state: insert an act/ row directly into
		// tasks_kv, clear tasks_activity_queue and backfill marker, then re-open.
		legacy := StandaloneActivity{
			Execution: ExecutionRef{WorkflowId: "legacy-job", RunId: "r1"},
			Type:      TypeRef{Name: "migrate"},
			TaskQueue: "legacy-q",
			Status:    activityStateScheduled,
			StartTime: nowRFC3339(),
			Attempt:   1,
		}
		raw, _ := json.Marshal(legacy)
		if err := sh.Put(context.Background(), Org("org-mig"), "ns/default", []byte(`{"namespaceInfo":{"name":"default","state":"NAMESPACE_STATE_REGISTERED"},"isActive":true}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('act', $1, 'act/default/legacy-job/r1', $2, $3)`,
			Org("org-mig").String(), raw, time.Now().UnixNano()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DELETE FROM tasks_activity_queue`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DELETE FROM tasks_meta WHERE key = 'activity_queue_backfilled'`); err != nil {
			t.Fatal(err)
		}
		_ = sh.Close()

		// Re-open Shared: backfill runs once and makes legacy-job immediately claimable.
		st, err := newSharedStore(context.Background(), db)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.close() })
		en := newEngine(st)
		t.Cleanup(en.actNotify.Close)

		claimed, ok, err := en.As(Org("org-mig")).ClaimNextActivity("default", "legacy-q", "w-mig", 30*time.Second)
		if err != nil || !ok || claimed.Execution.WorkflowId != "legacy-job" {
			t.Fatalf("backfilled claim failed: ok=%v err=%v claimed=%+v", ok, err, claimed)
		}
	})
}

// TestActivityScheduler_CrashRecoveryAndIdempotentReexecution verifies that
// when a worker crashes holding a lease, the global leader sweepLeases() reaps
// the org-scoped activity using the partial lease index, a peer worker
// re-executes it idempotently, and duplicate StartActivity calls converge.
func TestActivityScheduler_CrashRecoveryAndIdempotentReexecution(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		st, err := newSharedStore(context.Background(), open())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.close() })
		root := newEngine(st)
		t.Cleanup(root.actNotify.Close)

		org := Org("org-crash")
		oe := root.As(org)
		if err := oe.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
			t.Fatal(err)
		}

		// Idempotent start with requestID.
		a1, err := oe.StartActivity("default", "crash-job", "", TypeRef{Name: "render"}, "gpu", "payload", &RetryPolicy{MaximumAttempts: 3}, "", "", "", "600ms", "caller", "req-crash-1")
		if err != nil {
			t.Fatal(err)
		}
		a2, err := oe.StartActivity("default", "crash-job", "", TypeRef{Name: "render"}, "gpu", "payload", &RetryPolicy{MaximumAttempts: 3}, "", "", "", "600ms", "caller", "req-crash-1")
		if err != nil {
			t.Fatal(err)
		}
		if a1.Execution.RunId != a2.Execution.RunId {
			t.Fatalf("idempotent start produced two runs: %s vs %s", a1.Execution.RunId, a2.Execution.RunId)
		}

		// Worker 1 claims and "crashes".
		c1, ok, err := oe.ClaimNextActivity("default", "gpu", "crashed-worker", 0)
		if err != nil || !ok {
			t.Fatalf("claim 1: ok=%v err=%v", ok, err)
		}
		time.Sleep(700 * time.Millisecond)

		// Root leader's sweepLeases() reaps org-crash's expired lease globally!
		root.sweepLeases()

		// Confirm activity returned to SCHEDULED with Attempt=2.
		mid, ok, _ := oe.DescribeActivity("default", "crash-job", a1.Execution.RunId)
		if !ok || mid.Status != activityStateScheduled || mid.Attempt != 2 {
			t.Fatalf("after global sweepLeases: %+v, want SCHEDULED attempt=2", mid)
		}

		// Peer worker claims Attempt 2 and completes with fresh epoch.
		c2, ok, err := oe.ClaimNextActivity("default", "gpu", "peer-worker", 30*time.Second)
		if err != nil || !ok || c2.Attempt != 2 || c2.LeaseEpoch != c1.LeaseEpoch+1 {
			t.Fatalf("peer claim: ok=%v err=%v c2=%+v", ok, err, c2)
		}
		// Crashed worker wakes up late with stale epoch -> rejected!
		if err := oe.CompleteActivityFenced("default", "crash-job", a1.Execution.RunId, "stale", "crashed-worker", c1.LeaseEpoch, c1.LeaseToken); !errors.Is(err, ErrStaleLease) {
			t.Fatalf("crashed worker stale completion err=%v want ErrStaleLease", err)
		}
		// Peer completes cleanly.
		if err := oe.CompleteActivityFenced("default", "crash-job", a1.Execution.RunId, "recovered", "peer-worker", c2.LeaseEpoch, c2.LeaseToken); err != nil {
			t.Fatalf("peer complete: %v", err)
		}
		// Duplicate StartActivity after completion still converges onto the completed run.
		a3, err := oe.StartActivity("default", "crash-job", "", TypeRef{Name: "render"}, "gpu", "payload", &RetryPolicy{MaximumAttempts: 3}, "", "", "", "600ms", "caller", "req-crash-1")
		if err != nil {
			t.Fatal(err)
		}
		if a3.Execution.RunId != a1.Execution.RunId || a3.Status != activityStateCompleted {
			t.Fatalf("post-complete idempotent start: %+v, want COMPLETED run %s", a3, a1.Execution.RunId)
		}
	})
}

// ── Benchmarks: 1, 10, 100, 1000 concurrent workers (mixed tenants & priorities) ──

func BenchmarkActivityScheduler_Workers(b *testing.B) {
	for _, workers := range []int{1, 10, 100, 1000} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			benchmarkActivityWorkers(b, workers)
		})
	}
}

func openBenchSharedStore(b *testing.B) (*store, func()) {
	b.Helper()
	db, cleanup := dbtest.OpenBench(b)
	st, err := newSharedStore(context.Background(), db)
	if err != nil {
		cleanup()
		b.Fatalf("newSharedStore: %v", err)
	}
	return st, func() {
		_ = st.close()
		cleanup()
	}
}

func benchmarkActivityWorkers(b *testing.B, numWorkers int) {
	st, cleanup := openBenchSharedStore(b)
	en := newEngine(st)
	defer func() {
		en.actNotify.Close()
		cleanup()
	}()

	allTenants := []Principal{Org("tenant-a"), Org("tenant-b"), Org("tenant-c"), Org("tenant-d")}
	activeTenants := allTenants[:min(numWorkers, len(allTenants))]
	for _, p := range activeTenants {
		if err := en.As(p).RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
			b.Fatal(err)
		}
	}

	// Pre-seed completed historical noise (50 terminal rows per active tenant)
	// to prove claim cost is O(log active) and independent of historical table size.
	for ti, p := range activeTenants {
		oe := en.As(p)
		for i := 0; i < 50; i++ {
			id := fmt.Sprintf("hist-%d-%03d", ti, i)
			a, err := oe.StartActivity("default", id, "", TypeRef{Name: "noop"}, "bench-q", nil, nil, "", "", "", "", "", "")
			if err != nil {
				b.Fatal(err)
			}
			if err := oe.CompleteActivity("default", id, a.Execution.RunId, "ok", "seed"); err != nil {
				b.Fatal(err)
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var claimed atomic.Int64
	var produced atomic.Int64
	target := int64(b.N)

	// Start worker pool of size numWorkers using ClaimNextActivityWait and let
	// them park before starting the benchmark timer.
	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		tenant := activeTenants[w%len(activeTenants)]
		wid := fmt.Sprintf("bench-w-%d", w)
		wg.Add(1)
		go func(oe *engine, id string) {
			defer wg.Done()
			for ctx.Err() == nil {
				a, ok, err := oe.ClaimNextActivityWait(ctx, "default", "bench-q", id, 30*time.Second, 5*time.Second)
				if err != nil || !ok {
					if ctx.Err() != nil {
						return
					}
					continue
				}
				_ = oe.CompleteActivityFenced("default", a.Execution.WorkflowId, a.Execution.RunId, "ok", id, a.LeaseEpoch, a.LeaseToken)
				if claimed.Add(1) >= target {
					cancel()
					return
				}
			}
		}(en.As(tenant), wid)
	}

	parkDeadline := time.Now().Add(10 * time.Second)
	for en.actNotify.WaiterCount() < numWorkers && time.Now().Before(parkDeadline) {
		time.Sleep(2 * time.Millisecond)
	}

	b.ReportAllocs()
	b.ResetTimer()
	start := time.Now()

	// Producer goroutines feeding b.N mixed-tenant, mixed-priority activities.
	numProducers := min(numWorkers, 16)
	var prodWG sync.WaitGroup
	for p := 0; p < numProducers; p++ {
		prodWG.Add(1)
		go func() {
			defer prodWG.Done()
			for {
				idx := produced.Add(1) - 1
				if idx >= target {
					return
				}
				tenant := activeTenants[idx%int64(len(activeTenants))]
				_, err := en.As(tenant).StartActivityWithOptions("default", StartActivityOptions{
					ActivityID: fmt.Sprintf("b-%d", idx),
					Type:       TypeRef{Name: "bench"},
					TaskQueue:  "bench-q",
					Priority:   int(idx % 4),
				})
				if err != nil {
					return
				}
			}
		}()
	}

	prodWG.Wait()
	wg.Wait()
	elapsed := time.Since(start)
	b.StopTimer()
	cancel()

	if got := claimed.Load(); got < target {
		b.Fatalf("benchmark timed out: claimed %d / %d", got, target)
	}
	if elapsed > 0 {
		b.ReportMetric(float64(b.N)/elapsed.Seconds(), "tasks/sec")
	}
}
