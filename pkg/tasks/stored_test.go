// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/sdk/client"
	"hanzo.ai/tasks/pkg/sdk/worker"
	"hanzo.ai/tasks/pkg/sdk/workflow"
	luxlog "lux.network/log"
)

// storedRun is the rows of a running workflow as the release before typed
// messages wrote them.
var storedRun = map[string]string{
	"wfopen/default/old/r1": `{"workflowId":"old","runId":"r1"}`,
	"wf/default/old/r1": `{"execution":{"workflowId":"old","runId":"r1"},"type":{"name":"Stored"},` +
		`"startTime":"2026-12-01T00:00:00Z","status":"WORKFLOW_EXECUTION_STATUS_RUNNING",` +
		`"taskQueue":"q","input":["world"],"historyLength":1}`,
	"wfh/default/old/r1/00000000000000000001": `{"eventId":1,"eventTime":"2026-12-01T00:00:00Z",` +
		`"eventType":"WORKFLOW_EXECUTION_STARTED",` +
		`"attributes":{"workflowType":"Stored","taskQueue":"q","input":["world"]}}`,
	"wftask/default/old/r1": `{"owner":"gone","epoch":1}`,
}

func storedWorkflow(_ workflow.Context, name string) (string, error) { return "hello " + name, nil }

// A run stored by the old release finishes on this one.
func TestStoredRunCompletes(t *testing.T) {
	ctx := context.Background()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	l.Close()
	cfg := EmbedConfig{Address: ":" + port, DataDir: t.TempDir()}

	old, err := Embed(ctx, cfg)
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	for key, row := range storedRun {
		if err := old.engine.store.put(key, json.RawMessage(row)); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}
	if err := old.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}

	cur, err := Embed(ctx, cfg)
	if err != nil {
		t.Fatalf("embed again: %v", err)
	}
	defer cur.Stop(ctx)
	cli, err := client.Dial(client.Options{Address: addr, Namespace: "default"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cli.Close()
	w := worker.New(cli, "q", worker.Options{Logger: luxlog.New()})
	w.RegisterWorkflowWithOptions(storedWorkflow, worker.RegisterWorkflowOptions{Name: "Stored"})
	if err := w.Start(); err != nil {
		t.Fatalf("worker: %v", err)
	}
	defer w.Stop()

	var row *WorkflowExecution
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		got, ok, err := cur.engine.DescribeWorkflow("default", "old", "r1")
		if err != nil || !ok {
			t.Fatalf("describe = %v, %v", ok, err)
		}
		if row = got; row.Status == "WORKFLOW_EXECUTION_STATUS_COMPLETED" {
			break
		}
	}
	result, _ := json.Marshal(row.Result)
	if row.Status != "WORKFLOW_EXECUTION_STATUS_COMPLETED" || string(result) != `"hello world"` {
		t.Fatalf("run = %s %s", row.Status, result)
	}
}
