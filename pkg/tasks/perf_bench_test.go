// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"fmt"
	"testing"
	"time"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

func BenchmarkActivityLifecycle_Shared(b *testing.B) {
	st, cleanup := openBenchSharedStore(b)
	en := newEngine(st)
	defer func() {
		en.actNotify.Close()
		cleanup()
	}()
	oe := en.As(Org("bench-org"))
	if err := oe.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := fmt.Sprintf("act-%d", i)
		a, err := oe.StartActivityWithOptions("default", StartActivityOptions{
			ActivityID:       id,
			Type:             TypeRef{Name: "gpu.run"},
			TaskQueue:        "gpu:gpu-node-1",
			Input:            map[string]any{"job": i},
			Priority:         10,
			HeartbeatTimeout: "30s",
		})
		if err != nil {
			b.Fatal(err)
		}
		claimed, ok, err := oe.ClaimNextActivity("default", "gpu:gpu-node-1", "gpu-node-1", 30*time.Second)
		if err != nil || !ok {
			b.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		if err := oe.HeartbeatActivityFenced("default", claimed.Execution.WorkflowId, claimed.Execution.RunId, "progress", "gpu-node-1", claimed.LeaseEpoch, claimed.LeaseToken); err != nil {
			b.Fatal(err)
		}
		if err := oe.CompleteActivityFenced("default", a.Execution.WorkflowId, a.Execution.RunId, "ok", "gpu-node-1", claimed.LeaseEpoch, claimed.LeaseToken); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkActivityLifecycle_Shard(b *testing.B) {
	mgr, err := storepkg.New(b.TempDir(), nil)
	if err != nil {
		b.Fatal(err)
	}
	st := newFileStore(mgr)
	en := newEngine(st)
	defer func() {
		en.actNotify.Close()
		_ = st.close()
	}()
	oe := en.As(Org("bench-org"))
	if err := oe.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := fmt.Sprintf("act-%d", i)
		a, err := oe.StartActivityWithOptions("default", StartActivityOptions{
			ActivityID:       id,
			Type:             TypeRef{Name: "gpu.run"},
			TaskQueue:        "gpu:gpu-node-1",
			Input:            map[string]any{"job": i},
			Priority:         10,
			HeartbeatTimeout: "30s",
		})
		if err != nil {
			b.Fatal(err)
		}
		claimed, ok, err := oe.ClaimNextActivity("default", "gpu:gpu-node-1", "gpu-node-1", 30*time.Second)
		if err != nil || !ok {
			b.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		if err := oe.HeartbeatActivityFenced("default", claimed.Execution.WorkflowId, claimed.Execution.RunId, "progress", "gpu-node-1", claimed.LeaseEpoch, claimed.LeaseToken); err != nil {
			b.Fatal(err)
		}
		if err := oe.CompleteActivityFenced("default", a.Execution.WorkflowId, a.Execution.RunId, "ok", "gpu-node-1", claimed.LeaseEpoch, claimed.LeaseToken); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkActivityNotifier_WakeAndChurn(b *testing.B) {
	for _, parked := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprintf("parked=%d", parked), func(b *testing.B) {
			n := newActivityNotifier(parked + 16)
			defer n.Close()
			waiters := make([]*activityWaiter, parked)
			for i := 0; i < parked; i++ {
				w, err := n.Register("org/_/_", "default", "bench-q")
				if err != nil {
					b.Fatal(err)
				}
				waiters[i] = w
			}
			wk := storepkg.ActivityWakeup{Principal: "org/_/_", Namespace: "default", TaskQueue: "bench-q", Count: 1}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				w, err := n.Register("org/_/_", "default", "bench-q")
				if err != nil {
					b.Fatal(err)
				}
				n.HandleWakeup(wk)
				n.Unregister(w)
				// Drain the woken parked waiter's signal so bucket stays wakeable.
				idx := i % parked
				select {
				case <-waiters[idx].ch:
				default:
				}
			}
		})
	}
}

func BenchmarkDispatcher_EnqueueAndResolve(b *testing.B) {
	d := newDispatcher()
	d.send = func(string, uint16, []byte) error { return nil }
	for i := 0; i < 8; i++ {
		peer := fmt.Sprintf("peer-%d", i)
		if _, err := d.Subscribe(peer, "default", "work-q", kindWorkflow); err != nil {
			b.Fatal(err)
		}
		if _, err := d.Subscribe(peer, "default", "work-q", kindActivity); err != nil {
			b.Fatal(err)
		}
	}
	p := Org("bench-org")
	input := []byte(`{"task":"render","frames":120}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tok := d.DispatchActivity(p, "default", "work-q", "wf-1", "run-1", i, 1, "run-1-act-0", "RenderActivity", input, 60000, 5000)
		if _, ok := d.ResolveActivityToken(tok); !ok {
			b.Fatal("token missing")
		}
	}
}

func BenchmarkDispatcher_PushQuery(b *testing.B) {
	d := newDispatcher()
	d.send = func(string, uint16, []byte) error { return nil }
	if _, err := d.Subscribe("peer-0", "default", "work-q", kindWorkflow); err != nil {
		b.Fatal(err)
	}
	// Pre-populate 1000 in-flight queries to measure steady-state map pressure.
	for i := 0; i < 1000; i++ {
		if _, _, err := d.PushQuery("default", "work-q", "wf-bg", "run-bg", "state", nil); err != nil {
			b.Fatal(err)
		}
	}
	args := []byte(`{"key":"status"}`)
	res := []byte(`{"ok":true}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tok, ch, err := d.PushQuery("default", "work-q", "wf-1", "run-1", "state", args)
		if err != nil {
			b.Fatal(err)
		}
		d.CompleteQuery(tok, res, "")
		<-ch
	}
}

func BenchmarkCronScheduleEval(b *testing.B) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	specs := []string{
		"*/5 * * * *",
		"0 */2 * * *",
		"30 4 * * 1-5",
		"0 0 1 * *",
		"*/15 * * * * *",
		"@hourly",
		"@daily",
	}
	schedules := make([]Schedule, 200)
	for i := range schedules {
		schedules[i] = Schedule{
			ScheduleId: fmt.Sprintf("sched-%03d", i),
			Namespace:  "default",
			Spec:       ScheduleSpec{CronString: []string{specs[i%len(specs)]}},
			Info:       ScheduleInfo{CreateTime: now.Add(-time.Hour).Format(time.RFC3339)},
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range schedules {
			if _, ok := nextScheduleFire(schedules[j], now); !ok {
				b.Fatal("expected valid schedule")
			}
		}
	}
}

func BenchmarkVisibilityQueryEval(b *testing.B) {
	rows := make([]WorkflowExecution, 500)
	statuses := []string{
		"WORKFLOW_EXECUTION_STATUS_RUNNING",
		"WORKFLOW_EXECUTION_STATUS_COMPLETED",
		"WORKFLOW_EXECUTION_STATUS_FAILED",
	}
	for i := range rows {
		rows[i] = WorkflowExecution{
			Execution: ExecutionRef{WorkflowId: fmt.Sprintf("wf-%04d", i), RunId: fmt.Sprintf("run-%04d", i)},
			Type:      TypeRef{Name: "OrderWorkflow"},
			Status:    statuses[i%len(statuses)],
			TaskQueue: "orders",
			StartTime: "2026-12-27T12:00:00Z",
		}
	}
	q := `WorkflowType = 'OrderWorkflow' AND ExecutionStatus IN ('Running', 'Failed') AND TaskQueue = 'orders'`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		expr, err := parseVisibilityQuery(q)
		if err != nil {
			b.Fatal(err)
		}
		matched := 0
		for j := range rows {
			if expr.eval(&rows[j]) {
				matched++
			}
		}
		if matched == 0 {
			b.Fatal("expected matches")
		}
	}
}

func BenchmarkEventBroker_PublishIdle(b *testing.B) {
	br := newBroker()
	ev := Event{Kind: "activity.started", Namespace: "default", WorkflowID: "act-1", RunID: "run-1"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		br.publish(ev)
	}
}

func BenchmarkEmptyClaimProbe_Shared(b *testing.B) {
	st, cleanup := openBenchSharedStore(b)
	en := newEngine(st)
	defer func() {
		en.actNotify.Close()
		cleanup()
	}()
	oe := en.As(Org("bench-org"))
	if err := oe.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, ok, _, err := oe.claimNextActivityOnce(ctx, "default", "gpu:gpu-node-1", "gpu-node-1", 30*time.Second)
		if err != nil || ok {
			b.Fatalf("empty claim: ok=%v err=%v", ok, err)
		}
	}
}
