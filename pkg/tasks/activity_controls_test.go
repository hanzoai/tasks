// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestActivityPriorityPauseResumeRetryAndWorkerDrain(t *testing.T) {
	en, _ := engineFixture(t)
	if err := en.RegisterNamespace(Namespace{
		NamespaceInfo: NamespaceInfo{Name: "gpu-jobs", State: "NAMESPACE_STATE_REGISTERED"},
	}); err != nil {
		t.Fatalf("RegisterNamespace: %v", err)
	}

	// Enqueue two jobs with equal initial priority (10), then bump the second to 90.
	a1, err := en.StartActivityWithOptions("gpu-jobs", StartActivityOptions{
		ActivityID: "job-low",
		RunID:      "job-low",
		Type:       TypeRef{Name: "hanzod.run"},
		TaskQueue:  "gpu:gpu-node-1",
		Priority:   10,
	})
	if err != nil {
		t.Fatalf("start job-low: %v", err)
	}
	a2, err := en.StartActivityWithOptions("gpu-jobs", StartActivityOptions{
		ActivityID: "job-high",
		RunID:      "job-high",
		Type:       TypeRef{Name: "hanzod.run"},
		TaskQueue:  "gpu:gpu-node-1",
		Priority:   10,
	})
	if err != nil {
		t.Fatalf("start job-high: %v", err)
	}

	updated, err := en.UpdateActivityPriority("gpu-jobs", a2.Execution.WorkflowId, a2.Execution.RunId, 90, "", "urgent eval", "z")
	if err != nil {
		t.Fatalf("UpdateActivityPriority: %v", err)
	}
	if updated.Priority != 90 {
		t.Fatalf("priority=%d, want 90", updated.Priority)
	}

	// Pause job-high before claim; claimer must skip it and pick job-low.
	paused, err := en.PauseActivity("gpu-jobs", a2.Execution.WorkflowId, a2.Execution.RunId, "yield GPU", "z")
	if err != nil {
		t.Fatalf("PauseActivity(scheduled): %v", err)
	}
	if paused.Status != activityStatePaused {
		t.Fatalf("status=%s, want %s", paused.Status, activityStatePaused)
	}

	claimed, ok, err := en.ClaimNextActivity("gpu-jobs", "gpu:gpu-node-1", "gpu-node-1", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("ClaimNextActivity: ok=%v err=%v", ok, err)
	}
	if claimed.Execution.WorkflowId != a1.Execution.WorkflowId {
		t.Fatalf("claimed=%s, want %s (paused high-priority must be skipped)", claimed.Execution.WorkflowId, a1.Execution.WorkflowId)
	}

	// Pausing a running job must reject subsequent worker heartbeats with ErrActivityPaused
	// without consuming an attempt, and resuming must make it claimable again.
	if _, err := en.PauseActivity("gpu-jobs", claimed.Execution.WorkflowId, claimed.Execution.RunId, "preempt for p1", "z"); err != nil {
		t.Fatalf("PauseActivity(started): %v", err)
	}
	hbErr := en.HeartbeatActivityFenced("gpu-jobs", claimed.Execution.WorkflowId, claimed.Execution.RunId, "tick", "gpu-node-1", claimed.LeaseEpoch, claimed.LeaseToken)
	if !errors.Is(hbErr, ErrActivityPaused) {
		t.Fatalf("HeartbeatActivityFenced on paused = %v, want ErrActivityPaused", hbErr)
	}

	// Resume both; high-priority (90) must be claimed before low-priority (10).
	if _, err := en.ResumeActivity("gpu-jobs", a1.Execution.WorkflowId, a1.Execution.RunId, "ready", "z"); err != nil {
		t.Fatalf("ResumeActivity(a1): %v", err)
	}
	if _, err := en.ResumeActivity("gpu-jobs", a2.Execution.WorkflowId, a2.Execution.RunId, "ready", "z"); err != nil {
		t.Fatalf("ResumeActivity(a2): %v", err)
	}

	// Worker-level pause blocks claims on gpu:gpu-node-1 and queue:gpu-node-1.p* as well as shared claims by identity="gpu-node-1".
	if _, err := en.PauseTaskQueue("gpu-jobs", "worker:gpu-node-1", true, "maintenance", "z"); err != nil {
		t.Fatalf("PauseTaskQueue(worker:gpu-node-1): %v", err)
	}
	if _, ok, err := en.ClaimNextActivity("gpu-jobs", "gpu:gpu-node-1", "gpu-node-1", 30*time.Second); err != nil || ok {
		t.Fatalf("claim while worker paused: ok=%v err=%v, want false/nil", ok, err)
	}
	if _, err := en.PauseTaskQueue("gpu-jobs", "worker:gpu-node-1", false, "back online", "z"); err != nil {
		t.Fatalf("ResumeTaskQueue(worker:gpu-node-1): %v", err)
	}

	next, ok, err := en.ClaimNextActivity("gpu-jobs", "gpu:gpu-node-1", "gpu-node-1", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("claim after resume: ok=%v err=%v", ok, err)
	}
	if next.Execution.WorkflowId != a2.Execution.WorkflowId {
		t.Fatalf("claimed=%s, want %s (higher priority 90)", next.Execution.WorkflowId, a2.Execution.WorkflowId)
	}

	// Cancel then retry brings a terminal job back to SCHEDULED with attempt incremented.
	if err := en.CancelActivity("gpu-jobs", next.Execution.WorkflowId, next.Execution.RunId, "stop", "z"); err != nil {
		t.Fatalf("CancelActivity: %v", err)
	}
	retried, err := en.RetryActivity("gpu-jobs", next.Execution.WorkflowId, next.Execution.RunId, "retry", "z")
	if err != nil {
		t.Fatalf("RetryActivity: %v", err)
	}
	if retried.Status != activityStateScheduled || retried.Attempt != 2 {
		t.Fatalf("retried status=%s attempt=%d, want SCHEDULED / 2", retried.Status, retried.Attempt)
	}
}

func TestActivityControlsHTTP(t *testing.T) {
	_, h := httpFixture(t)
	code, _ := httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces", map[string]any{
		"namespaceInfo": map[string]any{"name": "gpu-jobs", "state": "NAMESPACE_STATE_REGISTERED"},
	})
	if code != 200 {
		t.Fatalf("register ns: %d", code)
	}
	code, _ = httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces/gpu-jobs/activities", map[string]any{
		"activityId":   "http-job-1",
		"runId":        "http-job-1",
		"activityType": map[string]string{"name": "hanzod.run"},
		"taskQueue":    "queue:gpu-node-1.p3",
		"priority":     25,
	})
	if code != 200 {
		t.Fatalf("start activity: %d", code)
	}

	code, body := httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces/gpu-jobs/activities/http-job-1/http-job-1/priority", map[string]any{
		"priority":  100,
		"taskQueue": "queue:gpu-node-1.p1",
		"reason":    "promote to p1",
	})
	if code != 200 || body["priority"] != float64(100) || body["taskQueue"] != "queue:gpu-node-1.p1" {
		t.Fatalf("priority update: code=%d body=%v", code, body)
	}

	code, body = httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces/gpu-jobs/activities/http-job-1/http-job-1/pause", map[string]any{"reason": "hold"})
	if code != 200 || body["status"] != activityStatePaused {
		t.Fatalf("pause: code=%d body=%v", code, body)
	}

	code, body = httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces/gpu-jobs/activities/http-job-1/http-job-1/resume", map[string]any{"reason": "go"})
	if code != 200 || body["status"] != activityStateScheduled {
		t.Fatalf("resume: code=%d body=%v", code, body)
	}

	code, _ = httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces/gpu-jobs/activities/http-job-1/http-job-1/cancel", map[string]any{"reason": "stop"})
	if code != 200 {
		t.Fatalf("cancel: %d", code)
	}

	code, body = httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces/gpu-jobs/activities/http-job-1/http-job-1/retry", map[string]any{"reason": "again"})
	if code != 200 || body["status"] != activityStateScheduled {
		t.Fatalf("retry: code=%d body=%v", code, body)
	}

	code, body = httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces/gpu-jobs/task-queues/worker:gpu-node-1/pause", map[string]any{"reason": "drain"})
	if code != 200 || body["paused"] != true {
		t.Fatalf("pause queue: code=%d body=%v", code, body)
	}
	code, body = httpDo(t, h, http.MethodGet, "/v1/tasks/namespaces/gpu-jobs/task-queues/paused", nil)
	if code != 200 {
		t.Fatalf("list paused queues: code=%d body=%v", code, body)
	}
	code, body = httpDo(t, h, http.MethodPost, "/v1/tasks/namespaces/gpu-jobs/task-queues/worker:gpu-node-1/resume", map[string]any{"reason": "resume"})
	if code != 200 || body["paused"] != false {
		t.Fatalf("resume queue: code=%d body=%v", code, body)
	}
}
