// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// Standalone activities are first-class records keyed by
// (ns, activityId, runId) under "act/" with their own history under
// "ahist/". Active (SCHEDULED and leased STARTED) rows are indexed in
// tasks_activity_queue so claiming, reaping, and next-due scheduling
// never scan tasks_kv.

const (
	activityStateScheduled = storepkg.ActivityStatusScheduled
	activityStateStarted   = storepkg.ActivityStatusStarted
	activityStatePaused    = storepkg.ActivityStatusPaused
	activityStateCompleted = storepkg.ActivityStatusCompleted
	activityStateFailed    = storepkg.ActivityStatusFailed
	activityStateCanceled  = storepkg.ActivityStatusCanceled
)

// ErrStaleLease is returned when a worker attempts to heartbeat, release,
// fail, or complete an activity using an outdated lease epoch/token, an
// expired lease, or a non-owning identity. Maps to HTTP 409 Conflict.
var ErrStaleLease = errors.New("activity conflict: stale lease")

// ErrActivityPaused is returned when a worker heartbeats an activity that an
// operator paused. Maps to HTTP 409 Conflict so workers yield GPU resources
// cleanly without burning a retry attempt.
var ErrActivityPaused = errors.New("activity conflict: paused")

// activityIdempotency stores the runId previously associated with
// (activityId, requestId) so retried StartActivity calls converge.
type activityIdempotency struct {
	RunId string `json:"runId"`
}

// StartActivityOptions configures optional scheduling parameters such as
// priority and deferred NotBefore.
type StartActivityOptions struct {
	ScheduleID             string
	ActivityID             string
	RunID                  string
	Type                   TypeRef
	TaskQueue              string
	Input                  any
	RetryPolicy            *RetryPolicy
	Priority               int
	NotBefore              time.Time
	ScheduleToCloseTimeout string
	ScheduleToStartTimeout string
	StartToCloseTimeout    string
	HeartbeatTimeout       string
	Identity               string
	RequestID              string
}

// StartActivity persists a standalone activity in SCHEDULED state and
// appends ACTIVITY_TASK_SCHEDULED to its history. Idempotent on
// requestID: a second call returns the prior activity unchanged.
func (e *engine) StartActivity(ns, activityID, runID string, typ TypeRef, taskQueue string, input any, retry *RetryPolicy, scheduleToClose, scheduleToStart, startToClose, heartbeat string, identity, requestID string) (*StandaloneActivity, error) {
	return e.StartActivityWithOptions(ns, StartActivityOptions{
		ActivityID:             activityID,
		RunID:                  runID,
		Type:                   typ,
		TaskQueue:              taskQueue,
		Input:                  input,
		RetryPolicy:            retry,
		ScheduleToCloseTimeout: scheduleToClose,
		ScheduleToStartTimeout: scheduleToStart,
		StartToCloseTimeout:    startToClose,
		HeartbeatTimeout:       heartbeat,
		Identity:               identity,
		RequestID:              requestID,
	})
}

// requireActivityNamespace ensures the default namespace exists when callers
// omit a namespace (org-scoped flat /v1/tasks/activities), while still
// requiring explicit registration for named custom lanes such as "gpu-jobs"
// (so enqueuing into an unlinked GPU lane refuses with "not registered").
func (e *engine) requireActivityNamespace(ns string) (string, error) {
	ns = normalizeNamespace(ns)
	if ns == defaultNamespace {
		if _, err := e.namespace(ns); err != nil {
			return "", err
		}
		return ns, nil
	}
	if _, ok, _ := e.DescribeNamespace(ns); !ok {
		return "", fmt.Errorf("namespace %q not registered", ns)
	}
	return ns, nil
}

// StartActivityWithOptions persists a standalone activity with optional
// priority and deferred NotBefore scheduling.
func (e *engine) StartActivityWithOptions(ns string, opts StartActivityOptions) (*StandaloneActivity, error) {
	ns, err := e.requireActivityNamespace(ns)
	if err != nil {
		return nil, err
	}
	a, _, err := e.startActivityOnceOpts(ns, opts)
	return a, err
}

// startActivityOnce is StartActivity that also reports whether this call
// created the activity (false when requestID hit an existing record) and
// optionally stamps the originating scheduleId.
func (e *engine) startActivityOnce(ns, scheduleID, activityID, runID string, typ TypeRef, taskQueue string, input any, retry *RetryPolicy, scheduleToClose, scheduleToStart, startToClose, heartbeat string, identity, requestID string) (*StandaloneActivity, bool, error) {
	return e.startActivityOnceOpts(ns, StartActivityOptions{
		ScheduleID:             scheduleID,
		ActivityID:             activityID,
		RunID:                  runID,
		Type:                   typ,
		TaskQueue:              taskQueue,
		Input:                  input,
		RetryPolicy:            retry,
		ScheduleToCloseTimeout: scheduleToClose,
		ScheduleToStartTimeout: scheduleToStart,
		StartToCloseTimeout:    startToClose,
		HeartbeatTimeout:       heartbeat,
		Identity:               identity,
		RequestID:              requestID,
	})
}

func (e *engine) startActivityOnceOpts(ns string, opts StartActivityOptions) (*StandaloneActivity, bool, error) {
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
	res, err := e.store.be.enqueueActivity(context.Background(), e.principal, ns, idemKey, func(now time.Time) (storepkg.ActivityQueueEntry, string, []byte, string, []byte, []byte, error) {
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

// defaultLeaseTTL bounds how long a claimed activity may go without a
// heartbeat before the reaper reclaims it, when neither the activity's
// HeartbeatTimeout nor the claim's lease say otherwise.
const defaultLeaseTTL = 60 * time.Second

// activityLeaseTTL derives the lease window for a claimed activity: its own
// HeartbeatTimeout (the job author's heartbeat SLA doubles as the claim
// lease) if set, else the worker-supplied fallback, else defaultLeaseTTL.
func activityLeaseTTL(a *StandaloneActivity, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(a.HeartbeatTimeout); err == nil && d > 0 {
		return d
	}
	if fallback > 0 {
		return fallback
	}
	return defaultLeaseTTL
}

func formatLeaseExpiry(now time.Time, ttl time.Duration) (string, int64) {
	exp := now.UTC().Add(ttl)
	if ttl < time.Second {
		return exp.Format(time.RFC3339Nano), exp.UnixNano()
	}
	return exp.Format(time.RFC3339), exp.UnixNano()
}

func formatNotBefore(now time.Time, d time.Duration) string {
	if d <= 0 {
		return ""
	}
	target := now.UTC().Add(d)
	if d < time.Second {
		return target.Format(time.RFC3339Nano)
	}
	return target.Format(time.RFC3339)
}

func ahistKey(ns, activityID, runID string, eventID int64) string {
	return fmt.Sprintf("ahist/%s/%s/%s/%020d", ns, activityID, runID, eventID)
}

func activityEntryFromDoc(p Principal, ns string, a *StandaloneActivity, schedNs, runAtNs, leaseExpiresNs, nowNs int64) storepkg.ActivityQueueEntry {
	var hbNs int64
	if d, err := time.ParseDuration(a.HeartbeatTimeout); err == nil && d > 0 {
		hbNs = d.Nanoseconds()
	}
	tq := a.TaskQueue
	if tq == "" {
		tq = "default"
	}
	if schedNs <= 0 {
		if t, err := time.Parse(time.RFC3339Nano, a.StartTime); err == nil {
			schedNs = t.UTC().UnixNano()
		} else {
			schedNs = nowNs
		}
	}
	return storepkg.ActivityQueueEntry{
		Principal:      p,
		Namespace:      ns,
		ActivityID:     a.Execution.WorkflowId,
		RunID:          a.Execution.RunId,
		TaskQueue:      tq,
		Status:         a.Status,
		Priority:       a.Priority,
		ScheduledAtNs:  schedNs,
		RunAtNs:        runAtNs,
		LeaseExpiresNs: leaseExpiresNs,
		LeaseEpoch:     a.LeaseEpoch,
		LeaseToken:     a.LeaseToken,
		Identity:       a.Identity,
		Attempt:        a.Attempt,
		MaxAttempts:    a.MaximumAttempts,
		HeartbeatNs:    hbNs,
		UpdatedAtNs:    nowNs,
	}
}

func reapActivityMutator(p Principal, ns string, rawAct []byte, now time.Time) (storepkg.ActivityReapPlan, error) {
	var a StandaloneActivity
	if err := json.Unmarshal(rawAct, &a); err != nil {
		return storepkg.ActivityReapPlan{}, err
	}
	nowNs := now.UnixNano()
	wf, run := a.Execution.WorkflowId, a.Execution.RunId
	a.HistoryLength++
	if a.MaximumAttempts > 0 && a.Attempt >= a.MaximumAttempts {
		const cause = "lease expired: worker unresponsive"
		a.Status = activityStateFailed
		a.CloseTime = now.Format(time.RFC3339)
		a.FailureCause = cause
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_FAILED",
			Attributes: map[string]any{
				"cause":    cause,
				"identity": "reaper",
			},
		}
		actJSON, err := json.Marshal(a)
		if err != nil {
			return storepkg.ActivityReapPlan{}, err
		}
		histJSON, err := json.Marshal(ev)
		if err != nil {
			return storepkg.ActivityReapPlan{}, err
		}
		return storepkg.ActivityReapPlan{
			Failed:   true,
			Cause:    cause,
			ActJSON:  actJSON,
			HistKey:  ahistKey(ns, wf, run, ev.EventId),
			HistJSON: histJSON,
		}, nil
	}

	a.Status = activityStateScheduled
	a.Attempt++
	a.Identity = ""
	a.LeaseExpiry = ""
	a.LeaseToken = ""
	a.NotBefore = ""
	ev := &HistoryEvent{
		EventId:   a.HistoryLength,
		EventTime: now.Format(time.RFC3339),
		EventType: "ACTIVITY_TASK_TIMED_OUT",
		Attributes: map[string]any{
			"reason":  "lease expired",
			"attempt": a.Attempt,
		},
	}
	actJSON, err := json.Marshal(a)
	if err != nil {
		return storepkg.ActivityReapPlan{}, err
	}
	histJSON, err := json.Marshal(ev)
	if err != nil {
		return storepkg.ActivityReapPlan{}, err
	}
	schedNs := int64(0)
	if t, err := time.Parse(time.RFC3339Nano, a.StartTime); err == nil {
		schedNs = t.UTC().UnixNano()
	} else {
		schedNs = nowNs
	}
	entry := activityEntryFromDoc(p, ns, &a, schedNs, schedNs, 0, nowNs)
	return storepkg.ActivityReapPlan{
		Failed:   false,
		ActJSON:  actJSON,
		HistKey:  ahistKey(ns, wf, run, ev.EventId),
		HistJSON: histJSON,
		Entry:    entry,
	}, nil
}

func buildClaimMutator(ns, identity string, lease time.Duration) storepkg.ActivityClaimMutator {
	return func(rawAct []byte, newEpoch int64, newToken string, now time.Time) ([]byte, string, []byte, int64, int64, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return nil, "", nil, 0, 0, err
		}
		ttl := activityLeaseTTL(&a, lease)
		leaseStr, leaseExpNs := formatLeaseExpiry(now, ttl)
		a.Status = activityStateStarted
		a.Identity = identity
		a.NotBefore = ""
		a.LastHeartbeatTime = now.Format(time.RFC3339)
		a.LeaseExpiry = leaseStr
		a.LeaseEpoch = newEpoch
		a.LeaseToken = newToken
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_STARTED",
			Attributes: map[string]any{
				"identity":    identity,
				"attempt":     a.Attempt,
				"leaseExpiry": a.LeaseExpiry,
				"leaseEpoch":  a.LeaseEpoch,
			},
		}
		actJSON, err := json.Marshal(a)
		if err != nil {
			return nil, "", nil, 0, 0, err
		}
		histJSON, err := json.Marshal(ev)
		if err != nil {
			return nil, "", nil, 0, 0, err
		}
		var hbNs int64
		if d, err := time.ParseDuration(a.HeartbeatTimeout); err == nil && d > 0 {
			hbNs = d.Nanoseconds()
		}
		return actJSON, ahistKey(ns, a.Execution.WorkflowId, a.Execution.RunId, ev.EventId), histJSON, leaseExpNs, hbNs, nil
	}
}

func (e *engine) emitReapedEvents(events []storepkg.ActivityReapedEvent, notifyLocal bool) {
	for _, r := range events {
		oe := e.As(r.Principal)
		var a StandaloneActivity
		if json.Unmarshal(r.Value, &a) != nil {
			continue
		}
		if r.Failed {
			oe.emit(Event{Kind: "activity.failed", Namespace: r.Namespace, WorkflowID: r.ActivityID, RunID: r.RunID, Data: &a})
			oe.recordFailure(standaloneFailureIdentity(r.Namespace, &a), false, r.Cause)
		} else {
			oe.emit(Event{Kind: "activity.timedout", Namespace: r.Namespace, WorkflowID: r.ActivityID, RunID: r.RunID, Data: &a})
			if notifyLocal {
				e.actNotify.HandleWakeup(storepkg.ActivityWakeup{
					Principal: r.Principal.String(),
					Namespace: r.Namespace,
					TaskQueue: r.TaskQueue,
					Count:     1,
				})
			}
		}
	}
}

// ClaimNextActivity atomically claims the highest-priority oldest eligible
// SCHEDULED activity in ns matching taskQueue (empty ⇒ any queue) for worker
// `identity`, transitioning it SCHEDULED→STARTED under a fenced lease
// (LeaseEpoch + LeaseToken). Uses composite DB indexes with
// FOR UPDATE SKIP LOCKED on PostgreSQL and a bounded atomic transaction on
// SQLite — zero full activity table scans and zero global claim locks.
func (e *engine) ClaimNextActivity(ns, taskQueue, identity string, lease time.Duration) (*StandaloneActivity, bool, error) {
	ns, err := e.requireActivityNamespace(ns)
	if err != nil {
		return nil, false, err
	}
	a, ok, _, err := e.claimNextActivityOnce(context.Background(), ns, taskQueue, identity, lease)
	return a, ok, err
}

func (e *engine) claimNextActivityOnce(ctx context.Context, ns, taskQueue, identity string, lease time.Duration) (*StandaloneActivity, bool, time.Duration, error) {
	if e.isTaskQueuePaused(ns, taskQueue, identity) {
		return nil, false, 0, nil
	}
	res, err := e.store.be.claimActivity(
		ctx,
		e.principal,
		ns,
		taskQueue,
		identity,
		16,
		reapActivityMutator,
		buildClaimMutator(ns, identity, lease),
	)
	if err != nil {
		return nil, false, 0, err
	}
	return e.claimed(ns, lease, res)
}

// claimed tells the events and the waiters what a claim of the store did, and answers
// the activity it took, or when to look again.
func (e *engine) claimed(ns string, lease time.Duration, res storepkg.ActivityClaimResult) (*StandaloneActivity, bool, time.Duration, error) {
	if len(res.Reaped) > 0 {
		// Reaped rows other than the one we claimed (if any) notify peer waiters.
		var others []storepkg.ActivityReapedEvent
		for _, r := range res.Reaped {
			if res.Found && !r.Failed && r.ActivityID == res.ActivityID && r.RunID == res.RunID {
				oe := e.As(r.Principal)
				var ra StandaloneActivity
				if json.Unmarshal(r.Value, &ra) == nil {
					oe.emit(Event{Kind: "activity.timedout", Namespace: r.Namespace, WorkflowID: r.ActivityID, RunID: r.RunID, Data: &ra})
				}
				continue
			}
			others = append(others, r)
		}
		e.emitReapedEvents(others, true)
	}
	if !res.Found {
		var nextDue time.Duration
		if res.NextDueNs > 0 {
			d := time.Duration(res.NextDueNs - res.NowNs)
			if d <= 0 {
				d = time.Millisecond
			}
			nextDue = d
		}
		return nil, false, nextDue, nil
	}
	var out StandaloneActivity
	if err := json.Unmarshal(res.Value, &out); err != nil {
		return nil, false, 0, err
	}
	e.emit(Event{Kind: "activity.started", Namespace: ns, WorkflowID: out.Execution.WorkflowId, RunID: out.Execution.RunId, Data: &out})
	// Arm any waiting peer's shared next-due timer for this lease's expiry so
	// an abandoned lease is reclaimed immediately at expiry without polling.
	if ttl := activityLeaseTTL(&out, lease); ttl > 0 {
		e.actNotify.ScheduleDue(e.principal.String(), ns, out.TaskQueue, ttl)
		if out.TaskQueue != "" {
			e.actNotify.ScheduleDue(e.principal.String(), ns, "", ttl)
		}
		e.actNotify.ScheduleDue(fairPrincipalKey, ns, out.TaskQueue, ttl)
		e.actNotify.ScheduleDue(fairPrincipalKey, ns, "", ttl)
	}
	return &out, true, 0, nil
}

// isSharedWithoutHealthyListen reports whether this engine shares a database
// across replicas without an active PostgreSQL LISTEN connection (e.g.
// multi-replica SQLite or PG during transient LISTEN reconnect). Only in that
// degraded case does ClaimNextActivityWait arm a bounded fallback wakeup timer.
func (e *engine) isSharedWithoutHealthyListen() bool {
	if !e.cl.shared() || e.store.shared == nil {
		return false
	}
	if e.store.shared.Postgres() {
		return !e.store.shared.ListenHealthy()
	}
	return true
}

// firstFallback is how soon a waiting worker looks again without a listener. The wait
// doubles to a second and starts over only once the listener is back: the look itself
// is no sign of work.
const firstFallback = 250 * time.Millisecond

// A claim looks at the first readyWindow ready activities for one that fits, and
// further back, to readyMost, while none of a full window did.
const (
	readyWindow = 256
	readyMost   = 4096
)

// claimFittingActivityOnce claims the first ready activity fits says yes to. Expired
// leases are reaped first, as every claim does, so an abandoned activity is among the
// ready ones.
func (e *engine) claimFittingActivityOnce(ctx context.Context, ns, taskQueue, identity string, lease time.Duration, fits func(*StandaloneActivity) bool) (*StandaloneActivity, bool, time.Duration, error) {
	reaped, err := e.store.be.reapExpiredActivities(ctx, e.principal, ns, taskQueue, 16, reapActivityMutator)
	if err != nil {
		return nil, false, 0, err
	}
	e.emitReapedEvents(reaped, true)
	// A wider look starts at the head again: what others took in between moves the rest
	// forward, so a look that went on from a position could step over one that fits.
	passed := map[storepkg.ActivityRef]bool{}
	for window := readyWindow; ; window = min(4*window, readyMost) {
		ready, nextDueNs, nowNs, err := e.store.be.readyActivities(ctx, e.principal, ns, taskQueue, window)
		if err != nil {
			return nil, false, 0, err
		}
		for _, r := range ready {
			if passed[r.ActivityRef] {
				continue
			}
			passed[r.ActivityRef] = true
			var a StandaloneActivity
			if err := json.Unmarshal(r.Value, &a); err != nil {
				return nil, false, 0, err
			}
			if !fits(&a) {
				continue
			}
			res, err := e.store.be.claimActivityRef(ctx, e.principal, ns, taskQueue, identity, r.ActivityRef, 1, reapActivityMutator, buildClaimMutator(ns, identity, lease))
			if err != nil {
				return nil, false, 0, err
			}
			got, ok, _, err := e.claimed(ns, lease, res)
			if err != nil || ok {
				return got, ok, 0, err
			}
			// Another worker was faster. The next one may still be there.
		}
		if len(ready) == window && window < readyMost {
			continue
		}
		var nextDue time.Duration
		if nextDueNs > 0 {
			nextDue = max(time.Duration(nextDueNs-nowNs), time.Millisecond)
		}
		return nil, false, nextDue, nil
	}
}

// ClaimNextActivityWait claims immediately when work is ready; otherwise, when
// wait > 0 (clamped to 60s), registers a targeted waiter ahead of the indexed
// DB probe and sleeps until an event-driven wakeup (in-process notifier or
// PostgreSQL LISTEN/NOTIFY) or the exact next-due timestamp (deferred NotBefore
// or active lease expiry). Idle workers issue ZERO continuous DB queries.
func (e *engine) ClaimNextActivityWait(ctx context.Context, ns, taskQueue, identity string, lease, wait time.Duration) (*StandaloneActivity, bool, error) {
	if wait <= 0 {
		return e.ClaimNextActivity(normalizeNamespace(ns), taskQueue, identity, lease)
	}
	return e.ClaimFittingActivityWait(ctx, ns, taskQueue, identity, lease, wait, nil)
}

// ClaimFittingActivityWait is ClaimNextActivityWait for a worker that may not take
// every activity of the queue. fits is asked before an activity is claimed, in claim
// order, outside any transaction: one it says no to is passed over and stays exactly
// as it was, ready for a worker that can take it. A nil fits takes the first.
func (e *engine) ClaimFittingActivityWait(ctx context.Context, ns, taskQueue, identity string, lease, wait time.Duration, fits func(*StandaloneActivity) bool) (*StandaloneActivity, bool, error) {
	ns, err := e.requireActivityNamespace(normalizeNamespace(ns))
	if err != nil {
		return nil, false, err
	}
	claim := func() (*StandaloneActivity, bool, time.Duration, error) {
		if fits == nil {
			return e.claimNextActivityOnce(ctx, ns, taskQueue, identity, lease)
		}
		return e.claimFittingActivityOnce(ctx, ns, taskQueue, identity, lease, fits)
	}
	if wait <= 0 {
		a, ok, _, err := claim()
		return a, ok, err
	}
	if wait > 60*time.Second {
		wait = 60 * time.Second
	}

	e.ensureActivityListener()
	pStr := e.principal.String()
	w, err := e.actNotify.Register(pStr, ns, taskQueue)
	if err != nil {
		return nil, false, err
	}
	defer e.actNotify.Unregister(w)

	a, ok, nextDue, err := claim()
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, nil
		}
		return nil, false, err
	}
	if ok {
		return a, true, nil
	}
	if nextDue > 0 && nextDue < wait {
		e.actNotify.ScheduleDue(pStr, ns, taskQueue, nextDue)
	}

	deadlineTimer := time.NewTimer(wait)
	defer deadlineTimer.Stop()

	wokenOnce := false
	fallbackDelay := firstFallback

	for {
		if e.isSharedWithoutHealthyListen() {
			e.actNotify.ScheduleDue(pStr, ns, taskQueue, fallbackDelay)
			fallbackDelay = min(fallbackDelay*2, time.Second)
		} else {
			fallbackDelay = firstFallback
		}
		select {
		case <-ctx.Done():
			return nil, false, nil
		case <-deadlineTimer.C:
			// Missed-notification safety net: if shared across replicas and no
			// wakeup arrived during the entire wait window, perform one final
			// authoritative indexed check before returning empty.
			if e.cl.shared() && !wokenOnce {
				a, ok, _, err = claim()
				if err != nil && ctx.Err() != nil {
					return nil, false, nil
				}
				return a, ok, err
			}
			return nil, false, nil
		case <-w.ch:
			wokenOnce = true
			a, ok, nextDue, err = claim()
			if err != nil {
				if ctx.Err() != nil {
					return nil, false, nil
				}
				return nil, false, err
			}
			if ok {
				// Cascade 1 wakeup to a peer waiter in case multiple tasks
				// matured at the same timestamp or NOTIFYs coalesced.
				e.actNotify.CascadeWake(pStr, ns, taskQueue)
				return a, true, nil
			}
			if nextDue > 0 {
				e.actNotify.ScheduleDue(pStr, ns, taskQueue, nextDue)
			}
			if fits != nil {
				e.actNotify.PassWake(w)
			}
		}
	}
}

// ClaimNextActivityFair claims the next eligible activity across all tenants
// in ns matching taskQueue (empty ⇒ any queue) using strict priority ordering
// combined with per-tenant fair scheduling (least-active in-flight count +
// round-robin last-served order). Returns the owning tenant alongside the
// claimed activity.
func (e *engine) ClaimNextActivityFair(ctx context.Context, ns, taskQueue, identity string, lease, wait time.Duration) (Principal, *StandaloneActivity, bool, error) {
	ns = normalizeNamespace(ns)
	if wait > 60*time.Second {
		wait = 60 * time.Second
	}
	var w *activityWaiter
	if wait > 0 {
		var err error
		w, err = e.actNotify.Register(fairPrincipalKey, ns, taskQueue)
		if err != nil {
			return Principal{}, nil, false, err
		}
		defer e.actNotify.Unregister(w)
	}

	p, a, ok, nextDue, err := e.claimNextActivityFairOnce(ctx, ns, taskQueue, identity, lease)
	if err != nil {
		if ctx.Err() != nil {
			return Principal{}, nil, false, nil
		}
		return Principal{}, nil, false, err
	}
	if ok || wait <= 0 {
		return p, a, ok, nil
	}
	if nextDue > 0 && nextDue < wait {
		e.actNotify.ScheduleDue(fairPrincipalKey, ns, taskQueue, nextDue)
	}

	deadlineTimer := time.NewTimer(wait)
	defer deadlineTimer.Stop()
	wokenOnce := false
	fallbackDelay := firstFallback

	for {
		if e.isSharedWithoutHealthyListen() {
			e.actNotify.ScheduleDue(fairPrincipalKey, ns, taskQueue, fallbackDelay)
			fallbackDelay = min(fallbackDelay*2, time.Second)
		} else {
			fallbackDelay = firstFallback
		}
		select {
		case <-ctx.Done():
			return Principal{}, nil, false, nil
		case <-deadlineTimer.C:
			if e.cl.shared() && !wokenOnce {
				p, a, ok, _, err = e.claimNextActivityFairOnce(ctx, ns, taskQueue, identity, lease)
				if err != nil && ctx.Err() != nil {
					return Principal{}, nil, false, nil
				}
				return p, a, ok, err
			}
			return Principal{}, nil, false, nil
		case <-w.ch:
			wokenOnce = true
			p, a, ok, nextDue, err = e.claimNextActivityFairOnce(ctx, ns, taskQueue, identity, lease)
			if err != nil {
				if ctx.Err() != nil {
					return Principal{}, nil, false, nil
				}
				return Principal{}, nil, false, err
			}
			if ok {
				e.actNotify.CascadeWake(fairPrincipalKey, ns, taskQueue)
				return p, a, true, nil
			}
			if nextDue > 0 {
				e.actNotify.ScheduleDue(fairPrincipalKey, ns, taskQueue, nextDue)
			}
		}
	}
}

func (e *engine) claimNextActivityFairOnce(ctx context.Context, ns, taskQueue, identity string, lease time.Duration) (Principal, *StandaloneActivity, bool, time.Duration, error) {
	// Reap any expired leases globally first (bounded) so stranded work across
	// tenants becomes eligible for fair claiming.
	if reaped, err := e.store.be.reapExpiredActivitiesGlobal(ctx, 16, reapActivityMutator); err == nil && len(reaped) > 0 {
		e.emitReapedEvents(reaped, false)
	}
	candidates, nextDueNs, nowNs, err := e.store.be.readyTenants(ctx, ns, taskQueue)
	if err != nil {
		return Principal{}, nil, false, 0, err
	}
	if len(candidates) == 0 {
		var d time.Duration
		if nextDueNs > 0 {
			d = time.Duration(nextDueNs - nowNs)
			if d <= 0 {
				d = time.Millisecond
			}
		}
		return Principal{}, nil, false, d, nil
	}
	e.fair.sortCandidates(ns, taskQueue, candidates)
	for _, c := range candidates {
		oe := e.As(c.Principal)
		a, ok, _, err := oe.claimNextActivityOnce(ctx, ns, taskQueue, identity, lease)
		if err != nil {
			return Principal{}, nil, false, 0, err
		}
		if ok {
			e.fair.markServed(ns, taskQueue, c.Principal)
			return c.Principal, a, true, 0, nil
		}
	}
	return Principal{}, nil, false, 0, nil
}

// reapExpiredLeases reaps expired STARTED activity leases in ns using the
// partial lease index (bounded batch, zero full table scans).
func (e *engine) reapExpiredLeases(ns string) error {
	events, err := e.store.be.reapExpiredActivities(
		context.Background(),
		e.principal,
		ns,
		"",
		256,
		reapActivityMutator,
	)
	if err != nil {
		return err
	}
	e.emitReapedEvents(events, true)
	return nil
}

// reapExpiredLeasesGlobal reaps expired STARTED activity leases across ALL
// tenants and namespaces in a single indexed bounded query.
func (e *engine) reapExpiredLeasesGlobal() error {
	events, err := e.store.be.reapExpiredActivitiesGlobal(
		context.Background(),
		256,
		reapActivityMutator,
	)
	if err != nil {
		return err
	}
	e.emitReapedEvents(events, true)
	return nil
}

// ListActivities returns standalone activities in ns. cursor is the
// activityId+runId from the previous page; pageSize<=0 → 100.
func (e *engine) ListActivities(ns, cursor string, pageSize int) ([]StandaloneActivity, string, error) {
	ns = normalizeNamespace(ns)
	if pageSize <= 0 {
		pageSize = 100
	}
	rows, err := listInto[StandaloneActivity](e.store, fmt.Sprintf("act/%s/", ns))
	if err != nil {
		return nil, "", err
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Execution.WorkflowId == rows[j].Execution.WorkflowId {
			return rows[i].Execution.RunId < rows[j].Execution.RunId
		}
		return rows[i].Execution.WorkflowId < rows[j].Execution.WorkflowId
	})
	start := 0
	if cursor != "" {
		for i := range rows {
			k := rows[i].Execution.WorkflowId + "|" + rows[i].Execution.RunId
			if k == cursor {
				start = i + 1
				break
			}
		}
	}
	end := start + pageSize
	if end > len(rows) {
		end = len(rows)
	}
	page := rows[start:end]
	next := ""
	if end < len(rows) && len(page) > 0 {
		last := page[len(page)-1]
		next = last.Execution.WorkflowId + "|" + last.Execution.RunId
	}
	return page, next, nil
}

// DescribeActivity returns the activity record at (ns, activityId, runId).
func (e *engine) DescribeActivity(ns, activityID, runID string) (*StandaloneActivity, bool, error) {
	ns = normalizeNamespace(ns)
	var a StandaloneActivity
	ok, err := e.store.get(actKey(ns, activityID, runID), &a)
	if !ok {
		return nil, false, err
	}
	return &a, true, err
}

// WaitActivity blocks until the standalone activity (ns, activityID, runID)
// reaches a terminal state (COMPLETED, FAILED, CANCELED) or ctx expires, using
// event-driven broker delivery (and PostgreSQL NOTIFY across replicas) with zero
// polling.
func (e *engine) WaitActivity(ctx context.Context, ns, activityID, runID string) (*StandaloneActivity, error) {
	ns = normalizeNamespace(ns)
	subID, ch := e.broker.subscribe()
	defer e.broker.unsubscribe(subID)

	a, ok, err := e.DescribeActivity(ns, activityID, runID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("activity %s/%s not found", activityID, runID)
	}
	if isActivityTerminal(a.Status) {
		return a, nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case ev, open := <-ch:
			if !open {
				return nil, context.Canceled
			}
			if ev.OrgID != e.principal.Org || ev.Namespace != ns || ev.WorkflowID != activityID || ev.RunID != runID {
				continue
			}
			switch ev.Kind {
			case "activity.completed", "activity.failed", "activity.canceled":
				a, ok, err = e.DescribeActivity(ns, activityID, runID)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, fmt.Errorf("activity %s/%s not found", activityID, runID)
				}
				if isActivityTerminal(a.Status) {
					return a, nil
				}
			}
		}
	}
}

// actOpenKey names legacy KV open-activity index entries so retention purges
// clean up any pre-SQL-queue actopen/ rows.
func actOpenKey(ns, activityID, runID string) string {
	return fmt.Sprintf("actopen/%s/%s/%s", ns, activityID, runID)
}

type leaseFence struct {
	identity   string
	leaseEpoch int64
	leaseToken string
}

func checkLeaseFence(a *StandaloneActivity, q *storepkg.ActivityQueueEntry, f leaseFence, now time.Time) error {
	curEpoch := a.LeaseEpoch
	curToken := a.LeaseToken
	var leaseExpNs int64
	if q != nil {
		if q.LeaseEpoch > curEpoch {
			curEpoch = q.LeaseEpoch
		}
		if q.LeaseToken != "" {
			curToken = q.LeaseToken
		}
		leaseExpNs = q.LeaseExpiresNs
	}
	explicit := f.leaseEpoch > 0 || f.leaseToken != ""
	if explicit {
		if a.Status != activityStateStarted {
			return fmt.Errorf("%w: status=%s", ErrStaleLease, a.Status)
		}
		if f.leaseEpoch > 0 && curEpoch != f.leaseEpoch {
			return fmt.Errorf("%w: epoch=%d want=%d", ErrStaleLease, f.leaseEpoch, curEpoch)
		}
		if f.leaseToken != "" && curToken != f.leaseToken {
			return fmt.Errorf("%w: token mismatch", ErrStaleLease)
		}
		if f.identity != "" && a.Identity != "" && a.Identity != f.identity {
			return fmt.Errorf("%w: claimed by %q, caller %q", ErrStaleLease, a.Identity, f.identity)
		}
		if leaseExpNs > 0 && now.UnixNano() > leaseExpNs {
			return fmt.Errorf("%w: lease expired", ErrStaleLease)
		}
		return nil
	}
	// Implicit identity fencing on claimed activities: reject mismatched workers
	// (preserving system "reaper" and unclaimed direct transitions).
	if curEpoch > 0 && a.Status == activityStateStarted && f.identity != "" && f.identity != "reaper" && a.Identity != "" && a.Identity != f.identity {
		return fmt.Errorf("%w: claimed by %q, caller %q", ErrStaleLease, a.Identity, f.identity)
	}
	return nil
}

// CancelActivity transitions the activity to CANCELED. Rejected if the
// activity is already in a terminal state.
func (e *engine) CancelActivity(ns, activityID, runID, reason, identity string) error {
	return e.activityTerminalFenced(ns, activityID, runID, activityStateCanceled, "ACTIVITY_TASK_CANCELED", "activity.canceled", map[string]any{
		"reason":   reason,
		"identity": identity,
	}, "", "", leaseFence{})
}

// CompleteActivity transitions the activity to COMPLETED with a result.
func (e *engine) CompleteActivity(ns, activityID, runID string, result any, identity string) error {
	return e.CompleteActivityFenced(ns, activityID, runID, result, identity, 0, "")
}

// CompleteActivityFenced transitions the activity to COMPLETED after verifying
// lease fencing (leaseEpoch/leaseToken/identity/expiry) atomically in the store.
func (e *engine) CompleteActivityFenced(ns, activityID, runID string, result any, identity string, leaseEpoch int64, leaseToken string) error {
	return e.activityTerminalFenced(ns, activityID, runID, activityStateCompleted, "ACTIVITY_TASK_COMPLETED", "activity.completed", map[string]any{
		"result":   result,
		"identity": identity,
	}, "result", "", leaseFence{identity: identity, leaseEpoch: leaseEpoch, leaseToken: leaseToken})
}

// ReleaseActivity returns a STARTED activity to SCHEDULED without consuming an
// error attempt, so a worker that discovers it is busy or lacks a capability
// yields the task cleanly (optionally deferred until now+delay).
func (e *engine) ReleaseActivity(ns, activityID, runID, reason, identity string, delay time.Duration) error {
	return e.ReleaseActivityFenced(ns, activityID, runID, reason, identity, delay, 0, "")
}

// ReleaseActivityFenced is ReleaseActivity with explicit lease epoch/token fencing.
func (e *engine) ReleaseActivityFenced(ns, activityID, runID, reason, identity string, delay time.Duration, leaseEpoch int64, leaseToken string) error {
	ns = normalizeNamespace(ns)
	updated, wakeup, err := e.store.be.mutateActivity(context.Background(), e.principal, ns, activityID, runID, func(rawAct []byte, q *storepkg.ActivityQueueEntry, now time.Time) (storepkg.ActivityMutationPlan, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if isActivityTerminal(a.Status) {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity terminal: status=%s", a.Status)
		}
		if a.Status == activityStatePaused {
			return storepkg.ActivityMutationPlan{}, ErrActivityPaused
		}
		if a.Status != activityStateStarted {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity conflict: status=%s", a.Status)
		}
		if err := checkLeaseFence(&a, q, leaseFence{identity: identity, leaseEpoch: leaseEpoch, leaseToken: leaseToken}, now); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if identity != "" && a.Identity != "" && a.Identity != identity {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity conflict: claimed by %q, cannot release as %q", a.Identity, identity)
		}
		nowNs := now.UnixNano()
		a.Status = activityStateScheduled
		a.Identity = ""
		a.LeaseExpiry = ""
		a.LeaseToken = ""
		a.DeferCount++
		a.LastBusyReason = reason
		a.NotBefore = formatNotBefore(now, delay)
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_DEFERRED",
			Attributes: map[string]any{
				"reason":     reason,
				"identity":   identity,
				"deferCount": a.DeferCount,
				"notBefore":  a.NotBefore,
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
		schedNs := int64(0)
		if q != nil && q.ScheduledAtNs > 0 {
			schedNs = q.ScheduledAtNs
		}
		runAtNs := schedNs
		if runAtNs <= 0 {
			runAtNs = nowNs
		}
		wakeRunAt := int64(0)
		if delay > 0 {
			targetNs := now.Add(delay).UnixNano()
			if targetNs > runAtNs {
				runAtNs = targetNs
			}
			wakeRunAt = targetNs
		}
		entry := activityEntryFromDoc(e.principal, ns, &a, schedNs, runAtNs, 0, nowNs)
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
				RunAtNs:   wakeRunAt,
				Count:     1,
			},
		}, nil
	})
	if err != nil {
		return err
	}
	var out StandaloneActivity
	if json.Unmarshal(updated, &out) == nil {
		e.emit(Event{Kind: "activity.deferred", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: &out})
	}
	if wakeup != nil {
		e.actNotify.HandleWakeup(*wakeup)
	}
	return nil
}

// FailActivity transitions the activity to FAILED with a cause when retries
// are absent, exhausted, or non-retryable; when RetryPolicy has remaining
// attempts it requeues the activity in SCHEDULED with exponential backoff.
func (e *engine) FailActivity(ns, activityID, runID, cause, identity string) error {
	return e.FailActivityFenced(ns, activityID, runID, cause, identity, 0, "")
}

// FailActivityFenced is FailActivity with explicit lease epoch/token fencing.
func (e *engine) FailActivityFenced(ns, activityID, runID, cause, identity string, leaseEpoch int64, leaseToken string) error {
	ns = normalizeNamespace(ns)
	var retrying bool
	updated, wakeup, err := e.store.be.mutateActivity(context.Background(), e.principal, ns, activityID, runID, func(rawAct []byte, q *storepkg.ActivityQueueEntry, now time.Time) (storepkg.ActivityMutationPlan, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if isActivityTerminal(a.Status) {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity terminal: status=%s", a.Status)
		}
		if a.Status == activityStatePaused {
			return storepkg.ActivityMutationPlan{}, ErrActivityPaused
		}
		if err := checkLeaseFence(&a, q, leaseFence{identity: identity, leaseEpoch: leaseEpoch, leaseToken: leaseToken}, now); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		nowNs := now.UnixNano()
		if a.MaximumAttempts > 0 && a.Attempt < a.MaximumAttempts && !isNonRetryableCause(cause, a.RetryPolicy) {
			retrying = true
			backoff := standaloneRetryBackoff(a.RetryPolicy, a.Attempt)
			a.Attempt++
			a.Status = activityStateScheduled
			a.Identity = ""
			a.LeaseExpiry = ""
			a.LeaseToken = ""
			a.FailureCause = cause
			a.NotBefore = formatNotBefore(now, backoff)
			a.HistoryLength++
			ev := &HistoryEvent{
				EventId:   a.HistoryLength,
				EventTime: now.Format(time.RFC3339),
				EventType: "ACTIVITY_TASK_RETRY_SCHEDULED",
				Attributes: map[string]any{
					"cause":     cause,
					"identity":  identity,
					"attempt":   a.Attempt,
					"notBefore": a.NotBefore,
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
			schedNs := int64(0)
			if q != nil && q.ScheduledAtNs > 0 {
				schedNs = q.ScheduledAtNs
			}
			targetNs := now.Add(backoff).UnixNano()
			entry := activityEntryFromDoc(e.principal, ns, &a, schedNs, targetNs, 0, nowNs)
			wakeRunAt := int64(0)
			if backoff > 0 {
				wakeRunAt = targetNs
			}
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
					RunAtNs:   wakeRunAt,
					Count:     1,
				},
			}, nil
		}

		retrying = false
		a.Status = activityStateFailed
		a.CloseTime = now.Format(time.RFC3339)
		a.FailureCause = cause
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_FAILED",
			Attributes: map[string]any{
				"cause":    cause,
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
		return storepkg.ActivityMutationPlan{
			ActJSON:  actJSON,
			HistKey:  ahistKey(ns, activityID, runID, ev.EventId),
			HistJSON: histJSON,
			Action:   storepkg.ActivityQueueDelete,
		}, nil
	})
	if err != nil {
		return err
	}
	var out StandaloneActivity
	if json.Unmarshal(updated, &out) == nil {
		if retrying {
			e.recordFailure(standaloneFailureIdentity(ns, &out), true, cause)
			e.emit(Event{Kind: "activity.retrying", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: &out})
		} else {
			e.emit(Event{Kind: "activity.failed", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: &out})
			e.recordFailure(standaloneFailureIdentity(ns, &out), false, cause)
		}
	}
	if wakeup != nil {
		e.actNotify.HandleWakeup(*wakeup)
	}
	return nil
}

func standaloneRetryBackoff(rp *RetryPolicy, attempt int) time.Duration {
	initDur := 5 * time.Second
	coeff := 2.0
	maxDur := 2 * time.Minute
	if rp != nil {
		if rp.InitialInterval != "" {
			if d, err := time.ParseDuration(rp.InitialInterval); err == nil && d > 0 {
				initDur = d
			}
		}
		if rp.BackoffCoefficient >= 1.0 {
			coeff = rp.BackoffCoefficient
		}
		if rp.MaximumInterval != "" {
			if d, err := time.ParseDuration(rp.MaximumInterval); err == nil && d > 0 {
				maxDur = d
			}
		}
	}
	if attempt < 1 {
		attempt = 1
	}
	cur := float64(initDur)
	for i := 1; i < attempt; i++ {
		cur *= coeff
		if cur >= float64(maxDur) {
			return maxDur
		}
	}
	if cur > float64(maxDur) {
		return maxDur
	}
	return time.Duration(cur)
}

func isNonRetryableCause(cause string, rp *RetryPolicy) bool {
	if rp == nil || len(rp.NonRetryableErrorTypes) == 0 {
		return false
	}
	for _, et := range rp.NonRetryableErrorTypes {
		if et == "" {
			continue
		}
		if cause == et || strings.HasPrefix(cause, et+":") || strings.HasPrefix(cause, et+" ") {
			return true
		}
	}
	return false
}

// HeartbeatActivity bumps LastHeartbeatTime and extends an active claim lease.
// Rejects if terminal.
func (e *engine) HeartbeatActivity(ns, activityID, runID string, details any) error {
	return e.HeartbeatActivityFenced(ns, activityID, runID, details, "", 0, "")
}

// HeartbeatActivityFenced is HeartbeatActivity with explicit lease epoch/token fencing.
func (e *engine) HeartbeatActivityFenced(ns, activityID, runID string, details any, identity string, leaseEpoch int64, leaseToken string) error {
	ns = normalizeNamespace(ns)
	_, _, err := e.store.be.mutateActivity(context.Background(), e.principal, ns, activityID, runID, func(rawAct []byte, q *storepkg.ActivityQueueEntry, now time.Time) (storepkg.ActivityMutationPlan, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if isActivityTerminal(a.Status) {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity terminal: status=%s", a.Status)
		}
		if a.Status == activityStatePaused {
			return storepkg.ActivityMutationPlan{}, ErrActivityPaused
		}
		if err := checkLeaseFence(&a, q, leaseFence{identity: identity, leaseEpoch: leaseEpoch, leaseToken: leaseToken}, now); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		nowNs := now.UnixNano()
		a.LastHeartbeatTime = now.Format(time.RFC3339)
		if a.Status == activityStateScheduled {
			a.Status = activityStateStarted
		}
		// A live heartbeat extends the lease of a claimed activity so the reaper
		// leaves it be. Unclaimed presence records (no lease) stay lease-free.
		var leaseExpNs int64
		action := storepkg.ActivityQueueDelete
		if a.LeaseExpiry != "" {
			ttl := activityLeaseTTL(&a, 0)
			a.LeaseExpiry, leaseExpNs = formatLeaseExpiry(now, ttl)
			action = storepkg.ActivityQueueUpsert
		}
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:   a.HistoryLength,
			EventTime: now.Format(time.RFC3339),
			EventType: "ACTIVITY_TASK_HEARTBEAT",
			Attributes: map[string]any{
				"details": details,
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
		var entry storepkg.ActivityQueueEntry
		if action == storepkg.ActivityQueueUpsert {
			schedNs := int64(0)
			if q != nil {
				schedNs = q.ScheduledAtNs
			}
			entry = activityEntryFromDoc(e.principal, ns, &a, schedNs, 0, leaseExpNs, nowNs)
		}
		return storepkg.ActivityMutationPlan{
			ActJSON:  actJSON,
			HistKey:  ahistKey(ns, activityID, runID, ev.EventId),
			HistJSON: histJSON,
			Action:   action,
			Entry:    entry,
		}, nil
	})
	if err != nil {
		return err
	}
	e.emit(Event{Kind: "activity.heartbeat", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: map[string]any{"details": details}})
	return nil
}

// GetActivityHistory returns events in [afterEventID+1, +pageSize] in
// the requested order. afterEventID==0 starts from the beginning.
// pageSize<=0 defaults to 100.
func (e *engine) GetActivityHistory(ns, activityID, runID string, afterEventID int64, pageSize int, reverse bool) ([]HistoryEvent, int64, error) {
	ns = normalizeNamespace(ns)
	if pageSize <= 0 {
		pageSize = 100
	}
	if _, ok, _ := e.DescribeActivity(ns, activityID, runID); !ok {
		return nil, 0, fmt.Errorf("activity not found")
	}
	all, err := listInto[HistoryEvent](e.store, fmt.Sprintf("ahist/%s/%s/%s/", ns, activityID, runID))
	if err != nil {
		return nil, 0, err
	}
	if reverse {
		for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
			all[i], all[j] = all[j], all[i]
		}
	}
	out := make([]HistoryEvent, 0, pageSize)
	for _, ev := range all {
		if !reverse && ev.EventId <= afterEventID {
			continue
		}
		if reverse && afterEventID > 0 && ev.EventId >= afterEventID {
			continue
		}
		out = append(out, ev)
		if len(out) >= pageSize {
			break
		}
	}
	var nextCursor int64
	if len(out) == pageSize {
		nextCursor = out[len(out)-1].EventId
	}
	return out, nextCursor, nil
}

func isActivityTerminal(s string) bool {
	switch s {
	case activityStateCompleted, activityStateFailed, activityStateCanceled:
		return true
	}
	return false
}

func actKey(ns, activityID, runID string) string {
	return fmt.Sprintf("act/%s/%s/%s", ns, activityID, runID)
}

func (e *engine) activityTerminalFenced(ns, activityID, runID, status, eventType, evKind string, attrs map[string]any, resultField, cause string, fence leaseFence) error {
	ns = normalizeNamespace(ns)
	updated, _, err := e.store.be.mutateActivity(context.Background(), e.principal, ns, activityID, runID, func(rawAct []byte, q *storepkg.ActivityQueueEntry, now time.Time) (storepkg.ActivityMutationPlan, error) {
		var a StandaloneActivity
		if err := json.Unmarshal(rawAct, &a); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		if isActivityTerminal(a.Status) {
			return storepkg.ActivityMutationPlan{}, fmt.Errorf("activity terminal: status=%s", a.Status)
		}
		if a.Status == activityStatePaused && status != activityStateCanceled {
			return storepkg.ActivityMutationPlan{}, ErrActivityPaused
		}
		if err := checkLeaseFence(&a, q, fence, now); err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		a.Status = status
		a.CloseTime = now.Format(time.RFC3339)
		if resultField == "result" {
			a.Result = attrs["result"]
		}
		if cause != "" {
			a.FailureCause = cause
		}
		a.HistoryLength++
		ev := &HistoryEvent{
			EventId:    a.HistoryLength,
			EventTime:  now.Format(time.RFC3339),
			EventType:  eventType,
			Attributes: attrs,
		}
		actJSON, err := json.Marshal(a)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		histJSON, err := json.Marshal(ev)
		if err != nil {
			return storepkg.ActivityMutationPlan{}, err
		}
		return storepkg.ActivityMutationPlan{
			ActJSON:  actJSON,
			HistKey:  ahistKey(ns, activityID, runID, ev.EventId),
			HistJSON: histJSON,
			Action:   storepkg.ActivityQueueDelete,
		}, nil
	})
	if err != nil {
		return err
	}
	var out StandaloneActivity
	if json.Unmarshal(updated, &out) == nil {
		e.emit(Event{Kind: evKind, Namespace: ns, WorkflowID: activityID, RunID: runID, Data: &out})
		switch status {
		case activityStateFailed:
			e.recordFailure(standaloneFailureIdentity(ns, &out), false, cause)
		case activityStateCompleted:
			e.clearFailure(standaloneFailureIdentity(ns, &out))
		}
	}
	return nil
}

// ── deployment patches / versions ───────────────────────────────────

// DeploymentPatch carries the optional fields of an UpdateDeployment.
// Empty strings are ignored; non-nil maps fully replace existing data.
type DeploymentPatch struct {
	Description    *string `json:"description,omitempty"`
	OwnerEmail     *string `json:"ownerEmail,omitempty"`
	DefaultCompute *string `json:"defaultCompute,omitempty"`
}

// UpdateDeployment patches metadata on an existing deployment. Name and
// Versions cannot be updated through this path.
func (e *engine) UpdateDeployment(ns, name string, p DeploymentPatch) (*Deployment, error) {
	ns = normalizeNamespace(ns)
	d, ok, err := e.DescribeDeployment(ns, name)
	if !ok {
		return nil, fmt.Errorf("deployment not found")
	}
	if err != nil {
		return nil, err
	}
	if p.Description != nil {
		d.Description = *p.Description
	}
	if p.OwnerEmail != nil {
		d.OwnerEmail = *p.OwnerEmail
	}
	if p.DefaultCompute != nil {
		d.DefaultCompute = *p.DefaultCompute
	}
	d.UpdateTime = nowRFC3339()
	if err := e.store.put(fmt.Sprintf("dp/%s/%s", ns, name), *d); err != nil {
		return nil, err
	}
	return d, nil
}

// DeleteDeployment removes a deployment. Refuses if any versions exist
// unless force=true.
func (e *engine) DeleteDeployment(ns, name string, force bool) error {
	ns = normalizeNamespace(ns)
	d, ok, err := e.DescribeDeployment(ns, name)
	if !ok {
		return fmt.Errorf("deployment not found")
	}
	if err != nil {
		return err
	}
	if !force && len(d.Versions) > 0 {
		return fmt.Errorf("deployment has %d versions; use force=true to delete", len(d.Versions))
	}
	return e.store.del(fmt.Sprintf("dp/%s/%s", ns, name))
}

// CreateVersion appends a new version to an existing deployment. The
// first version becomes the default. Rejects duplicate buildId.
func (e *engine) CreateVersion(ns, name, buildId, description, compute, image string, env map[string]string) (*DeploymentVersion, error) {
	ns = normalizeNamespace(ns)
	if buildId == "" {
		return nil, fmt.Errorf("buildId required")
	}
	d, ok, err := e.DescribeDeployment(ns, name)
	if !ok {
		return nil, fmt.Errorf("deployment not found")
	}
	if err != nil {
		return nil, err
	}
	for _, v := range d.Versions {
		if v.BuildId == buildId {
			return nil, fmt.Errorf("buildId %q already exists", buildId)
		}
	}
	state := "DEPLOYMENT_STATE_DRAFT"
	if d.DefaultBuildId == "" {
		state = "DEPLOYMENT_STATE_CURRENT"
		d.DefaultBuildId = buildId
	}
	v := DeploymentVersion{
		BuildId:     buildId,
		State:       state,
		Description: description,
		Compute:     compute,
		Image:       image,
		Env:         env,
		CreateTime:  nowRFC3339(),
	}
	d.Versions = append(d.Versions, v)
	d.UpdateTime = nowRFC3339()
	if err := e.store.put(fmt.Sprintf("dp/%s/%s", ns, name), *d); err != nil {
		return nil, err
	}
	return &v, nil
}

// DeploymentVersionPatch is metadata-only — buildId and CreateTime are
// immutable.
type DeploymentVersionPatch struct {
	Description *string           `json:"description,omitempty"`
	Compute     *string           `json:"compute,omitempty"`
	Image       *string           `json:"image,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
}

// UpdateVersion patches metadata on a deployment version. buildId is
// immutable.
func (e *engine) UpdateVersion(ns, name, buildId string, p DeploymentVersionPatch) (*DeploymentVersion, error) {
	ns = normalizeNamespace(ns)
	d, ok, err := e.DescribeDeployment(ns, name)
	if !ok {
		return nil, fmt.Errorf("deployment not found")
	}
	if err != nil {
		return nil, err
	}
	for i := range d.Versions {
		if d.Versions[i].BuildId != buildId {
			continue
		}
		if p.Description != nil {
			d.Versions[i].Description = *p.Description
		}
		if p.Compute != nil {
			d.Versions[i].Compute = *p.Compute
		}
		if p.Image != nil {
			d.Versions[i].Image = *p.Image
		}
		if p.Env != nil {
			d.Versions[i].Env = p.Env
		}
		d.Versions[i].UpdateTime = nowRFC3339()
		d.UpdateTime = d.Versions[i].UpdateTime
		if err := e.store.put(fmt.Sprintf("dp/%s/%s", ns, name), *d); err != nil {
			return nil, err
		}
		v := d.Versions[i]
		return &v, nil
	}
	return nil, fmt.Errorf("buildId %q not found", buildId)
}

// VersionValidationResult is the synthetic snapshot returned by
// ValidateVersion. Real validation requires the worker SDK runtime to
// answer; for now we return a deterministic body keyed off whether the
// version row exists.
type VersionValidationResult struct {
	NetworkOk         bool     `json:"networkOk"`
	WorkerRegistered  bool     `json:"workerRegistered"`
	HeartbeatReceived bool     `json:"heartbeatReceived"`
	LatencyMs         int      `json:"latencyMs"`
	Errors            []string `json:"errors"`
}

// ValidateVersion returns the snapshot of validation checks. Today the
// result is synthetic — wire the worker SDK runtime probes here when
// they land. The shape is the contract.
func (e *engine) ValidateVersion(ns, name, buildId string) (*VersionValidationResult, error) {
	ns = normalizeNamespace(ns)
	d, ok, err := e.DescribeDeployment(ns, name)
	if !ok {
		return nil, fmt.Errorf("deployment not found")
	}
	if err != nil {
		return nil, err
	}
	for _, v := range d.Versions {
		if v.BuildId != buildId {
			continue
		}
		// Latency probe stub: time the round-trip to the store.
		start := time.Now()
		_, _, _ = e.DescribeDeployment(ns, name)
		latency := int(time.Since(start) / time.Millisecond)
		return &VersionValidationResult{
			NetworkOk:         true,
			WorkerRegistered:  len(e.workers.ListForOrg(e.principal.Org, ns)) > 0,
			HeartbeatReceived: false, // requires worker SDK runtime
			LatencyMs:         latency,
			Errors:            []string{},
		}, nil
	}
	return nil, fmt.Errorf("buildId %q not found", buildId)
}
