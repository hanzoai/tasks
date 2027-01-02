// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"context"
	"testing"
	"time"
)

// TestUpdateScheduleEmitsCorrectOpcodeAndBody asserts UpdateSchedule
// hits opcode 0x0074 with the new schedule body.
func TestUpdateScheduleEmitsCorrectOpcodeAndBody(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &NamespaceRequest{}}
	c, err := Dial(Options{Namespace: "default", Transport: st})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	err = c.UpdateSchedule(context.Background(), UpdateScheduleOptions{
		ID: "sched-1",
		Schedule: Schedule{
			ID: "sched-1",
			Spec: ScheduleSpec{
				Interval: 30 * time.Second,
			},
			Action: ScheduleAction{
				WorkflowType: "Tick",
				TaskQueue:    "ticks",
			},
		},
	})
	if err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	if st.gotOp != opUpdateSchedule {
		t.Fatalf("opcode = 0x%04x, want 0x%04x", st.gotOp, opUpdateSchedule)
	}
	var req ScheduleRequest
	if err := decodeStubRequestBody(st.gotBody, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.ScheduleID != "sched-1" || req.Schedule.Spec.Interval != 30*time.Second || req.Schedule.Action.WorkflowType != "Tick" {
		t.Fatalf("request = %+v", req)
	}
}

// TestTriggerScheduleEmitsCorrectOpcode asserts TriggerSchedule
// hits opcode 0x0075 with the schedule id.
func TestTriggerScheduleEmitsCorrectOpcode(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &NamespaceRequest{}}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()

	if err := c.TriggerSchedule(context.Background(), "sched-2", "skip"); err != nil {
		t.Fatalf("TriggerSchedule: %v", err)
	}
	if st.gotOp != opTriggerSchedule {
		t.Fatalf("opcode = 0x%04x, want 0x%04x", st.gotOp, opTriggerSchedule)
	}
	var req ScheduleRequest
	if err := decodeStubRequestBody(st.gotBody, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.ScheduleID != "sched-2" {
		t.Fatalf("schedule_id: %v", req.ScheduleID)
	}
}

// TestDescribeScheduleEmitsCorrectOpcodeAndDecodesResponse asserts the
// round trip on opcode 0x0076 and the response wire shape.
func TestDescribeScheduleEmitsCorrectOpcodeAndDecodesResponse(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &Schedule{
		ID:     "sched-3",
		Paused: true,
		Action: ScheduleAction{WorkflowType: "Tick", TaskQueue: "ticks"},
	}}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()

	resp, err := c.DescribeSchedule(context.Background(), "sched-3")
	if err != nil {
		t.Fatalf("DescribeSchedule: %v", err)
	}
	if st.gotOp != opDescribeSchedule {
		t.Fatalf("opcode = 0x%04x, want 0x%04x", st.gotOp, opDescribeSchedule)
	}
	if resp.Schedule.ID != "sched-3" {
		t.Fatalf("schedule.id = %q, want sched-3", resp.Schedule.ID)
	}
	if !resp.Schedule.Paused {
		t.Fatalf("schedule.paused must be true")
	}
	if resp.Schedule.Action.WorkflowType != "Tick" {
		t.Fatalf("action = %+v", resp.Schedule.Action)
	}
}

// TestUnpauseScheduleAlias asserts UnpauseSchedule lowers to PauseSchedule
// with paused=false.
func TestUnpauseScheduleAlias(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &NamespaceRequest{}}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()

	if err := c.UnpauseSchedule(context.Background(), "sched-4"); err != nil {
		t.Fatalf("UnpauseSchedule: %v", err)
	}
	if st.gotOp != opPauseSchedule {
		t.Fatalf("opcode = 0x%04x, want 0x%04x", st.gotOp, opPauseSchedule)
	}
	var req ScheduleRequest
	if err := decodeStubRequestBody(st.gotBody, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.Paused {
		t.Fatal("paused must be false")
	}
}

// TestUpdateScheduleRequiresID rejects empty IDs.
func TestUpdateScheduleRequiresID(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &NamespaceRequest{}}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()

	if err := c.UpdateSchedule(context.Background(), UpdateScheduleOptions{}); err == nil {
		t.Fatalf("expected error on empty ID")
	}
	if st.callCount != 0 {
		t.Fatalf("expected no transport calls; got %d", st.callCount)
	}
}

// TestTriggerScheduleRequiresID rejects empty IDs.
func TestTriggerScheduleRequiresID(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &NamespaceRequest{}}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()

	if err := c.TriggerSchedule(context.Background(), "", "skip"); err == nil {
		t.Fatalf("expected error on empty ID")
	}
	if st.callCount != 0 {
		t.Fatalf("expected no transport calls; got %d", st.callCount)
	}
}

// TestDescribeScheduleRequiresID rejects empty IDs.
func TestDescribeScheduleRequiresID(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &NamespaceRequest{}}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()

	if _, err := c.DescribeSchedule(context.Background(), ""); err == nil {
		t.Fatalf("expected error on empty ID")
	}
	if st.callCount != 0 {
		t.Fatalf("expected no transport calls; got %d", st.callCount)
	}
}
