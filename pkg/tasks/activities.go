// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

func actOpenKey(ns, activityID, runID string) string {
	return "actopen/" + ns + "/" + activityID + "/" + runID
}
func actOpenPrefix(ns string) string   { return "actopen/" + ns + "/" }
func actOpenIndexKey(ns string) string { return "actidx/" + ns }

// openActivityEntry stores only the scheduling and lease metadata needed for
// polling, deferred wakes, and reaping so claim never scans or decodes terminal
// act/ rows or heavy payload fields (Input, Result, RetryPolicy).
type openActivityEntry struct {
	Execution       ExecutionRef `json:"execution"`
	TaskQueue       string       `json:"taskQueue,omitempty"`
	Status          string       `json:"status"`
	StartTime       string       `json:"startTime,omitempty"`
	NotBefore       string       `json:"notBefore,omitempty"`
	LeaseExpiry     string       `json:"leaseExpiry,omitempty"`
	Attempt         int          `json:"attempt,omitempty"`
	MaximumAttempts int          `json:"maximumAttempts,omitempty"`
}

func openEntryFrom(a *StandaloneActivity) openActivityEntry {
	return openActivityEntry{
		Execution:       a.Execution,
		TaskQueue:       a.TaskQueue,
		Status:          a.Status,
		StartTime:       a.StartTime,
		NotBefore:       a.NotBefore,
		LeaseExpiry:     a.LeaseExpiry,
		Attempt:         a.Attempt,
		MaximumAttempts: a.MaximumAttempts,
	}
}

func (e *engine) putOpenActivity(ns string, a *StandaloneActivity) error {
	if a == nil {
		return nil
	}
	return e.store.put(actOpenKey(ns, a.Execution.WorkflowId, a.Execution.RunId), openEntryFrom(a))
}

func (e *engine) delOpenActivity(ns, activityID, runID string) error {
	return e.store.del(actOpenKey(ns, activityID, runID))
}

// indexOpenActivities builds actopen/<ns>/... from existing act/<ns>/... rows
// once when actidx/<ns> is absent, skipping terminal activities. Subsequent
// calls hit the in-memory sync.Map or single-key actidx/<ns> check in O(1).
func (e *engine) indexOpenActivities(ns string) error {
	idxKey := e.principal.String() + "|" + ns
	if e.actIdxReady != nil {
		if _, ok := e.actIdxReady.Load(idxKey); ok {
			return nil
		}
	}
	unlock := e.cl.lock(e.principal.String() + "|actidx|" + ns)
	defer unlock()
	if e.actIdxReady != nil {
		if _, ok := e.actIdxReady.Load(idxKey); ok {
			return nil
		}
	}
	var built string
	if ok, err := e.store.get(actOpenIndexKey(ns), &built); err != nil {
		return err
	} else if ok {
		if e.actIdxReady != nil {
			e.actIdxReady.Store(idxKey, struct{}{})
		}
		return nil
	}
	after := ""
	for {
		var page []openActivityEntry
		n := 0
		var last string
		err := e.store.scan("act/"+ns+"/", after, indexPage, func(key string, body []byte) error {
			n++
			last = key
			var entry openActivityEntry
			if json.Unmarshal(body, &entry) == nil && entry.Execution.WorkflowId != "" {
				page = append(page, entry)
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, r := range page {
			if isActivityTerminal(r.Status) {
				continue
			}
			if err := e.store.put(actOpenKey(ns, r.Execution.WorkflowId, r.Execution.RunId), r); err != nil {
				return err
			}
		}
		if n < indexPage {
			break
		}
		after = last
	}
	if err := e.store.put(actOpenIndexKey(ns), nowRFC3339()); err != nil {
		return err
	}
	if e.actIdxReady != nil {
		e.actIdxReady.Store(idxKey, struct{}{})
	}
	return nil
}

// Standalone activities are first-class records keyed by
// (ns, activityId, runId) under "act/" with their own history under
// "ahist/". They live independent of any workflow and use the
// ACTIVITY_TASK_STATE_* status family.

const (
	activityStateScheduled = "ACTIVITY_TASK_STATE_SCHEDULED"
	activityStateStarted   = "ACTIVITY_TASK_STATE_STARTED"
	activityStateCompleted = "ACTIVITY_TASK_STATE_COMPLETED"
	activityStateFailed    = "ACTIVITY_TASK_STATE_FAILED"
	activityStateCanceled  = "ACTIVITY_TASK_STATE_CANCELED"
)

// activityIdempotency stores the runId previously associated with
// (activityId, requestId) so retried StartActivity calls converge.
type activityIdempotency struct {
	RunId string `json:"runId"`
}

// StartActivity persists a standalone activity in SCHEDULED state and
// appends ACTIVITY_TASK_SCHEDULED to its history. Idempotent on
// requestID: a second call returns the prior activity unchanged.
func (e *engine) StartActivity(ns, activityID, runID string, typ TypeRef, taskQueue string, input any, retry *RetryPolicy, scheduleToClose, scheduleToStart, startToClose, heartbeat string, identity, requestID string) (*StandaloneActivity, error) {
	if _, ok, _ := e.DescribeNamespace(ns); !ok {
		return nil, fmt.Errorf("namespace %q not registered", ns)
	}
	a, _, err := e.startActivityOnce(ns, "", activityID, runID, typ, taskQueue, input, retry, scheduleToClose, scheduleToStart, startToClose, heartbeat, identity, requestID)
	return a, err
}

// startActivityOnce is StartActivity that also reports whether this call
// created the activity (false when requestID hit an existing record) and
// optionally stamps the originating scheduleId.
func (e *engine) startActivityOnce(ns, scheduleID, activityID, runID string, typ TypeRef, taskQueue string, input any, retry *RetryPolicy, scheduleToClose, scheduleToStart, startToClose, heartbeat string, identity, requestID string) (*StandaloneActivity, bool, error) {
	if typ.Name == "" {
		return nil, false, fmt.Errorf("activity type required")
	}
	if activityID == "" {
		return nil, false, fmt.Errorf("activityId required")
	}
	if requestID != "" {
		// The lookup and the start that fills it are one step across replicas.
		unlock := e.cl.lock(e.principal.String() + "|astart|" + ns + "|" + activityID + "|" + requestID)
		defer unlock()
		var prev activityIdempotency
		if ok, _ := e.store.get(fmt.Sprintf("aidem/%s/%s/%s", ns, activityID, requestID), &prev); ok && prev.RunId != "" {
			if a, ok2, _ := e.DescribeActivity(ns, activityID, prev.RunId); ok2 {
				return a, false, nil
			}
		}
	}
	if runID == "" {
		runID = newRunId()
	}
	if taskQueue == "" {
		taskQueue = "default"
	}
	maxAttempts := 0
	if retry != nil {
		maxAttempts = retry.MaximumAttempts
	}
	a := StandaloneActivity{
		Execution:              ExecutionRef{WorkflowId: activityID, RunId: runID},
		Type:                   typ,
		TaskQueue:              taskQueue,
		Status:                 activityStateScheduled,
		StartTime:              nowRFC3339(),
		RetryPolicy:            retry,
		Input:                  input,
		Identity:               identity,
		Attempt:                1,
		MaximumAttempts:        maxAttempts,
		ScheduleToCloseTimeout: scheduleToClose,
		ScheduleToStartTimeout: scheduleToStart,
		StartToCloseTimeout:    startToClose,
		HeartbeatTimeout:       heartbeat,
		ScheduleId:             scheduleID,
	}
	if err := e.putOpenActivity(ns, &a); err != nil {
		return nil, false, err
	}
	if err := e.store.put(actKey(ns, activityID, runID), a); err != nil {
		return nil, false, err
	}
	if requestID != "" {
		_ = e.store.put(fmt.Sprintf("aidem/%s/%s/%s", ns, activityID, requestID), activityIdempotency{RunId: runID})
	}
	if _, err := e.appendActivityHistory(ns, activityID, runID, "ACTIVITY_TASK_SCHEDULED", map[string]any{
		"activityType": typ.Name,
		"taskQueue":    taskQueue,
		"input":        input,
		"identity":     identity,
	}); err != nil {
		return nil, false, err
	}
	out, _, _ := e.DescribeActivity(ns, activityID, runID)
	e.emit(Event{Kind: "activity.scheduled", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: out})
	return out, true, nil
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

// ClaimNextActivity atomically claims the oldest SCHEDULED activity in ns
// matching taskQueue (empty ⇒ any queue) for worker `identity`, transitioning
// it SCHEDULED→STARTED under a lease. This is the NAT-safe worker primitive:
// an outbound worker polls it to pull work rather than accepting a push.
//
// Before claiming it reaps expired leases (reapExpiredLeases) so a dead
// worker's in-flight activity returns to SCHEDULED and this or a peer worker
// reclaims it — self-healing on the hot path, no separate timer required in
// the org-scoped (cloud) deployment where the background sweep cannot see the
// per-org shard. The per-(org,ns) claim lock serializes concurrent workers so
// no two ever claim the same activity. Returns (nil,false,nil) when the queue
// is empty.
func (e *engine) ClaimNextActivity(ns, taskQueue, identity string, lease time.Duration) (*StandaloneActivity, bool, error) {
	a, ok, _, err := e.claimNextActivityOnce(ns, taskQueue, identity, lease)
	return a, ok, err
}

func (e *engine) claimNextActivityOnce(ns, taskQueue, identity string, lease time.Duration) (*StandaloneActivity, bool, time.Duration, error) {
	if _, ok, _ := e.DescribeNamespace(ns); !ok {
		return nil, false, 0, fmt.Errorf("namespace %q not registered", ns)
	}
	if err := e.indexOpenActivities(ns); err != nil {
		return nil, false, 0, err
	}
	unlock := e.cl.lock(e.principal.String() + "|claim|" + ns)
	defer unlock()
	entries, err := listInto[openActivityEntry](e.store, actOpenPrefix(ns))
	if err != nil {
		return nil, false, 0, err
	}
	now := time.Now().UTC()
	if len(entries) > 0 {
		reaped := false
		for i := range entries {
			en := entries[i]
			if en.Status != activityStateStarted || en.LeaseExpiry == "" {
				continue
			}
			exp, perr := time.Parse(time.RFC3339, en.LeaseExpiry)
			if perr != nil || !now.After(exp) {
				continue
			}
			reaped = true
			wf, run := en.Execution.WorkflowId, en.Execution.RunId
			if en.MaximumAttempts > 0 && en.Attempt >= en.MaximumAttempts {
				_ = e.FailActivity(ns, wf, run, "lease expired: worker unresponsive", "reaper")
				continue
			}
			if err := e.reapOne(ns, wf, run, now); err != nil {
				return nil, false, 0, err
			}
		}
		if reaped {
			entries, err = listInto[openActivityEntry](e.store, actOpenPrefix(ns))
			if err != nil {
				return nil, false, 0, err
			}
			now = time.Now().UTC()
		}
	}

	var nextWake time.Duration
	for i := range entries {
		en := &entries[i]
		if en.Status != activityStateScheduled || en.NotBefore == "" {
			continue
		}
		if taskQueue != "" && en.TaskQueue != taskQueue {
			continue
		}
		nb, err := time.Parse(time.RFC3339, en.NotBefore)
		if err != nil {
			continue
		}
		if d := nb.Sub(now); d > 0 && (nextWake == 0 || d < nextWake) {
			nextWake = d
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].StartTime == entries[j].StartTime {
			return entries[i].Execution.WorkflowId < entries[j].Execution.WorkflowId
		}
		return entries[i].StartTime < entries[j].StartTime
	})
	for i := range entries {
		en := entries[i]
		if en.Status != activityStateScheduled {
			continue
		}
		if taskQueue != "" && en.TaskQueue != taskQueue {
			continue
		}
		if notBeforeAfter(en.NotBefore, now) {
			continue
		}
		wf, run := en.Execution.WorkflowId, en.Execution.RunId
		unlockAct := e.lockActivity(ns, wf, run)
		cur, ok, _ := e.DescribeActivity(ns, wf, run)
		if !ok || isActivityTerminal(cur.Status) {
			_ = e.delOpenActivity(ns, wf, run)
			unlockAct()
			continue
		}
		if cur.Status != activityStateScheduled || activityDeferredUntilAfter(cur, now) {
			unlockAct() // changed hands or deferred since the index was read
			continue
		}
		a := *cur
		nowClaim := time.Now().UTC()
		a.Status = activityStateStarted
		a.Identity = identity
		a.NotBefore = ""
		a.LastHeartbeatTime = nowClaim.Format(time.RFC3339)
		a.LeaseExpiry = nowClaim.Add(activityLeaseTTL(&a, lease)).Format(time.RFC3339)
		if err := e.putOpenActivity(ns, &a); err != nil {
			unlockAct()
			return nil, false, 0, err
		}
		if err := e.store.put(actKey(ns, wf, run), a); err != nil {
			unlockAct()
			return nil, false, 0, err
		}
		if _, err := e.appendActivityHistory(ns, wf, run, "ACTIVITY_TASK_STARTED", map[string]any{
			"identity":    identity,
			"attempt":     a.Attempt,
			"leaseExpiry": a.LeaseExpiry,
		}); err != nil {
			unlockAct()
			return nil, false, 0, err
		}
		unlockAct()
		out, _, _ := e.DescribeActivity(ns, wf, run)
		e.emit(Event{Kind: "activity.started", Namespace: ns, WorkflowID: wf, RunID: run, Data: out})
		return out, true, 0, nil
	}
	return nil, false, nextWake, nil
}

func notBeforeAfter(notBefore string, now time.Time) bool {
	if notBefore == "" {
		return false
	}
	nb, err := time.Parse(time.RFC3339, notBefore)
	if err != nil {
		return false
	}
	return now.Before(nb)
}

func activityDeferredUntilAfter(a *StandaloneActivity, now time.Time) bool {
	if a == nil {
		return false
	}
	return notBeforeAfter(a.NotBefore, now)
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

// ClaimNextActivityWait claims immediately when work is ready; otherwise, when
// wait > 0 (clamped to 60s), subscribes to the event broker ahead of the check
// so zero schedule/release events can slip between the scan and the wait. Also
// wakes when the earliest deferred/retry NotBefore on taskQueue matures.
func (e *engine) ClaimNextActivityWait(ctx context.Context, ns, taskQueue, identity string, lease, wait time.Duration) (*StandaloneActivity, bool, error) {
	if wait <= 0 {
		return e.ClaimNextActivity(ns, taskQueue, identity, lease)
	}
	if wait > 60*time.Second {
		wait = 60 * time.Second
	}
	subID, ch := e.broker.subscribe()
	defer e.broker.unsubscribe(subID)

	a, ok, nextReady, err := e.claimNextActivityOnce(ns, taskQueue, identity, lease)
	if err != nil || ok {
		return a, ok, err
	}

	deadline := time.Now().Add(wait)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, false, nil
		}
		wake := rem
		if nextReady > 0 && nextReady < wake {
			wake = nextReady
		}
		timer := time.NewTimer(wake)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false, nil
		case <-timer.C:
		case ev, open := <-ch:
			timer.Stop()
			if !open {
				return nil, false, nil
			}
			if ev.OrgID != e.principal.Org || ev.Namespace != ns {
				continue
			}
			switch ev.Kind {
			case "activity.scheduled", "activity.deferred", "activity.timedout", "activity.retrying":
			default:
				continue
			}
		}
		a, ok, nextReady, err = e.claimNextActivityOnce(ns, taskQueue, identity, lease)
		if err != nil || ok {
			return a, ok, err
		}
	}
}

// reapExpiredLeases returns each STARTED activity in ns whose lease elapsed
// back to SCHEDULED (Attempt incremented, lease + claimant cleared) so a
// worker reclaims it; an activity that has exhausted MaximumAttempts is FAILED
// instead. Activities without a lease (LeaseExpiry=="") are left untouched —
// they are presence/heartbeat records, not claimed jobs. Callers on the claim
// path hold the ns claim lock; the background sweep calls it directly.
func (e *engine) reapExpiredLeases(ns string) error {
	if err := e.indexOpenActivities(ns); err != nil {
		return err
	}
	rows, err := listInto[openActivityEntry](e.store, actOpenPrefix(ns))
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for i := range rows {
		a := rows[i]
		if a.Status != activityStateStarted || a.LeaseExpiry == "" {
			continue
		}
		exp, perr := time.Parse(time.RFC3339, a.LeaseExpiry)
		if perr != nil || !now.After(exp) {
			continue
		}
		wf, run := a.Execution.WorkflowId, a.Execution.RunId
		if a.MaximumAttempts > 0 && a.Attempt >= a.MaximumAttempts {
			_ = e.FailActivity(ns, wf, run, "lease expired: worker unresponsive", "reaper")
			continue
		}
		if err := e.reapOne(ns, wf, run, now); err != nil {
			return err
		}
	}
	return nil
}

// reapOne returns one activity whose lease elapsed to SCHEDULED, on the record as it
// is under the activity's lock: a heartbeat that landed since the list was read has
// extended the lease, and the activity is left with its worker.
func (e *engine) reapOne(ns, wf, run string, now time.Time) error {
	unlock := e.lockActivity(ns, wf, run)
	defer unlock()
	a, ok, err := e.DescribeActivity(ns, wf, run)
	if err != nil {
		return err
	}
	if !ok || isActivityTerminal(a.Status) {
		_ = e.delOpenActivity(ns, wf, run)
		return nil
	}
	if a.Status != activityStateStarted || a.LeaseExpiry == "" {
		return nil
	}
	if exp, perr := time.Parse(time.RFC3339, a.LeaseExpiry); perr != nil || !now.After(exp) {
		return nil
	}
	a.Status = activityStateScheduled
	a.Attempt++
	a.Identity = ""
	a.LeaseExpiry = ""
	if err := e.putOpenActivity(ns, a); err != nil {
		return err
	}
	if err := e.store.put(actKey(ns, wf, run), *a); err != nil {
		return err
	}
	if _, err := e.appendActivityHistory(ns, wf, run, "ACTIVITY_TASK_TIMED_OUT", map[string]any{
		"reason":  "lease expired",
		"attempt": a.Attempt,
	}); err != nil {
		return err
	}
	out, _, _ := e.DescribeActivity(ns, wf, run)
	e.emit(Event{Kind: "activity.timedout", Namespace: ns, WorkflowID: wf, RunID: run, Data: out})
	return nil
}

// ListActivities returns standalone activities in ns. cursor is the
// activityId+runId from the previous page; pageSize<=0 → 100.
func (e *engine) ListActivities(ns, cursor string, pageSize int) ([]StandaloneActivity, string, error) {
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

// CancelActivity transitions the activity to CANCELED. Rejected if the
// activity is already in a terminal state.
func (e *engine) CancelActivity(ns, activityID, runID, reason, identity string) error {
	return e.activityTerminal(ns, activityID, runID, activityStateCanceled, "ACTIVITY_TASK_CANCELED", "activity.canceled", map[string]any{
		"reason":   reason,
		"identity": identity,
	}, "", "")
}

// CompleteActivity transitions the activity to COMPLETED with a result.
func (e *engine) CompleteActivity(ns, activityID, runID string, result any, identity string) error {
	return e.activityTerminal(ns, activityID, runID, activityStateCompleted, "ACTIVITY_TASK_COMPLETED", "activity.completed", map[string]any{
		"result":   result,
		"identity": identity,
	}, "result", "")
}

// ReleaseActivity returns a STARTED activity to SCHEDULED without consuming an
// error attempt, so a worker that discovers it is busy or lacks a capability
// yields the task cleanly (optionally deferred until now+delay).
func (e *engine) ReleaseActivity(ns, activityID, runID, reason, identity string, delay time.Duration) error {
	unlock := e.lockActivity(ns, activityID, runID)
	defer unlock()
	a, ok, err := e.DescribeActivity(ns, activityID, runID)
	if !ok {
		return fmt.Errorf("activity not found")
	}
	if err != nil {
		return err
	}
	if isActivityTerminal(a.Status) {
		return fmt.Errorf("activity terminal: status=%s", a.Status)
	}
	if a.Status != activityStateStarted {
		return fmt.Errorf("activity conflict: status=%s", a.Status)
	}
	if identity != "" && a.Identity != "" && a.Identity != identity {
		return fmt.Errorf("activity conflict: claimed by %q, cannot release as %q", a.Identity, identity)
	}
	now := time.Now().UTC()
	a.Status = activityStateScheduled
	a.Identity = ""
	a.LeaseExpiry = ""
	a.DeferCount++
	a.LastBusyReason = reason
	a.NotBefore = formatNotBefore(now, delay)
	if err := e.putOpenActivity(ns, a); err != nil {
		return err
	}
	if err := e.store.put(actKey(ns, activityID, runID), *a); err != nil {
		return err
	}
	if _, err := e.appendActivityHistory(ns, activityID, runID, "ACTIVITY_TASK_DEFERRED", map[string]any{
		"reason":     reason,
		"identity":   identity,
		"deferCount": a.DeferCount,
		"notBefore":  a.NotBefore,
	}); err != nil {
		return err
	}
	out, _, _ := e.DescribeActivity(ns, activityID, runID)
	e.emit(Event{Kind: "activity.deferred", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: out})
	return nil
}

// FailActivity transitions the activity to FAILED with a cause when retries
// are absent, exhausted, or non-retryable; when RetryPolicy has remaining
// attempts it requeues the activity in SCHEDULED with exponential backoff.
func (e *engine) FailActivity(ns, activityID, runID, cause, identity string) error {
	unlock := e.lockActivity(ns, activityID, runID)
	defer unlock()
	a, ok, err := e.DescribeActivity(ns, activityID, runID)
	if !ok {
		return fmt.Errorf("activity not found")
	}
	if err != nil {
		return err
	}
	if isActivityTerminal(a.Status) {
		return fmt.Errorf("activity terminal: status=%s", a.Status)
	}
	if a.MaximumAttempts > 0 && a.Attempt < a.MaximumAttempts && !isNonRetryableCause(cause, a.RetryPolicy) {
		e.recordFailure(standaloneFailureIdentity(ns, a), true, cause)
		backoff := standaloneRetryBackoff(a.RetryPolicy, a.Attempt)
		now := time.Now().UTC()
		a.Attempt++
		a.Status = activityStateScheduled
		a.Identity = ""
		a.LeaseExpiry = ""
		a.FailureCause = cause
		a.NotBefore = formatNotBefore(now, backoff)
		if err := e.putOpenActivity(ns, a); err != nil {
			return err
		}
		if err := e.store.put(actKey(ns, activityID, runID), *a); err != nil {
			return err
		}
		if _, err := e.appendActivityHistory(ns, activityID, runID, "ACTIVITY_TASK_RETRY_SCHEDULED", map[string]any{
			"cause":     cause,
			"identity":  identity,
			"attempt":   a.Attempt,
			"notBefore": a.NotBefore,
		}); err != nil {
			return err
		}
		out, _, _ := e.DescribeActivity(ns, activityID, runID)
		e.emit(Event{Kind: "activity.retrying", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: out})
		return nil
	}
	return e.activityTerminalLocked(ns, activityID, runID, a, activityStateFailed, "ACTIVITY_TASK_FAILED", "activity.failed", map[string]any{
		"cause":    cause,
		"identity": identity,
	}, "", cause)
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

// HeartbeatActivity bumps LastHeartbeatTime. Rejects if terminal.
func (e *engine) HeartbeatActivity(ns, activityID, runID string, details any) error {
	unlock := e.lockActivity(ns, activityID, runID)
	defer unlock()
	a, ok, err := e.DescribeActivity(ns, activityID, runID)
	if !ok {
		return fmt.Errorf("activity not found")
	}
	if err != nil {
		return err
	}
	if isActivityTerminal(a.Status) {
		return fmt.Errorf("activity terminal: status=%s", a.Status)
	}
	a.LastHeartbeatTime = nowRFC3339()
	if a.Status == activityStateScheduled {
		a.Status = activityStateStarted
	}
	// A live heartbeat extends the lease of a claimed activity so the reaper
	// leaves it be. Unclaimed presence records (no lease) stay lease-free.
	if a.LeaseExpiry != "" {
		a.LeaseExpiry = time.Now().UTC().Add(activityLeaseTTL(a, 0)).Format(time.RFC3339)
	}
	if err := e.putOpenActivity(ns, a); err != nil {
		return err
	}
	if err := e.store.put(actKey(ns, activityID, runID), *a); err != nil {
		return err
	}
	if _, err := e.appendActivityHistory(ns, activityID, runID, "ACTIVITY_TASK_HEARTBEAT", map[string]any{
		"details": details,
	}); err != nil {
		return err
	}
	e.emit(Event{Kind: "activity.heartbeat", Namespace: ns, WorkflowID: activityID, RunID: runID, Data: map[string]any{"details": details}})
	return nil
}

// GetActivityHistory returns events in [afterEventID+1, +pageSize] in
// the requested order. afterEventID==0 starts from the beginning.
// pageSize<=0 defaults to 100.
func (e *engine) GetActivityHistory(ns, activityID, runID string, afterEventID int64, pageSize int, reverse bool) ([]HistoryEvent, int64, error) {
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

// lockActivity serializes the replicas that change one standalone activity: a
// claim, a heartbeat, an answer and the reaper each read the record, change it and
// write it whole.
func (e *engine) lockActivity(ns, activityID, runID string) func() {
	return e.cl.lock(e.principal.String() + "|act|" + ns + "|" + activityID + "|" + runID)
}

// activityTerminal applies a terminal transition to a standalone
// activity record. Idempotent against terminal states (returns nil).
// resultField/cause carry the optional bookkeeping for the activity row
// itself (CompleteActivity sets Result, FailActivity sets FailureCause).
func (e *engine) activityTerminal(ns, activityID, runID, status, eventType, evKind string, attrs map[string]any, resultField, cause string) error {
	unlock := e.lockActivity(ns, activityID, runID)
	defer unlock()
	a, ok, err := e.DescribeActivity(ns, activityID, runID)
	if !ok {
		return fmt.Errorf("activity not found")
	}
	if err != nil {
		return err
	}
	if isActivityTerminal(a.Status) {
		return fmt.Errorf("activity terminal: status=%s", a.Status)
	}
	return e.activityTerminalLocked(ns, activityID, runID, a, status, eventType, evKind, attrs, resultField, cause)
}

func (e *engine) activityTerminalLocked(ns, activityID, runID string, a *StandaloneActivity, status, eventType, evKind string, attrs map[string]any, resultField, cause string) error {
	a.Status = status
	a.CloseTime = nowRFC3339()
	if resultField == "result" {
		a.Result = attrs["result"]
	}
	if cause != "" {
		a.FailureCause = cause
	}
	if err := e.store.put(actKey(ns, activityID, runID), *a); err != nil {
		return err
	}
	if err := e.delOpenActivity(ns, activityID, runID); err != nil {
		return err
	}
	if _, err := e.appendActivityHistory(ns, activityID, runID, eventType, attrs); err != nil {
		return err
	}
	out, _, _ := e.DescribeActivity(ns, activityID, runID)
	e.emit(Event{Kind: evKind, Namespace: ns, WorkflowID: activityID, RunID: runID, Data: out})
	// Standalone activities reach here from the fleet queue (fn.run,
	// studio.render) and from the lease reaper. Same rule as the durable
	// path: FAILED is evidence, COMPLETED ends the streak, and CANCELED is
	// neither a fault nor a success so it leaves the streak alone.
	switch status {
	case activityStateFailed:
		e.recordFailure(standaloneFailureIdentity(ns, a), false, cause)
	case activityStateCompleted:
		e.clearFailure(standaloneFailureIdentity(ns, a))
	}
	return nil
}

// appendActivityHistory mirrors appendHistory but lives under "ahist/"
// and bumps StandaloneActivity.HistoryLength.
func (e *engine) appendActivityHistory(ns, activityID, runID, eventType string, attrs map[string]any) (*HistoryEvent, error) {
	a, ok, err := e.DescribeActivity(ns, activityID, runID)
	if !ok {
		return nil, fmt.Errorf("activity not found")
	}
	if err != nil {
		return nil, err
	}
	a.HistoryLength++
	ev := &HistoryEvent{
		EventId:    a.HistoryLength,
		EventTime:  nowRFC3339(),
		EventType:  eventType,
		Attributes: attrs,
	}
	if err := e.store.put(fmt.Sprintf("ahist/%s/%s/%s/%020d", ns, activityID, runID, ev.EventId), ev); err != nil {
		return nil, err
	}
	if err := e.store.put(actKey(ns, activityID, runID), *a); err != nil {
		return nil, err
	}
	return ev, nil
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
			WorkerRegistered:  len(e.workers.List(ns)) > 0,
			HeartbeatReceived: false, // requires worker SDK runtime
			LatencyMs:         latency,
			Errors:            []string{},
		}, nil
	}
	return nil, fmt.Errorf("buildId %q not found", buildId)
}
