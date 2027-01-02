// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"strings"
	"testing"
	"time"
)

// These tests pin the property every durable-cron consumer (cloud
// clients/cron, base tools/cron, automations enableSchedule) stands on:
// the engine's sweeper actually starts workflows for due schedules — in
// the root shard AND in org-scoped shards — without replaying missed
// backlog. They drive sweepSchedules directly rather than waiting on the
// 5s runScheduler tick.

// backdate rewrites a schedule's anchor so its next fire time is in the
// past, as if it had been created (and never fired) minutes ago.
func backdate(t *testing.T, en *engine, ns, id string, ago time.Duration) {
	t.Helper()
	s, ok, err := en.DescribeSchedule(ns, id)
	if err != nil || !ok {
		t.Fatalf("DescribeSchedule(%s/%s): ok=%v err=%v", ns, id, ok, err)
	}
	s.Info.CreateTime = time.Now().UTC().Add(-ago).Format(time.RFC3339)
	s.Info.UpdateTime = ""
	if err := en.store.put("sc/"+ns+"/"+id, *s); err != nil {
		t.Fatalf("backdate: %v", err)
	}
}

func countByType(t *testing.T, en *engine, ns, wfType string) int {
	t.Helper()
	execs, err := en.ListWorkflows(ns)
	if err != nil {
		t.Fatalf("ListWorkflows(%s): %v", ns, err)
	}
	n := 0
	for _, e := range execs {
		if e.Type.Name == wfType {
			n++
		}
	}
	return n
}

func TestScheduleSweepFires(t *testing.T) {
	en := newEngine(newStore())
	if err := en.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
		t.Fatalf("RegisterNamespace: %v", err)
	}
	if err := en.CreateSchedule(Schedule{
		ScheduleId: "sweep-fire",
		Namespace:  "default",
		Spec:       ScheduleSpec{CronString: []string{"* * * * *"}},
		Action:     ScheduleAction{WorkflowType: TypeRef{Name: "SweepProbe"}, TaskQueue: "sweep-q"},
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	backdate(t, en, "default", "sweep-fire", 5*time.Minute)

	if err := en.sweepSchedules(); err != nil {
		t.Fatalf("sweepSchedules: %v", err)
	}
	if got := countByType(t, en, "default", "SweepProbe"); got != 1 {
		t.Fatalf("SweepProbe executions = %d, want 1", got)
	}

	// The schedule re-anchored at the fire: an immediate second sweep must
	// NOT fire again (next tick is in the future).
	if err := en.sweepSchedules(); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if got := countByType(t, en, "default", "SweepProbe"); got != 1 {
		t.Fatalf("after second sweep executions = %d, want still 1", got)
	}
}

// TestScheduleSweepFiresOrgScoped proves the ROOT sweeper sees and fires
// schedules living in an org's shard (created through the exported View),
// and that the started workflow lands in that same org shard — the
// mechanics cloud's platform cron and its console visibility stand on.
func TestScheduleSweepFiresOrgScoped(t *testing.T) {
	root := newEngine(newStore())
	org := root.As(Org("acme"))
	if err := org.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "acme"}}); err != nil {
		t.Fatalf("RegisterNamespace: %v", err)
	}
	if err := org.CreateSchedule(Schedule{
		ScheduleId: "org-fire",
		Namespace:  "acme",
		Spec:       ScheduleSpec{CronString: []string{"* * * * *"}},
		Action:     ScheduleAction{WorkflowType: TypeRef{Name: "OrgProbe"}, TaskQueue: "org-q"},
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	backdate(t, org, "acme", "org-fire", 5*time.Minute)

	if err := root.sweepSchedules(); err != nil {
		t.Fatalf("sweepSchedules: %v", err)
	}
	if got := countByType(t, org, "acme", "OrgProbe"); got != 1 {
		t.Fatalf("org-shard OrgProbe executions = %d, want 1", got)
	}
	// The run must NOT leak into the root shard.
	if got := countByType(t, root, "acme", "OrgProbe"); got != 0 {
		t.Fatalf("root-shard OrgProbe executions = %d, want 0", got)
	}
}

// TestScheduleSweepClampsBacklog proves a schedule that missed many ticks
// fires exactly ONCE per sweep (re-anchored at now) instead of storming
// its backlog — the recovery property that makes healing a long-dead
// sweeper safe in production.
func TestScheduleSweepClampsBacklog(t *testing.T) {
	en := newEngine(newStore())
	if err := en.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
		t.Fatalf("RegisterNamespace: %v", err)
	}
	if err := en.CreateSchedule(Schedule{
		ScheduleId: "backlog",
		Namespace:  "default",
		Spec:       ScheduleSpec{CronString: []string{"* * * * *"}},
		Action:     ScheduleAction{WorkflowType: TypeRef{Name: "BacklogProbe"}, TaskQueue: "bl-q"},
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	backdate(t, en, "default", "backlog", 24*time.Hour) // ~1440 missed ticks

	if err := en.sweepSchedules(); err != nil {
		t.Fatalf("sweepSchedules: %v", err)
	}
	if got := countByType(t, en, "default", "BacklogProbe"); got != 1 {
		t.Fatalf("executions after 24h backlog = %d, want exactly 1", got)
	}
}

// TestIntervalScheduleFires proves interval specs (what base's durable
// client writes) fire — nextScheduleFire must honor Spec.Interval, not
// only CronString.
func TestIntervalScheduleFires(t *testing.T) {
	en := newEngine(newStore())
	if err := en.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
		t.Fatalf("RegisterNamespace: %v", err)
	}
	s := Schedule{
		ScheduleId: "ivl",
		Namespace:  "default",
		Action:     ScheduleAction{WorkflowType: TypeRef{Name: "IntervalProbe"}, TaskQueue: "ivl-q"},
	}
	s.Spec.Interval = append(s.Spec.Interval, struct {
		Interval string `json:"interval"`
		Phase    string `json:"phase,omitempty"`
	}{Interval: "1m"})
	if err := en.CreateSchedule(s); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	backdate(t, en, "default", "ivl", 10*time.Minute)

	if err := en.sweepSchedules(); err != nil {
		t.Fatalf("sweepSchedules: %v", err)
	}
	if got := countByType(t, en, "default", "IntervalProbe"); got != 1 {
		t.Fatalf("IntervalProbe executions = %d, want 1", got)
	}
}

// TestScheduleSweepSkipsBrokenEntry proves one broken schedule (its
// namespace was never registered, so StartWorkflow refuses) cannot poison
// the sweep for everyone else.
func TestScheduleSweepSkipsBrokenEntry(t *testing.T) {
	en := newEngine(newStore())
	if err := en.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "default"}}); err != nil {
		t.Fatalf("RegisterNamespace: %v", err)
	}
	// Broken: namespace "ghost" is never registered. The schedule id sorts
	// BEFORE the healthy one to prove iteration continues past the failure.
	for _, sc := range []Schedule{
		{
			ScheduleId: "a-broken",
			Namespace:  "ghost",
			Spec:       ScheduleSpec{CronString: []string{"* * * * *"}},
			Action:     ScheduleAction{WorkflowType: TypeRef{Name: "GhostProbe"}, TaskQueue: "q"},
		},
		{
			ScheduleId: "b-healthy",
			Namespace:  "default",
			Spec:       ScheduleSpec{CronString: []string{"* * * * *"}},
			Action:     ScheduleAction{WorkflowType: TypeRef{Name: "HealthyProbe"}, TaskQueue: "q"},
		},
	} {
		if err := en.CreateSchedule(sc); err != nil {
			t.Fatalf("CreateSchedule(%s): %v", sc.ScheduleId, err)
		}
	}
	backdate(t, en, "ghost", "a-broken", 5*time.Minute)
	backdate(t, en, "default", "b-healthy", 5*time.Minute)

	if err := en.sweepSchedules(); err != nil {
		t.Fatalf("sweepSchedules: %v", err)
	}
	if got := countByType(t, en, "default", "HealthyProbe"); got != 1 {
		t.Fatalf("HealthyProbe executions = %d, want 1 (broken sibling must not poison sweep)", got)
	}
}

// TestViewScheduleCRUD exercises the exported in-process org view end to
// end: register ns, create, list, describe, trigger, delete.
func TestViewScheduleCRUD(t *testing.T) {
	en := newEngine(newStore())
	emb := &Embedded{engine: en}
	v := emb.View(Org("hanzo"))

	if err := v.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "hanzo"}}); err != nil {
		t.Fatalf("RegisterNamespace: %v", err)
	}
	if err := v.CreateSchedule(Schedule{
		ScheduleId: "cron-probe",
		Namespace:  "hanzo",
		Spec:       ScheduleSpec{CronString: []string{"0 4 * * *"}},
		Action:     ScheduleAction{WorkflowType: TypeRef{Name: "ViewProbe"}, TaskQueue: "view-q"},
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	list, err := v.ListSchedules("hanzo")
	if err != nil || len(list) != 1 || list[0].ScheduleId != "cron-probe" {
		t.Fatalf("ListSchedules = %+v, err=%v; want the one cron-probe", list, err)
	}
	if _, ok, err := v.DescribeSchedule("hanzo", "cron-probe"); !ok || err != nil {
		t.Fatalf("DescribeSchedule: ok=%v err=%v", ok, err)
	}
	wf, err := v.TriggerSchedule("hanzo", "cron-probe", "req-1")
	if err != nil || wf == nil || !strings.HasPrefix(wf.Type.Name, "ViewProbe") {
		t.Fatalf("TriggerSchedule: wf=%+v err=%v", wf, err)
	}
	if err := v.DeleteSchedule("hanzo", "cron-probe"); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	if list, _ := v.ListSchedules("hanzo"); len(list) != 0 {
		t.Fatalf("after delete, %d schedules remain", len(list))
	}
}

// A SCHEDULE'S OWN FIRE NAMES ITS TICK; A TRIGGER NAMES NONE. A consumer that must
// make one thing per tick (a cron Job) names it by the tick the run carries, so a
// tick fired late, or by a second engine, is the same tick, and an operator's
// trigger is a run of its own.
func TestAScheduledFireCarriesItsTick(t *testing.T) {
	en := newEngine(newStore())
	dueSchedule(t, en, "default", "nightly", "TickProbe", "tick-q")
	subscribe(t, en, "default", "tick-q")
	if err := en.sweepSchedules(); err != nil {
		t.Fatalf("sweepSchedules: %v", err)
	}
	if _, err := en.TriggerSchedule("default", "nightly", "operator"); err != nil {
		t.Fatalf("TriggerSchedule: %v", err)
	}
	execs, err := en.ListWorkflows("default")
	if err != nil {
		t.Fatal(err)
	}
	v := (&Embedded{engine: en}).View(Principal{})
	fired, triggered := 0, 0
	for _, e := range execs {
		if e.Type.Name != "TickProbe" {
			continue
		}
		wf, ok, err := v.DescribeWorkflow("default", e.Execution.WorkflowId, e.Execution.RunId)
		if err != nil || !ok {
			t.Fatalf("DescribeWorkflow: %v %v", ok, err)
		}
		if at, ok := ScheduledStart(wf); ok {
			fired++
			if at.Second() != 0 || at.After(time.Now()) || time.Since(at) > 6*time.Minute {
				t.Fatalf("a fire carries %v, which is not a minute tick it could have made up", at)
			}
		} else {
			triggered++
		}
	}
	if fired != 1 || triggered != 1 {
		t.Fatalf("one fire and one trigger: %d carry a tick, %d carry none", fired, triggered)
	}
}

// TestScheduleActivityActionFiresAndTriggers proves ScheduleAction.ActivityType
// enqueues pull-claimable StandaloneActivity rows on both cron sweep and manual
// TriggerSchedule (idempotent on requestId), without emitting a false unreached
// workflow-worker error.
func TestScheduleActivityActionFiresAndTriggers(t *testing.T) {
	en := newEngine(newStore())
	logs := captureLogs(en)
	rp := &RetryPolicy{InitialInterval: "1s", BackoffCoefficient: 2.0, MaximumAttempts: 3}
	if err := en.CreateSchedule(Schedule{
		ScheduleId: "nightly-bench",
		Namespace:  "gpu-jobs",
		Spec:       ScheduleSpec{CronString: []string{"* * * * *"}},
		Action: ScheduleAction{
			ActivityType:           TypeRef{Name: "research.bench"},
			TaskQueue:              "gpu:gpu-node-1-worker",
			Input:                  map[string]any{"benchmark": "hanzo-do", "command": "echo ok"},
			RetryPolicy:            rp,
			ScheduleToCloseTimeout: "600s",
			StartToCloseTimeout:    "300s",
			HeartbeatTimeout:       "45s",
		},
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	backdate(t, en, "gpu-jobs", "nightly-bench", 5*time.Minute)

	if err := en.sweepSchedules(); err != nil {
		t.Fatalf("sweepSchedules: %v", err)
	}
	// Pull-claimed activities have no push workflow subscriber — must NOT report unreached!
	if fails := withMsg(logs(), msgActionFailed); len(fails) != 0 {
		t.Fatalf("unexpected msgActionFailed on activity schedule: %v", fails)
	}

	claimed, ok, err := en.ClaimNextActivity("gpu-jobs", "gpu:gpu-node-1-worker", "gpu-node-1-worker", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("ClaimNextActivity: ok=%v err=%v", ok, err)
	}
	if !strings.HasPrefix(claimed.Execution.WorkflowId, "nightly-bench-") {
		t.Fatalf("activityId=%q, want prefix nightly-bench-", claimed.Execution.WorkflowId)
	}
	if claimed.Type.Name != "research.bench" || claimed.MaximumAttempts != 3 || claimed.HeartbeatTimeout != "45s" {
		t.Fatalf("claimed activity metadata mismatch: %+v", claimed)
	}
	if claimed.ScheduleId != "nightly-bench" {
		t.Fatalf("scheduleId=%q want nightly-bench", claimed.ScheduleId)
	}

	// TriggerSchedule with idempotent requestId returns the same StandaloneActivity execution.
	trig1, err := en.TriggerSchedule("gpu-jobs", "nightly-bench", "manual-1")
	if err != nil {
		t.Fatalf("TriggerSchedule 1: %v", err)
	}
	trig2, err := en.TriggerSchedule("gpu-jobs", "nightly-bench", "manual-1")
	if err != nil {
		t.Fatalf("TriggerSchedule 2: %v", err)
	}
	if trig1.Execution != trig2.Execution {
		t.Fatalf("TriggerSchedule idempotency broke: %+v vs %+v", trig1.Execution, trig2.Execution)
	}
	s, _, _ := en.DescribeSchedule("gpu-jobs", "nightly-bench")
	if s.Info.ActionCount != 2 {
		t.Fatalf("actionCount=%d want 2 (1 sweep + 1 idempotent trigger)", s.Info.ActionCount)
	}
}
