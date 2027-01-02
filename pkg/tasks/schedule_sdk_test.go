// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"reflect"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/sdk/client"
)

// wired is a client's schedule as the create handler receives it.
func wired(t *testing.T, in client.Schedule) Schedule {
	t.Helper()
	frame, err := client.Encode(&client.ScheduleRequest{Namespace: "default", ScheduleID: in.ID, Schedule: in})
	if err != nil {
		t.Fatal(err)
	}
	var req client.ScheduleRequest
	if err := client.Decode(frame, &req); err != nil {
		t.Fatal(err)
	}
	s := Schedule{ScheduleId: req.ScheduleID, Namespace: req.Namespace}
	applySchedule(&s, &req.Schedule)
	return s
}

// A fired schedule starts its workflow with the action input the client sent.
func TestScheduleMessage_KeepsActionInput(t *testing.T) {
	en, _ := engineFixture(t)
	s := wired(t, client.Schedule{
		ID:     "job",
		Spec:   client.ScheduleSpec{Cron: []string{"@every 10m"}},
		Action: client.ScheduleAction{WorkflowType: "GitCronJob", TaskQueue: "q", Input: []any{"update_mirrors"}},
	})
	if s.Action.WorkflowType.Name != "GitCronJob" || s.Action.TaskQueue != "q" {
		t.Fatalf("action = %+v", s.Action)
	}
	if !reflect.DeepEqual(s.Spec.CronString, []string{"@every 10m"}) {
		t.Fatalf("cron = %#v", s.Spec.CronString)
	}
	if err := en.CreateSchedule(s); err != nil {
		t.Fatal(err)
	}
	wf, err := en.TriggerSchedule("default", "job", "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(wf.Input, []any{"update_mirrors"}) {
		t.Fatalf("started input = %#v, want [update_mirrors]", wf.Input)
	}
}

func TestScheduleMessage_Interval(t *testing.T) {
	s := wired(t, client.Schedule{
		ID:     "beat",
		Spec:   client.ScheduleSpec{Interval: 5 * time.Minute},
		Action: client.ScheduleAction{WorkflowType: "Heartbeat", TaskQueue: "default"},
	})
	anchor := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	next, ok := nextScheduleFire(s, anchor)
	if !ok || !next.Equal(anchor.Add(5*time.Minute)) {
		t.Fatalf("nextScheduleFire = (%v, %v), want %v", next, ok, anchor.Add(5*time.Minute))
	}
	if got := scheduleMessage(&s).Spec.Interval; got != 5*time.Minute {
		t.Fatalf("interval = %v, want 5m", got)
	}
}
