package tasks

import (
	"context"
	"testing"
	"time"
)

func TestViewClaimNextActivityWaitEventDriven(t *testing.T) {
	emb, err := Embed(context.Background(), EmbedConfig{Address: "", DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	defer func() { _ = emb.Stop(context.Background()) }()

	v := emb.View(Principal{Org: "hanzo"})
	if err := v.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "git-runner"}}); err != nil {
		t.Fatalf("RegisterNamespace: %v", err)
	}

	type res struct {
		act *StandaloneActivity
		ok  bool
		err error
	}
	ch := make(chan res, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		act, ok, err := v.ClaimNextActivityWait(ctx, "git-runner", "git-pool:default", "runner-1", time.Minute, 4*time.Second)
		ch <- res{act, ok, err}
	}()

	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	if _, err := v.StartActivity("git-runner", "git-task-42", "", TypeRef{Name: "git.runner.job"}, "git-pool:default", map[string]any{"task_id": 42}, nil, "", "", "", "", "dispatcher", "req-42"); err != nil {
		t.Fatalf("StartActivity: %v", err)
	}

	got := <-ch
	if got.err != nil || !got.ok || got.act == nil {
		t.Fatalf("ClaimNextActivityWait = (%v, %v, %v), want claimed activity", got.act, got.ok, got.err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("event-driven wakeup took %v, expected < 1s", elapsed)
	}
	if err := v.HeartbeatActivity("git-runner", got.act.Execution.WorkflowId, got.act.Execution.RunId, map[string]any{"step": "build"}); err != nil {
		t.Fatalf("HeartbeatActivity: %v", err)
	}
	if err := v.CompleteActivity("git-runner", got.act.Execution.WorkflowId, got.act.Execution.RunId, map[string]any{"ok": true}, "runner-1"); err != nil {
		t.Fatalf("CompleteActivity: %v", err)
	}
}
