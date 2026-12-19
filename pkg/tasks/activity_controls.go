// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

func tqPauseKey(ns, taskQueue string) string {
	return fmt.Sprintf("tqpause/%s/%s", ns, taskQueue)
}

func tqPausePrefix(ns string) string {
	return fmt.Sprintf("tqpause/%s/", ns)
}

// workerNodeFromQueue extracts a worker node id from GPU task queue conventions:
// "gpu:<node>" or "queue:<node>.p1..p4" -> "<node>".
func workerNodeFromQueue(taskQueue string) string {
	if node, ok := strings.CutPrefix(taskQueue, "gpu:"); ok && node != "" {
		return strings.ToLower(node)
	}
	if rest, ok := strings.CutPrefix(taskQueue, "queue:"); ok && rest != "" {
		if dot := strings.LastIndex(rest, ".p"); dot > 0 {
			return strings.ToLower(rest[:dot])
		}
		return strings.ToLower(rest)
	}
	return ""
}

// isTaskQueuePaused reports whether claims on (ns, taskQueue) or by worker
// identity are currently paused. Pausing "worker:<node>" pauses every lane
// belonging to <node> (targeted gpu:<node>, priority queue:<node>.p1..p4, and
// claims made by identity=<node> on shared lanes).
func (e *engine) isTaskQueuePaused(ns, taskQueue, identity string) bool {
	ns = normalizeNamespace(ns)
	check := func(q string) bool {
		if q == "" {
			return false
		}
		var st TaskQueuePause
		ok, err := e.store.get(tqPauseKey(ns, q), &st)
		return err == nil && ok && st.Paused
	}
	if check(taskQueue) {
		return true
	}
	if node := workerNodeFromQueue(taskQueue); node != "" && check("worker:"+node) {
		return true
	}
	if id := strings.ToLower(strings.TrimSpace(identity)); id != "" && check("worker:"+id) {
		return true
	}
	return false
}

// IsTaskQueuePaused checks whether taskQueue in ns is paused.
func (e *engine) IsTaskQueuePaused(ns, taskQueue string) bool {
	return e.isTaskQueuePaused(ns, taskQueue, "")
}

// PauseTaskQueue persists operator pause/drain state for a task queue or worker
// node ("worker:<node>") in ns. Resuming wakes waiting claimers immediately.
func (e *engine) PauseTaskQueue(ns, taskQueue string, paused bool, reason, identity string) (*TaskQueuePause, error) {
	ns = normalizeNamespace(ns)
	taskQueue = strings.TrimSpace(taskQueue)
	if taskQueue == "" {
		return nil, fmt.Errorf("taskQueue required")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	st := &TaskQueuePause{
		Namespace: ns,
		TaskQueue: taskQueue,
		Paused:    paused,
		Reason:    reason,
		PausedBy:  identity,
		UpdatedAt: now,
	}
	key := tqPauseKey(ns, taskQueue)
	if paused {
		if err := e.store.put(key, st); err != nil {
			return nil, err
		}
		e.emit(Event{Kind: "task_queue.paused", Namespace: ns, Data: st})
		return st, nil
	}
	_ = e.store.del(key)
	e.emit(Event{Kind: "task_queue.resumed", Namespace: ns, Data: st})
	wake := func(q string) {
		e.actNotify.HandleWakeup(storepkg.ActivityWakeup{
			Principal: e.principal.String(),
			Namespace: ns,
			TaskQueue: q,
			Count:     1,
		})
	}
	if node, ok := strings.CutPrefix(taskQueue, "worker:"); ok && node != "" {
		wake("gpu:" + node)
		for _, tier := range []string{"p1", "p2", "p3", "p4"} {
			wake("queue:" + node + "." + tier)
		}
		wake("")
	} else {
		wake(taskQueue)
	}
	return st, nil
}

// ListPausedTaskQueues returns all currently paused task queues and worker nodes in ns.
func (e *engine) ListPausedTaskQueues(ns string) ([]TaskQueuePause, error) {
	ns = normalizeNamespace(ns)
	var out []TaskQueuePause
	err := e.store.list(tqPausePrefix(ns), func(_ string, body []byte) error {
		var st TaskQueuePause
		if json.Unmarshal(body, &st) == nil && st.Paused {
			out = append(out, st)
		}
		return nil
	})
	return out, err
}

// UpdateActivityPriority atomically changes an active or paused activity's
// priority (and optionally moves its taskQueue lane, e.g. queue:dgx.p3 -> queue:dgx.p1).
func (e *engine) UpdateActivityPriority(ns, activityID, runID string, priority int, taskQueue, reason, identity string) (*StandaloneActivity, error) {
	ns = normalizeNamespace(ns)
	taskQueue = strings.TrimSpace(taskQueue)
	updated, wakeup, err := e.store.be.mutateActivity(context.Background(), e.principal, ns, activityID, runID, func(rawAct []byte, q *storepkg.ActivityQueueEntry, now time.Time) (storepkg.ActivityMutationPlan, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if isActivityTerminal(a.Status) {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity terminal: status=%s", a.Status)
		}
		oldPriority := a.Priority
		oldQueue := a.TaskQueue
		a.Priority = priority
		if taskQueue != "" && a.Status != activityStateStarted {
			a.TaskQueue = taskQueue
		}
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_PRIORITY_UPDATED",
			Attributes: map[string]any{
				"oldPriority": oldPriority,
				"priority":    a.Priority,
				"oldQueue":    oldQueue,
				"taskQueue":   a.TaskQueue,
				"reason":      reason,
				"identity":    identity,
			},
		}
		actJSON, err := json.Marshal(a)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		histJSON, err := json.Marshal(ev)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		nowNs := now.UnixNano()
		schedNs := nowNs
		runAtNs := nowNs
		var leaseExpNs int64
		if q != nil {
			if q.ScheduledAtNs > 0 {
				schedNs = q.ScheduledAtNs
			}
			runAtNs = q.RunAtNs
			leaseExpNs = q.LeaseExpiresNs
		}
		entry := activityEntryFromDoc(e.principal, ns, &a, schedNs, runAtNs, leaseExpNs, nowNs)
		action := storepkg.ActivityQueueUpsert
		if a.Status == activityStatePaused {
			// Paused rows are not active-queue entries (ParseActivityQueueEntry skips them).
			action = storepkg.ActivityQueueDelete
			entry = storepkg.ActivityQueueEntry{}
		}
		var wk *storepkg.ActivityWakeup
		if a.Status == activityStateScheduled {
			wakeRunAt := int64(0)
			if runAtNs > nowNs {
				wakeRunAt = runAtNs
			}
			wk = &storepkg.ActivityWakeup{
				Principal: e.principal.String(),
				Namespace: ns,
				TaskQueue: entry.TaskQueue,
				RunAtNs:   wakeRunAt,
				Count:     1,
			}
		}
		return storepkg.ActivityMutationPlan{
			ActJSON:  actJSON,
			HistKey:  ahistKey(ns, activityID, runID, ev.EventId),
			HistJSON: histJSON,
			Action:   action,
			Entry:    entry,
			Wakeup:   wk,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	var out StandaloneActivity
	if err := json.Unmarshal(updated, &out); err != nil {
		return nil, err
	}
	e.emit(Event{Kind: "activity.priority_updated", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: &out})
	if wakeup != nil {
		e.actNotify.HandleWakeup(*wakeup)
	}
	return &out, nil
}

// PauseActivity suspends a SCHEDULED or STARTED activity without failing it or
// consuming a retry attempt. Claim indexes ignore PAUSED rows, and running
// workers receive ErrActivityPaused on their next heartbeat so they release GPU
// resources cleanly for other agents.
func (e *engine) PauseActivity(ns, activityID, runID, reason, identity string) (*StandaloneActivity, error) {
	ns = normalizeNamespace(ns)
	updated, _, err := e.store.be.mutateActivity(context.Background(), e.principal, ns, activityID, runID, func(rawAct []byte, q *storepkg.ActivityQueueEntry, now time.Time) (storepkg.ActivityMutationPlan, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if isActivityTerminal(a.Status) {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity terminal: status=%s", a.Status)
		}
		prevStatus := a.Status
		a.Status = activityStatePaused
		a.PausedAt = now.Format(time.RFC3339)
		a.PauseReason = reason
		a.PausedBy = identity
		a.Identity = ""
		a.LeaseExpiry = ""
		a.LeaseToken = ""
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: a.PausedAt,
			EventType: "ACTIVITY_TASK_PAUSED",
			Attributes: map[string]any{
				"previousStatus": prevStatus,
				"reason":         reason,
				"identity":       identity,
			},
		}
		actJSON, err := json.Marshal(a)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		histJSON, err := json.Marshal(ev)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		// Paused rows leave the active claim index; ResumeActivity re-inserts them.
		return storepkg.ActivityMutationPlan{
			ActJSON:  actJSON,
			HistKey:  ahistKey(ns, activityID, runID, ev.EventId),
			HistJSON: histJSON,
			Action:   storepkg.ActivityQueueDelete,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	var out StandaloneActivity
	if err := json.Unmarshal(updated, &out); err != nil {
		return nil, err
	}
	e.emit(Event{Kind: "activity.paused", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: &out})
	return &out, nil
}

// ResumeActivity returns a PAUSED activity to SCHEDULED and wakes waiting claimers.
func (e *engine) ResumeActivity(ns, activityID, runID, reason, identity string) (*StandaloneActivity, error) {
	ns = normalizeNamespace(ns)
	updated, wakeup, err := e.store.be.mutateActivity(context.Background(), e.principal, ns, activityID, runID, func(rawAct []byte, q *storepkg.ActivityQueueEntry, now time.Time) (storepkg.ActivityMutationPlan, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if isActivityTerminal(a.Status) {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity terminal: status=%s", a.Status)
		}
		if a.Status != activityStatePaused {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity conflict: status=%s is not paused", a.Status)
		}
		nowNs := now.UnixNano()
		a.Status = activityStateScheduled
		a.PausedAt = ""
		a.PauseReason = ""
		a.PausedBy = ""
		a.NotBefore = ""
		a.Identity = ""
		a.LeaseExpiry = ""
		a.LeaseToken = ""
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_RESUMED",
			Attributes: map[string]any{
				"reason":   reason,
				"identity": identity,
			},
		}
		actJSON, err := json.Marshal(a)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		histJSON, err := json.Marshal(ev)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		schedNs := nowNs
		if q != nil && q.ScheduledAtNs > 0 {
			schedNs = q.ScheduledAtNs
		}
		entry := activityEntryFromDoc(e.principal, ns, &a, schedNs, nowNs, 0, nowNs)
		return storepkg.ActivityMutationPlan{
			ActJSON:  actJSON,
			HistKey:  ahistKey(ns, activityID, runID, ev.EventId),
			HistJSON: histJSON,
			Action:   storepkg.ActivityQueueUpsert,
			Entry:    entry,
			Wakeup: &storepkg.ActivityWakeup{
				Principal: e.principal.String(),
				Namespace: ns,
				TaskQueue: entry.TaskQueue,
				Count:     1,
			},
		}, nil
	})
	if err != nil {
		return nil, err
	}
	var out StandaloneActivity
	if err := json.Unmarshal(updated, &out); err != nil {
		return nil, err
	}
	e.emit(Event{Kind: "activity.resumed", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: &out})
	if wakeup != nil {
		e.actNotify.HandleWakeup(*wakeup)
	}
	return &out, nil
}

// RetryActivity re-enqueues a FAILED or CANCELED activity for a fresh attempt,
// preserving its priority, taskQueue, and input.
func (e *engine) RetryActivity(ns, activityID, runID, reason, identity string) (*StandaloneActivity, error) {
	ns = normalizeNamespace(ns)
	updated, wakeup, err := e.store.be.mutateActivity(context.Background(), e.principal, ns, activityID, runID, func(rawAct []byte, _ *storepkg.ActivityQueueEntry, now time.Time) (storepkg.ActivityMutationPlan, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if a.Status != activityStateFailed && a.Status != activityStateCanceled {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity conflict: status=%s cannot be retried", a.Status)
		}
		nowNs := now.UnixNano()
		prevStatus := a.Status
		a.Status = activityStateScheduled
		a.Attempt++
		if a.MaximumAttempts > 0 && a.Attempt > a.MaximumAttempts {
			a.MaximumAttempts = a.Attempt
		}
		a.CloseTime = ""
		a.FailureCause = ""
		a.Result = nil
		a.Identity = ""
		a.LeaseExpiry = ""
		a.LeaseToken = ""
		a.NotBefore = ""
		a.PausedAt = ""
		a.PauseReason = ""
		a.PausedBy = ""
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_RETRIED",
			Attributes: map[string]any{
				"previousStatus": prevStatus,
				"attempt":        a.Attempt,
				"reason":         reason,
				"identity":       identity,
			},
		}
		actJSON, err := json.Marshal(a)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		histJSON, err := json.Marshal(ev)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		entry := activityEntryFromDoc(e.principal, ns, &a, nowNs, nowNs, 0, nowNs)
		return storepkg.ActivityMutationPlan{
			ActJSON:  actJSON,
			HistKey:  ahistKey(ns, activityID, runID, ev.EventId),
			HistJSON: histJSON,
			Action:   storepkg.ActivityQueueUpsert,
			Entry:    entry,
			Wakeup: &storepkg.ActivityWakeup{
				Principal: e.principal.String(),
				Namespace: ns,
				TaskQueue: entry.TaskQueue,
				Count:     1,
			},
		}, nil
	})
	if err != nil {
		return nil, err
	}
	var out StandaloneActivity
	if err := json.Unmarshal(updated, &out); err != nil {
		return nil, err
	}
	e.emit(Event{Kind: "activity.retried", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: &out})
	if wakeup != nil {
		e.actNotify.HandleWakeup(*wakeup)
	}
	return &out, nil
}
