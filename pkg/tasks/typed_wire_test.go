// Copyright © 2026 Hanzo AI. MIT License.

package tasks_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/sdk/client"
	"hanzo.ai/tasks/pkg/tasks"
	"lux.network/zap"
)

// Every client operation against a real engine, so the two ends agree on each
// message.
func TestTypedOperations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	port := freePort(t)
	emb, err := tasks.Embed(ctx, tasks.EmbedConfig{Address: fmt.Sprintf(":%d", port)})
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	defer emb.Stop(ctx)
	cli := dialLocal(t, port)
	defer cli.Close()

	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	if _, status, err := cli.Health(ctx); err != nil || status != "ok" {
		t.Fatalf("health = %q, %v", status, err)
	}
	must("register", cli.RegisterNamespace(ctx, &client.RegisterNamespaceRequest{Name: "ops", Description: "d"}))
	ns, err := cli.DescribeNamespace(ctx, "ops")
	must("describe namespace", err)
	if ns.Info.Name != "ops" || ns.Info.Description != "d" || ns.Info.State != client.NamespaceStateRegistered {
		t.Fatalf("namespace = %+v", ns)
	}
	all, err := cli.ListNamespaces(ctx, 0, nil)
	must("list namespaces", err)
	if len(all.Namespaces) < 2 {
		t.Fatalf("namespaces = %+v", all.Namespaces)
	}

	run, err := cli.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "w1", TaskQueue: "q"}, "T", "a")
	must("start", err)
	info, err := cli.DescribeWorkflow(ctx, "w1", run.GetRunID())
	must("describe", err)
	if info.WorkflowType != "T" || info.Status != client.WorkflowStatusRunning || info.StartTime.IsZero() {
		t.Fatalf("info = %+v", info)
	}
	list, err := cli.ListWorkflows(ctx, "", 0, nil)
	must("list", err)
	if len(list.Executions) != 1 || list.Executions[0].WorkflowID != "w1" {
		t.Fatalf("executions = %+v", list.Executions)
	}
	must("signal", cli.SignalWorkflow(ctx, "w1", run.GetRunID(), "go", 1))
	_, err = cli.SignalWithStartWorkflow(ctx, "w2", "go", 1, client.StartWorkflowOptions{TaskQueue: "q"}, "T")
	must("signal with start", err)
	q, err := cli.QueryWorkflow(ctx, "w1", run.GetRunID(), "__workflow_metadata")
	must("query", err)
	if !q.HasValue() {
		t.Fatal("query has no result")
	}
	must("cancel", cli.CancelWorkflow(ctx, "w1", run.GetRunID()))
	must("terminate", cli.TerminateWorkflow(ctx, "w2", "", "done"))

	must("create schedule", cli.CreateSchedule(ctx, client.CreateScheduleOptions{
		ID: "s1", Interval: time.Hour, WorkflowType: "T", TaskQueue: "q", Input: []any{"x"},
	}))
	d, err := cli.DescribeSchedule(ctx, "s1")
	must("describe schedule", err)
	if d.Schedule.Spec.Interval != time.Hour || len(d.Schedule.Action.Input) != 1 {
		t.Fatalf("schedule = %+v", d.Schedule)
	}
	d.Schedule.Spec.Interval = 2 * time.Hour
	must("update schedule", cli.UpdateSchedule(ctx, client.UpdateScheduleOptions{ID: "s1", Schedule: d.Schedule}))
	must("pause", cli.PauseSchedule(ctx, "s1", true))
	rows, err := cli.ListSchedules(ctx, 0, nil)
	must("list schedules", err)
	if len(rows.Schedules) != 1 || !rows.Schedules[0].Paused || rows.Schedules[0].Spec.Interval != 2*time.Hour {
		t.Fatalf("schedules = %+v", rows.Schedules)
	}
	must("unpause", cli.UnpauseSchedule(ctx, "s1"))
	must("trigger", cli.TriggerSchedule(ctx, "s1", ""))
	must("delete schedule", cli.DeleteSchedule(ctx, "s1"))
}

// A client that still sends JSON is refused, not half read.
func TestJSONBodyRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	port := freePort(t)
	emb, err := tasks.Embed(ctx, tasks.EmbedConfig{Address: fmt.Sprintf(":%d", port)})
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	defer emb.Stop(ctx)

	node := zap.NewNode(zap.NodeConfig{NodeID: "old-client", ServiceType: "_tasks._tcp", NoDiscovery: true})
	defer node.Stop()
	if err := node.ConnectDirect(fmt.Sprintf("127.0.0.1:%d", port)); err != nil {
		t.Fatalf("connect: %v", err)
	}
	frame, err := client.FrameBody(0x0060, []byte(`{"workflow_type":"T","task_queue":"q"}`))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := zap.Parse(frame)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := node.Call(ctx, node.Peers()[0], msg)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if got := resp.Root().Uint32(client.EnvelopeStatus); got != 400 {
		t.Fatalf("status = %d, want 400", got)
	}
}
