// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

func (e *engine) startActivityOnceOpts(ns string, opts StartActivityOptions) (*StandaloneActivity, bool, error) {
	return e.startActivity(context.Background(), ns, "", opts)
}

// ErrActivityInPeer allows a host to report a conflict without returning
// the identity or payload of a job in a different namespace.
var ErrActivityInPeer = storepkg.ErrActivityInPeer

// StartActivityInPair gives the two namespaces one idempotency scope.
// Both submitting clients must use this operation. The caller supplies
// an activity ID and both the run and request IDs must match it.
func (v View) StartActivityInPair(ctx context.Context, ns, other string, opts StartActivityOptions) (*StandaloneActivity, error) {
	if ns == "" || other == "" || ns == other ||
		strings.ContainsAny(ns+other+opts.ActivityID, "/\x00") ||
		opts.ActivityID == "" || opts.RunID != opts.ActivityID || opts.RequestID != opts.ActivityID {
		return nil, errors.New("invalid activity namespace pair or idempotency key")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := v.en.requireActivityNamespace(ns); err != nil {
		return nil, err
	}
	a, _, err := v.en.startActivity(ctx, ns, other, opts)
	return a, err
}

func (e *engine) startActivity(ctx context.Context, ns, other string, opts StartActivityOptions) (*StandaloneActivity, bool, error) {
	if opts.Type.Name == "" {
		return nil, false, fmt.Errorf("activity type required")
	}
	if opts.ActivityID == "" {
		return nil, false, fmt.Errorf("activityId required")
	}
	runID := opts.RunID
	if runID == "" {
		runID = newRunId()
	}
	taskQueue := opts.TaskQueue
	if taskQueue == "" {
		taskQueue = "default"
	}
	maxAttempts := 0
	if opts.RetryPolicy != nil {
		maxAttempts = opts.RetryPolicy.MaximumAttempts
	}
	var hbNs int64
	if d, err := time.ParseDuration(opts.HeartbeatTimeout); err == nil && d > 0 {
		hbNs = d.Nanoseconds()
	}
	var idemKey string
	if opts.RequestID != "" {
		idemKey = fmt.Sprintf("aidem/%s/%s/%s", ns, opts.ActivityID, opts.RequestID)
	}

	var runAtNs int64
	res, err := e.store.be.enqueueActivity(ctx, e.principal, ns, idemKey, other, func(now time.Time) (storepkg.ActivityQueueEntry, string, []byte, string, []byte, []byte, error) {
		nowNs := now.UnixNano()
		notBeforeStr := ""
		runAtNs = nowNs
		if !opts.NotBefore.IsZero() && opts.NotBefore.After(now) {
			nb := opts.NotBefore.UTC()
			runAtNs = nb.UnixNano()
			notBeforeStr = nb.Format(time.RFC3339Nano)
		}
		a := StandaloneActivity{
			Execution:              ExecutionRef{WorkflowId: opts.ActivityID, RunId: runID},
			Type:                   opts.Type,
			TaskQueue:              taskQueue,
			Status:                 activityStateScheduled,
			StartTime:              now.Format(time.RFC3339),
			RetryPolicy:            opts.RetryPolicy,
			Input:                  opts.Input,
			Identity:               opts.Identity,
			Attempt:                1,
			MaximumAttempts:        maxAttempts,
			Priority:               opts.Priority,
			NotBefore:              notBeforeStr,
			ScheduleToCloseTimeout: opts.ScheduleToCloseTimeout,
			ScheduleToStartTimeout: opts.ScheduleToStartTimeout,
			StartToCloseTimeout:    opts.StartToCloseTimeout,
			HeartbeatTimeout:       opts.HeartbeatTimeout,
			ScheduleId:             opts.ScheduleID,
			HistoryLength:          1,
		}
		ev := &HistoryEvent{
			EventId:   1,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_SCHEDULED",
			Attributes: map[string]any{
				"activityType": opts.Type.Name,
				"taskQueue":    taskQueue,
				"input":        opts.Input,
				"identity":     opts.Identity,
			},
		}
		actJSON, err := json.Marshal(a)
		if err != nil {
			return storepkg.ActivityQueueEntry{}, "", nil, "", nil, nil, err
		}
		histJSON, err := json.Marshal(ev)
		if err != nil {
			return storepkg.ActivityQueueEntry{}, "", nil, "", nil, nil, err
		}
		var idemJSON []byte
		if idemKey != "" {
			idemJSON, err = json.Marshal(activityIdempotency{RunId: runID})
			if err != nil {
				return storepkg.ActivityQueueEntry{}, "", nil, "", nil, nil, err
			}
		}
		entry := storepkg.ActivityQueueEntry{
			Principal:     e.principal,
			Namespace:     ns,
			ActivityID:    opts.ActivityID,
			RunID:         runID,
			TaskQueue:     taskQueue,
			Status:        activityStateScheduled,
			Priority:      opts.Priority,
			ScheduledAtNs: nowNs,
			RunAtNs:       runAtNs,
			Attempt:       1,
			MaxAttempts:   maxAttempts,
			HeartbeatNs:   hbNs,
			UpdatedAtNs:   nowNs,
		}
		return entry, actKey(ns, opts.ActivityID, runID), actJSON, ahistKey(ns, opts.ActivityID, runID, 1), histJSON, idemJSON, nil
	})
	if err != nil {
		return nil, false, err
	}
	var out StandaloneActivity
	if err := json.Unmarshal(res.Value, &out); err != nil {
		return nil, false, err
	}
	if res.Created {
		e.emit(Event{Kind: "activity.scheduled", Namespace: ns, WorkflowID: out.Execution.WorkflowId, RunID: out.Execution.RunId, Data: &out})
		wakeup := storepkg.ActivityWakeup{
			Principal: e.principal.String(),
			Namespace: ns,
			TaskQueue: out.TaskQueue,
			Count:     1,
		}
		if runAtNs > res.NowNs {
			wakeup.RunAtNs = runAtNs
		}
		e.actNotify.HandleWakeup(wakeup)
	}
	return &out, res.Created, nil
}
