// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/tasks/internal/dbtest"
)

// Two engines on one database are two replicas of ONE engine. Each test here holds
// two of them, each with a handle (a pool) of its own on the same SQLite file, as two
// pods each have a pool onto one hanzo-sql, and asks what an engine that was alone
// would have got by being the only one.

// pod is one replica: its engine, and the worker it has connected, whose deliveries
// are captured.
type pod struct {
	en  *engine
	cap *captureSend
	m   *replica
}

func openShared(t *testing.T, open dbtest.Open) *store {
	t.Helper()
	st, err := newSharedStore(context.Background(), open())
	if err != nil {
		t.Fatalf("shared store: %v", err)
	}
	return st
}

func newPod(t *testing.T, open dbtest.Open, name string) *pod {
	t.Helper()
	p := newPodWithoutWorker(t, open, name)
	p.subscribe(t, name)
	return p
}

// newPodWithoutWorker is a replica whose app has not started its worker yet.
func newPodWithoutWorker(t *testing.T, open dbtest.Open, name string) *pod {
	t.Helper()
	st := openShared(t, open)
	en := newEngine(st)
	m, err := joinCluster(context.Background(), st.shared, name, slog.Default(), defaultTiming)
	if err != nil {
		t.Fatalf("join %s: %v", name, err)
	}
	t.Cleanup(m.halt)
	en.cl = m
	cap := &captureSend{}
	en.disp.send = cap.fn
	return &pod{en: en, cap: cap, m: m}
}

// subscribe is the worker coming up on p: it takes workflow tasks and activities on
// the queue "tq".
func (p *pod) subscribe(t *testing.T, name string) {
	t.Helper()
	for peer, kind := range map[string]taskKind{name + "-wf": kindWorkflow, name + "-act": kindActivity} {
		if _, err := p.en.disp.Subscribe(peer, "default", "tq", kind); err != nil {
			t.Fatalf("subscribe %s: %v", peer, err)
		}
	}
}

func podPair(t *testing.T, open dbtest.Open) (*pod, *pod) {
	t.Helper()
	a, b := newPod(t, open, "a"), newPod(t, open, "b")
	regDefaultNS(t, a.en)
	return a, b
}

// die ends p the way a killed process ends: nothing it owed is answered, and its
// membership is over.
func (p *pod) die(t *testing.T) {
	t.Helper()
	p.m.halt()
	if err := p.m.sh.Expire(context.Background(), memberPrefix+p.m.id, p.m.id); err != nil {
		t.Fatal(err)
	}
}

func deliveries(ps ...*pod) (wf, act int) {
	for _, p := range ps {
		wf += countDeliveries(p.cap, OpcodeDeliverWorkflowTask)
		act += countDeliveries(p.cap, OpcodeDeliverActivityTask)
	}
	return
}

// The same schedule's tick, swept by two replicas at once, is one run.
func TestShared_ScheduleFiresOnce(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkScheduleFiresOnce(t, open)
	})
}

func checkScheduleFiresOnce(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	const schedules = 12
	for i := 0; i < schedules; i++ {
		id := fmt.Sprintf("nightly-%d", i)
		if err := a.en.CreateSchedule(Schedule{
			ScheduleId: id, Namespace: "default",
			Spec:   ScheduleSpec{CronString: []string{"@every 1h"}},
			Action: ScheduleAction{WorkflowType: TypeRef{Name: "Backup"}, TaskQueue: "tq"},
		}); err != nil {
			t.Fatal(err)
		}
		// Due: it was last anchored two hours ago.
		if err := a.en.editSchedule("default", id, func(s *Schedule) {
			s.Info.UpdateTime = time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
		}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for _, p := range []*pod{a, b, b, a} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.en.sweepSchedules(); err != nil {
				t.Errorf("sweep: %v", err)
			}
		}()
	}
	wg.Wait()

	runs, err := a.en.ListWorkflows("default")
	if err != nil {
		t.Fatal(err)
	}
	perSchedule := map[string]int{}
	for _, r := range runs {
		id, _ := r.SearchAttrs[searchAttrScheduleID].(string)
		perSchedule[id]++
	}
	for i := 0; i < schedules; i++ {
		id := fmt.Sprintf("nightly-%d", i)
		if perSchedule[id] != 1 {
			t.Errorf("schedule %s fired %d times for one tick across two replicas, want 1", id, perSchedule[id])
		}
		s, _, _ := b.en.DescribeSchedule("default", id)
		if s.Info.ActionCount != 1 {
			t.Errorf("schedule %s counts %d actions, want 1", id, s.Info.ActionCount)
		}
	}
	if wf, _ := deliveries(a, b); wf != schedules {
		t.Errorf("workflow tasks handed out = %d, want one per run (%d)", wf, schedules)
	}
}

// One replica sweeps among several: the leadership is held by one at a time, and
// goes to another when its holder stops asking.
func TestShared_OneReplicaLeadsTheSweep(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkOneReplicaLeadsTheSweep(t, open)
	})
}

func checkOneReplicaLeadsTheSweep(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	a.m.t.lead, b.m.t.lead = time.Second, time.Second
	if !a.en.cl.lead("sweep") {
		t.Fatal("the first to ask leads")
	}
	if b.en.cl.lead("sweep") {
		t.Fatal("two replicas lead one sweep")
	}
	if !a.en.cl.lead("sweep") {
		t.Fatal("the leader keeps it by asking")
	}
	time.Sleep(2200 * time.Millisecond)
	if !b.en.cl.lead("sweep") {
		t.Fatal("the leader stopped asking: another takes the sweep")
	}
	if a.en.cl.lead("sweep") {
		t.Fatal("the old leader asks and finds it taken")
	}
}

// A run's lock is held across replicas: two critical sections on one key never
// overlap, whichever replica enters.
func TestShared_RunLockExcludesAcrossReplicas(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkRunLockExcludesAcrossReplicas(t, open)
	})
}

func checkRunLockExcludesAcrossReplicas(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	var inside, overlaps, entered atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		en := []*engine{a.en, b.en}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := en.lockRun("default", "wf", "run")
			if inside.Add(1) > 1 {
				overlaps.Add(1)
			}
			entered.Add(1)
			time.Sleep(2 * time.Millisecond)
			inside.Add(-1)
			unlock()
		}()
	}
	wg.Wait()
	if entered.Load() != 24 || overlaps.Load() != 0 {
		t.Fatalf("entered %d, overlapped %d: two replicas held one run", entered.Load(), overlaps.Load())
	}
}

// A lock whose holder died does not hold for ever.
func TestShared_LockOfADeadReplicaExpires(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkLockOfADeadReplicaExpires(t, open)
	})
}

func checkLockOfADeadReplicaExpires(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	a.m.t.lock, b.m.t.lock = time.Second, time.Second
	_ = a.en.lockRun("default", "wf", "run") // never released: its holder is gone
	a.die(t)
	got := make(chan struct{})
	go func() {
		defer close(got)
		b.en.lockRun("default", "wf", "run")()
	}()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the lock of a dead replica still holds")
	}
}

// Two replicas that start the same (workflowId, requestId) at once get one run.
func TestShared_StartIsIdempotentAcrossReplicas(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkStartIsIdempotentAcrossReplicas(t, open)
	})
}

func checkStartIsIdempotentAcrossReplicas(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	for i := 0; i < 10; i++ {
		id, req := fmt.Sprintf("wf-%d", i), fmt.Sprintf("req-%d", i)
		var wg sync.WaitGroup
		runs := make([]string, 4)
		for j, p := range []*pod{a, b, a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				wf, err := p.en.StartWorkflowWithRequestID("default", id, "", TypeRef{Name: "W"}, "tq", nil, req)
				if err != nil {
					t.Errorf("start: %v", err)
					return
				}
				runs[j] = wf.Execution.RunId
			}()
		}
		wg.Wait()
		for _, r := range runs {
			if r != runs[0] {
				t.Fatalf("%s: replicas started different runs for one request: %v", id, runs)
			}
		}
	}
	if wf, _ := deliveries(a, b); wf != 10 {
		t.Fatalf("workflow tasks handed out = %d, want 10", wf)
	}
}

// startWithActivity starts a run on p and schedules activity seq 0 for it.
func startWithActivity(t *testing.T, p *pod, id string) string {
	t.Helper()
	wf, err := p.en.StartWorkflow("default", id, "", TypeRef{Name: "W"}, "tq", []any{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	run := wf.Execution.RunId
	unlock := p.en.lockRun("default", id, run)
	defer unlock()
	if err := p.en.applyScheduleActivity("default", id, run, 0, "Act", []byte(`[]`), "tq", 0, 0, nil); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	return run
}

// Work in flight on a live replica is left to it, whoever looks; and when it dies,
// exactly one replica takes it up, once, however many look at once.
func TestShared_ActivityIsDispatchedOnce(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkActivityIsDispatchedOnce(t, open)
	})
}

func checkActivityIsDispatchedOnce(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	run := startWithActivity(t, a, "wf-1")
	if _, act := deliveries(a, b); act != 1 {
		t.Fatalf("the activity was handed out %d times, want 1", act)
	}

	// Both replicas look at the run while its owner is alive, at the same time.
	var wg sync.WaitGroup
	for _, p := range []*pod{a, b, a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.en.Recover(); err != nil {
				t.Errorf("recover: %v", err)
			}
		}()
	}
	wg.Wait()
	if wf, act := deliveries(b); wf != 0 || act != 0 {
		t.Fatalf("b took up work a is alive to answer: %d workflow tasks, %d activities", wf, act)
	}
	if _, act := deliveries(a); act != 1 {
		t.Fatalf("a was handed its own activity again: %d", act)
	}

	// a dies mid-activity. b looks, from three goroutines at once.
	a.die(t)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.en.Recover(); err != nil {
				t.Errorf("recover: %v", err)
			}
		}()
	}
	wg.Wait()
	if _, act := deliveries(b); act != 1 {
		t.Fatalf("b handed the dead replica's activity out %d times, want exactly 1", act)
	}
	rec, _, _ := b.en.getWorkflowActivity("default", "wf-1", run, 0)
	if rec.Owner != b.m.id || rec.Epoch != 2 {
		t.Fatalf("activity is owned by %q at epoch %d, want b at epoch 2", rec.Owner, rec.Epoch)
	}

	// a, which was not dead after all, answers the hand-out it had: refused, and the
	// activity is no further on. A failure of it must not count as an attempt.
	failure := rbacDenied(t)
	if err := b.en.completeWorkflowActivity("default", "wf-1", run, 0, 1, nil, failure); err != nil {
		t.Fatal(err)
	}
	if err := b.en.completeWorkflowActivity("default", "wf-1", run, 0, 1, []byte(`"stale"`), nil); err != nil {
		t.Fatal(err)
	}
	rec, _, _ = b.en.getWorkflowActivity("default", "wf-1", run, 0)
	if rec.isTerminal() || rec.Attempt != 1 {
		t.Fatalf("a stale answer moved the activity: %+v", rec)
	}
	if got := countEventType(t, b.en, "wf-1", run, evtActivityCompleted); got != 0 {
		t.Fatalf("a stale answer completed the activity: %d", got)
	}

	// b's own answer stands, and the run advances once.
	if err := b.en.completeWorkflowActivity("default", "wf-1", run, 0, 2, []byte(`"done"`), nil); err != nil {
		t.Fatal(err)
	}
	if got := countEventType(t, b.en, "wf-1", run, evtActivityCompleted); got != 1 {
		t.Fatalf("ACTIVITY_TASK_COMPLETED events = %d, want 1", got)
	}
}

// A decision handed out again supersedes the one before it; the answer of the earlier
// one, from a replica that was declared dead and was not, is not applied.
func TestShared_DecisionsAreFencedByEpoch(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkDecisionsAreFencedByEpoch(t, open)
	})
}

func stale(t *testing.T, en *engine, run string, epoch int64) bool {
	t.Helper()
	s, err := en.superseded("default", "wf-1", run, epoch)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func checkDecisionsAreFencedByEpoch(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	wf, err := a.en.StartWorkflow("default", "wf-1", "", TypeRef{Name: "W"}, "tq", nil)
	if err != nil {
		t.Fatal(err)
	}
	run := wf.Execution.RunId
	claim, _, _ := a.en.getTask("default", "wf-1", run)
	if claim.Owner != a.m.id || claim.Epoch != 1 || stale(t, a.en, run, 1) {
		t.Fatalf("a holds epoch 1: %+v", claim)
	}

	a.die(t)
	if err := b.en.Recover(); err != nil {
		t.Fatal(err)
	}
	claim, _, _ = b.en.getTask("default", "wf-1", run)
	if claim.Owner != b.m.id || claim.Epoch != 2 {
		t.Fatalf("b took the decision at epoch 2: %+v", claim)
	}
	if !stale(t, b.en, run, 1) || stale(t, b.en, run, 2) {
		t.Fatal("epoch 1 is superseded and epoch 2 is not")
	}
	if wf, _ := deliveries(b); wf != 1 {
		t.Fatalf("b handed out %d decisions for the run, want 1", wf)
	}

	// A second pass over a run b holds takes nothing more.
	if err := b.en.Recover(); err != nil {
		t.Fatal(err)
	}
	if wf, _ := deliveries(b); wf != 1 {
		t.Fatalf("a second look handed the decision out again: %d", wf)
	}
}

// Runs of an org are taken up too, not only the root tenant's, and so are rows that
// carry no owner at all: what was moved here from files.
func TestShared_RecoverTakesUpEveryTenantsRuns(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkRecoverTakesUpEveryTenantsRuns(t, open)
	})
}

func checkRecoverTakesUpEveryTenantsRuns(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	acme := a.en.As(Org("acme"))
	if err := acme.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
		t.Fatal(err)
	}
	wf, err := acme.StartWorkflow("default", "wf-org", "", TypeRef{Name: "W"}, "tq", nil)
	if err != nil {
		t.Fatal(err)
	}
	// What a file leaves: no claim on the decision.
	if err := acme.store.del(taskKey("default", "wf-org", wf.Execution.RunId)); err != nil {
		t.Fatal(err)
	}
	before, _ := deliveries(b)
	if err := b.en.Recover(); err != nil {
		t.Fatal(err)
	}
	if after, _ := deliveries(b); after != before+1 {
		t.Fatalf("an org's run with no owner was handed out %d times, want 1", after-before)
	}
}

// A cancel that nobody answers is acked by whichever replica sweeps, not only by the
// one that took the cancel.
func TestShared_CancelIsSweptByAnyReplica(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkCancelIsSweptByAnyReplica(t, open)
	})
}

func checkCancelIsSweptByAnyReplica(t *testing.T, open dbtest.Open) {
	defer func(d time.Duration) { cancelTimeout = d }(cancelTimeout)
	a, b := podPair(t, open)
	wf, err := a.en.StartWorkflow("default", "wf-1", "", TypeRef{Name: "W"}, "tq", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.en.CancelWorkflow("default", "wf-1", wf.Execution.RunId)
	if err != nil || got.Status != "WORKFLOW_EXECUTION_STATUS_CANCELING" {
		t.Fatalf("cancel with a worker subscribed waits for it: %v %v", got, err)
	}
	cancelTimeout = 0
	time.Sleep(1100 * time.Millisecond) // the mark is in whole seconds
	if err := b.en.sweepCanceling(); err != nil {
		t.Fatal(err)
	}
	done, _, _ := a.en.DescribeWorkflow("default", "wf-1", wf.Execution.RunId)
	if done.Status != "WORKFLOW_EXECUTION_STATUS_CANCELED" {
		t.Fatalf("a replica that did not take the cancel did not ack it: %s", done.Status)
	}
	if ok, _ := a.en.store.get(cancelKey("default", "wf-1", wf.Execution.RunId), new(cancelMark)); ok {
		t.Fatal("the cancel mark outlived the run")
	}
}

// A replica takes up only the work it can hand to a worker: one whose app has not
// started its worker leaves a dead engine's work to a replica that has, and looks
// again on every beat until one has.
func TestShared_WorkIsTakenByAReplicaThatCanDeliverIt(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkWorkIsTakenByAReplicaThatCanDeliverIt(t, open)
	})
}

func checkWorkIsTakenByAReplicaThatCanDeliverIt(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	c := newPodWithoutWorker(t, open, "c")
	run := startWithActivity(t, a, "wf-1")
	a.die(t)

	// c looks first, and has no worker: it takes nothing and remembers the run.
	if err := c.en.Recover(); err != nil {
		t.Fatal(err)
	}
	if wf, act := deliveries(c); wf != 0 || act != 0 {
		t.Fatalf("a replica with no worker took work: %d decisions, %d activities", wf, act)
	}
	if rec, _, _ := c.en.getWorkflowActivity("default", "wf-1", run, 0); rec.Owner != a.m.id {
		t.Fatalf("the dead replica's activity was re-owned by a replica that could not run it: %q", rec.Owner)
	}
	if c.en.later.len() != 1 {
		t.Fatalf("c remembers %d runs it could not deliver, want 1", c.en.later.len())
	}

	// b has a worker: it takes the activity.
	if err := b.en.Recover(); err != nil {
		t.Fatal(err)
	}
	if _, act := deliveries(b); act != 1 {
		t.Fatalf("b took the activity %d times, want 1", act)
	}
	// c looks again and finds it taken.
	if err := c.en.retryLater(); err != nil {
		t.Fatal(err)
	}
	if c.en.later.len() != 0 || countDeliveriesAll(c) != 0 {
		t.Fatalf("c still holds a run b took: %d remembered, %d delivered", c.en.later.len(), countDeliveriesAll(c))
	}
}

func countDeliveriesAll(p *pod) int { wf, act := deliveries(p); return wf + act }

// When no replica has the worker the work waits where it is; the one whose worker
// comes up first takes it on its next look.
func TestShared_WorkWaitsForAWorkerAndIsTakenWhenOneComesUp(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkWorkWaitsForAWorker(t, open)
	})
}

func checkWorkWaitsForAWorker(t *testing.T, open dbtest.Open) {
	a, _ := podPair(t, open)
	c := newPodWithoutWorker(t, open, "c")
	run := startWithActivity(t, a, "wf-1")
	a.die(t)
	if err := c.en.Recover(); err != nil {
		t.Fatal(err)
	}
	if c.en.later.len() != 1 {
		t.Fatalf("the run waits for a worker: %d remembered", c.en.later.len())
	}
	c.subscribe(t, "c") // the app starts its worker
	if err := c.en.retryLater(); err != nil {
		t.Fatal(err)
	}
	if c.en.later.len() != 0 {
		t.Fatal("the run was taken once a worker was up")
	}
	if _, act := deliveries(c); act != 1 {
		t.Fatalf("the activity was handed to c's worker %d times, want 1", act)
	}
	if rec, _, _ := c.en.getWorkflowActivity("default", "wf-1", run, 0); rec.Owner != c.m.id {
		t.Fatalf("owner %q", rec.Owner)
	}
}

// A due schedule is fired by a replica that can hand its run to a worker; a replica
// whose worker is not up leaves it, until the tick is so overdue that no replica has
// one.
func TestShared_AScheduleIsFiredByAReplicaThatServesIt(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkScheduleIsFiredByAReplicaThatServesIt(t, open)
	})
}

func checkScheduleIsFiredByAReplicaThatServesIt(t *testing.T, open dbtest.Open) {
	_, b := podPair(t, open)
	c := newPodWithoutWorker(t, open, "c")
	due := func(id string, ago time.Duration) {
		t.Helper()
		if err := b.en.CreateSchedule(Schedule{
			ScheduleId: id, Namespace: "default",
			Spec:   ScheduleSpec{CronString: []string{"@every 1h"}},
			Action: ScheduleAction{WorkflowType: TypeRef{Name: "Backup"}, TaskQueue: "tq"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := b.en.editSchedule("default", id, func(s *Schedule) {
			s.Info.UpdateTime = time.Now().Add(-time.Hour - ago).UTC().Format(time.RFC3339)
		}); err != nil {
			t.Fatal(err)
		}
	}
	count := func(id string) int {
		runs, _ := b.en.ListWorkflows("default")
		n := 0
		for _, r := range runs {
			if s, _ := r.SearchAttrs[searchAttrScheduleID].(string); s == id {
				n++
			}
		}
		return n
	}

	due("fresh", time.Second) // the tick was a second ago
	if err := c.en.sweepSchedules(); err != nil {
		t.Fatal(err)
	}
	if count("fresh") != 0 {
		t.Fatal("a replica with no worker fired a tick a replica with one can fire")
	}
	if err := b.en.sweepSchedules(); err != nil {
		t.Fatal(err)
	}
	if count("fresh") != 1 {
		t.Fatalf("the replica with the worker fired %d runs, want 1", count("fresh"))
	}

	due("overdue", time.Hour) // nobody has fired it for an hour
	if err := c.en.sweepSchedules(); err != nil {
		t.Fatal(err)
	}
	if count("overdue") != 1 {
		t.Fatalf("an overdue tick must be fired by whoever sees it, so that it exists and is reported: %d", count("overdue"))
	}
}

// A job enqueued twice at once from two replicas is one job, and one a worker has
// claimed is not reset by a third enqueue: the check for the activity and the start
// that fills it are one step across replicas.
func TestShared_StartActivityIsIdempotentAcrossReplicas(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		checkStartActivityIsIdempotentAcrossReplicas(t, open)
	})
}

func checkStartActivityIsIdempotentAcrossReplicas(t *testing.T, open dbtest.Open) {
	a, b := podPair(t, open)
	start := func(p *pod, id string) {
		if _, err := p.en.StartActivity("default", id, id, TypeRef{Name: "render"}, "gpu", []any{"in"}, nil, "", "", "", "1h", "tester", id); err != nil {
			t.Errorf("start %s: %v", id, err)
		}
	}
	// Eight enqueues of each of twenty jobs, released together from both replicas.
	var wg sync.WaitGroup
	release := make(chan struct{})
	for j := 0; j < 20; j++ {
		id := fmt.Sprintf("job-%02d", j)
		for k := 0; k < 8; k++ {
			p := []*pod{a, b}[k%2]
			wg.Add(1)
			go func() { defer wg.Done(); <-release; start(p, id) }()
		}
	}
	close(release)
	wg.Wait()
	rows, _, err := a.en.ListActivities("default", "", 0)
	if err != nil || len(rows) != 20 {
		t.Fatalf("20 jobs were enqueued and %d exist (%v)", len(rows), err)
	}
	for j := 0; j < 20; j++ {
		id := fmt.Sprintf("job-%02d", j)
		if evs, _, _ := a.en.GetActivityHistory("default", id, id, 0, 100, false); len(evs) != 1 {
			t.Fatalf("%s: its history holds %d events after eight enqueues, want 1: it was made more than once", id, len(evs))
		}
	}

	// A worker claims one through one replica; an enqueue through the other answers the
	// job as it is and does not make it SCHEDULED again.
	got, ok, err := a.en.ClaimNextActivity("default", "gpu", "worker-1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	id := got.Execution.WorkflowId
	for _, p := range []*pod{b, a, b} {
		wg.Add(1)
		go func() { defer wg.Done(); start(p, id) }()
	}
	wg.Wait()
	now, _, _ := b.en.DescribeActivity("default", id, id)
	if now.Status != activityStateStarted || now.Identity != "worker-1" {
		t.Fatalf("an enqueue reset a claimed job: %s held by %q", now.Status, now.Identity)
	}
}

// An event one replica emits reaches the live feed of another, once, when the host
// carries it, and is not carried back.
func TestShared_EventsReachTheOtherReplicasFeed(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		a, b := podPair(t, open)
		sub := func(p *pod) (<-chan Event, func()) {
			id, ch := p.en.broker.subscribe()
			return ch, func() { p.en.broker.unsubscribe(id) }
		}
		// The host: what a replica relays, the other hears.
		var relayed []Event
		var mu sync.Mutex
		a.en.broker.tap = func(ev Event) { mu.Lock(); relayed = append(relayed, ev); mu.Unlock(); b.en.broker.deliver(ev) }
		heard, stop := sub(b)
		defer stop()
		own, stopOwn := sub(a)
		defer stopOwn()

		if _, err := a.en.StartWorkflow("default", "wf-1", "", TypeRef{Name: "W"}, "tq", nil); err != nil {
			t.Fatal(err)
		}
		for name, ch := range map[string]<-chan Event{"b hears a": heard, "a hears itself": own} {
			select {
			case ev := <-ch:
				if ev.Kind != "workflow.started" || ev.WorkflowID != "wf-1" {
					t.Fatalf("%s: %+v", name, ev)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: no event", name)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(relayed) != 1 {
			t.Fatalf("the replica relayed %d events for one start, want 1", len(relayed))
		}
		select {
		case ev := <-own:
			t.Fatalf("a replica heard its own event back: %+v", ev)
		default:
		}
	})
}

func TestShared_RetryLaterDueSkipsUnchangedSubscribersAndWakesOnSubscribe(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		a, _ := podPair(t, open)
		c := newPodWithoutWorker(t, open, "c")
		run := startWithActivity(t, a, "wf-1")
		a.die(t)
		if err := c.en.Recover(); err != nil {
			t.Fatal(err)
		}
		if c.en.later.len() != 1 {
			t.Fatalf("c.en.later.len() = %d, want 1", c.en.later.len())
		}

		// No new worker subscribed and reconcile interval hasn't elapsed:
		// retryLaterDue must skip Postgres without failing or dropping the run.
		if err := c.en.retryLaterDue(); err != nil {
			t.Fatalf("retryLaterDue (unchanged): %v", err)
		}
		if c.en.later.len() != 1 {
			t.Fatalf("c.en.later.len() = %d after skipped due check, want 1", c.en.later.len())
		}

		// When a worker subscribes, subVer increments and retryLaterDue wakes
		// immediately on the next call, dispatching the deferred activity.
		c.subscribe(t, "c")
		if err := c.en.retryLaterDue(); err != nil {
			t.Fatalf("retryLaterDue (after subscribe): %v", err)
		}
		if c.en.later.len() != 0 {
			t.Fatalf("c.en.later.len() = %d after subscribe, want 0", c.en.later.len())
		}
		if _, act := deliveries(c); act != 1 {
			t.Fatalf("activities delivered = %d, want 1", act)
		}
		if rec, _, _ := c.en.getWorkflowActivity("default", "wf-1", run, 0); rec.Owner != c.m.id {
			t.Fatalf("owner = %q, want %q", rec.Owner, c.m.id)
		}
	})
}
