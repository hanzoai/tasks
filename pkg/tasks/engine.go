// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
	"hanzo.ai/tasks/pkg/sdk/temporal"
	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// cancelTimeout bounds how long a workflow may sit in CANCELING before
// the sweeper auto-acks it to CANCELED. Mutable for tests.
var cancelTimeout = 60 * time.Second

// cancelMark records when a run entered CANCELING. It is a row of the run's
// tenant, wfcancel/<ns>/<workflowId>/<runId>, and not a map in a process: the
// replica that took the cancel may not be the one that sweeps it, or may be gone.
type cancelMark struct {
	Execution ExecutionRef `json:"execution"`
	At        string       `json:"at"`
}

func cancelKey(ns, wf, run string) string { return "wfcancel/" + ns + "/" + wf + "/" + run }

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// engine wraps the store with domain operations. ZAP handlers and the
// HTTP shim both call into this layer — there is exactly one
// implementation per opcode.
//
// Workflow execution semantics (deterministic replay of user code,
// activity heartbeating, child-workflow lifecycle) are NOT implemented
// here yet. StartWorkflow records the execution as RUNNING and emits
// no events; SignalWorkflow / CancelWorkflow / TerminateWorkflow apply
// state transitions on the record only. This is enough for the UI to
// be inspectable end-to-end and for higher-level callers to depend on
// the API while the worker SDK runtime lands.
type nsCacheKey struct {
	principal Principal
	ns        string
}

type engine struct {
	store   *store
	broker  *broker
	disp    *dispatcher
	workers *workerRegistry
	// cl is what this engine shares with the others that run on the same rows: the
	// locks that serialize advancing a single (org, ns, wf, run), who is alive, and
	// who leads a sweep. Solo for a process that owns its files.
	cl        cluster
	later     *deferred     // runs it could not deliver when it took them up, shared by tenant views
	sweep     time.Duration // how often the scheduler ticks
	principal Principal     // zero = root tenant (embedded/dev). Its org is stamped on every emitted Event.
	// log reports what the background sweepers cannot return to a caller.
	// Always non-nil (newEngine defaults it, As carries it, Embed overrides
	// it with EmbedConfig.Logger), so no call site needs a guard.
	log *slog.Logger
	// fails throttles failure reporting — cron schedules here, activities
	// and workflows in failure.go, one tracker because there is one throttle
	// rule. Shared across tenant views like broker/disp/workers, because the
	// root sweeper fires every tenant's schedules through a throwaway view
	// and the count must follow the work, not the view; keys are
	// principal-qualified for the same reason.
	fails *failTracker
	// schedWake wakes runScheduler immediately when schedules or cancel marks change.
	schedWake  chan struct{}
	due        *atomic.Int64 // when the scheduler next has to run (unix ns), set by a sweep that read every schedule
	actNotify  *activityNotifier
	fair       *fairTenantTracker
	listenOnce *sync.Once
	// knownNS caches (principal, ns) pairs verified to exist in storage.
	// Namespaces are never hard-deleted (DeprecateNamespace is soft-delete),
	// so existence is monotonic and safe across replicas.
	knownNS *sync.Map
	// step is the change of state this engine is making (atomically), nil outside one,
	// and base the engine it is made on.
	step *step
	base *engine
	quit chan struct{} // closed when the engine stops
}

func newEngine(s *store) *engine {
	en := &engine{
		store:      s,
		broker:     newBroker(),
		disp:       newDispatcher(),
		workers:    newWorkerRegistry(),
		cl:         newSolo(),
		later:      newDeferred(),
		sweep:      defaultTiming.sweep,
		log:        slog.Default(),
		fails:      newFailTracker(failReportThrottle),
		schedWake:  make(chan struct{}, 1),
		due:        new(atomic.Int64),
		actNotify:  newActivityNotifier(defaultMaxActivityWaiters),
		fair:       newFairTenantTracker(),
		listenOnce: new(sync.Once),
		knownNS:    new(sync.Map),
		quit:       make(chan struct{}),
	}
	en.due.Store(time.Now().UnixNano())
	return en
}

// lateLimit is how far past its due time the scheduler may be before it counts as
// stopped. A sweep takes well under a second.
const lateLimit = time.Minute

// health reports a scheduler that does not run: schedules are due and none fires.
func (e *engine) health() error {
	if late := time.Since(time.Unix(0, e.due.Load())); late > lateLimit {
		return fmt.Errorf("tasks: no schedule fires, the scheduler is %s late", late.Round(time.Second))
	}
	return nil
}

// ensureActivityListener lazily starts the single PostgreSQL LISTEN
// connection for this engine only when a worker actually enters
// ClaimNextActivityWait, avoiding idle LISTEN backends in passive plugins.
func (e *engine) ensureActivityListener() {
	if e == nil || e.listenOnce == nil || e.store == nil || e.store.shared == nil || !e.store.shared.Postgres() {
		return
	}
	e.listenOnce.Do(func() {
		e.store.shared.SubscribeActivityWakeups(e.actNotify.HandleWakeup)
	})
}

// wakeScheduler nudges runScheduler without blocking the caller.
func (e *engine) wakeScheduler() {
	if e == nil || e.schedWake == nil {
		return
	}
	select {
	case e.schedWake <- struct{}{}:
	default:
	}
}

// As returns an engine view scoped to the tenant p. Reads and writes route
// to that tenant's own per-namespace shard directory (store.as); the
// dispatcher/broker/worker registry stay SHARED, so a tenant's workflows
// dispatch to whatever worker is subscribed on (ns, queue) regardless of
// which view enqueued them. The zero principal returns e unchanged (the
// root / embedded view).
func (e *engine) As(p Principal) *engine {
	if p == e.principal {
		return e
	}
	if e.step != nil {
		return e.base.As(p) // a step is one tenant's
	}
	return e.view(e.store.as(p), p)
}

// view is this engine over another store.
func (e *engine) view(s *store, p Principal) *engine {
	return &engine{store: s, broker: e.broker, disp: e.disp, workers: e.workers, cl: e.cl, later: e.later, sweep: e.sweep, principal: p, log: e.log, fails: e.fails, schedWake: e.schedWake, due: e.due, actNotify: e.actNotify, fair: e.fair, listenOnce: e.listenOnce, knownNS: e.knownNS, quit: e.quit}
}

// emit publishes an event tagged with the engine's org so per-org SSE
// filtering can trust OrgID. Use everywhere instead of e.broker.publish.
func (e *engine) emit(ev Event) {
	ev.OrgID = e.principal.Org
	e.then(func(e *engine) { e.broker.publish(ev) })
}

// ── ids ─────────────────────────────────────────────────────────────

func newRunId() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	var dst [32]byte
	hex.Encode(dst[:], b[:])
	return string(dst[:])
}

// ── namespaces ──────────────────────────────────────────────────────

// defaultNamespace is the internal namespace used when callers omit a namespace
// (orgs are the top-level tenant; namespaces are an optional internal partition).
const defaultNamespace = "default"

func normalizeNamespace(ns string) string {
	if ns == "" {
		return defaultNamespace
	}
	return ns
}

func (e *engine) RegisterNamespace(ns Namespace) error {
	if ns.NamespaceInfo.Name == "" {
		return fmt.Errorf("namespace name required")
	}
	if ns.NamespaceInfo.State == "" {
		ns.NamespaceInfo.State = "NAMESPACE_STATE_REGISTERED"
	}
	if ns.NamespaceInfo.CreateTime == "" {
		ns.NamespaceInfo.CreateTime = nowRFC3339()
	}
	if ns.Config.WorkflowExecutionRetentionTtl == "" {
		ns.Config.WorkflowExecutionRetentionTtl = defaultRetention
	}
	if ns.Config.APSLimit == 0 {
		ns.Config.APSLimit = 400
	}
	if ns.NamespaceInfo.Region == "" {
		ns.NamespaceInfo.Region = "embedded"
	}
	ns.IsActive = ns.NamespaceInfo.State == "NAMESPACE_STATE_REGISTERED"
	if err := e.store.put("ns/"+ns.NamespaceInfo.Name, ns); err != nil {
		return err
	}
	if e.knownNS != nil {
		e.knownNS.Store(nsCacheKey{principal: e.principal, ns: ns.NamespaceInfo.Name}, struct{}{})
	}
	e.emit(Event{Kind: "namespace.registered", Namespace: ns.NamespaceInfo.Name, Data: ns})
	return nil
}

// namespace returns ns's registry row, registering it on first use. A
// namespace is an addressing fact, not a resource to provision: the shard
// it names is created on demand (store.Manager.Get), so its registry row
// is too. This is the ONE place a namespace comes into existence, and
// every operation that needs one calls it instead of asking whether it
// already exists.
func (e *engine) namespace(name string) (*Namespace, error) {
	if err := storepkg.ValidName(name); err != nil {
		return nil, err
	}
	if n, ok, err := e.DescribeNamespace(name); err != nil {
		return nil, err
	} else if ok {
		return n, nil
	}
	if err := e.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: name}}); err != nil {
		return nil, err
	}
	n, ok, err := e.DescribeNamespace(name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("namespace %q vanished after registration", name)
	}
	return n, nil
}

func (e *engine) DescribeNamespace(name string) (*Namespace, bool, error) {
	var n Namespace
	ok, err := e.store.get("ns/"+name, &n)
	if !ok {
		return nil, false, err
	}
	return &n, true, err
}

func (e *engine) ListNamespaces() ([]Namespace, error) {
	return listInto[Namespace](e.store, "ns/")
}

// ── workflows ───────────────────────────────────────────────────────

func (e *engine) StartWorkflow(ns, workflowId, runId string, typ TypeRef, taskQueue string, input any) (*WorkflowExecution, error) {
	return e.startWorkflowFull(ns, workflowId, runId, typ, taskQueue, input, "", nil, nil, "")
}

// StartWorkflowWithRequestID is the idempotent form. When requestID is
// non-empty and a prior Start under the same (workflowID, requestID)
// landed, the existing execution is returned without a new run.
func (e *engine) StartWorkflowWithRequestID(ns, workflowId, runId string, typ TypeRef, taskQueue string, input any, requestID string) (*WorkflowExecution, error) {
	return e.startWorkflowFull(ns, workflowId, runId, typ, taskQueue, input, requestID, nil, nil, "")
}

func (e *engine) startWorkflowWithRequestID(ns, workflowId, runId string, typ TypeRef, taskQueue string, input any, requestID string) (*WorkflowExecution, error) {
	return e.startWorkflowFull(ns, workflowId, runId, typ, taskQueue, input, requestID, nil, nil, "")
}

// startWorkflowFull is the single start implementation. searchAttrs/memo
// are stored on the execution (searchAttrs are visibility-queryable — see
// fieldValue). conflictPolicy governs a live execution already existing
// under workflowId (see resolveWorkflowIdConflict).
func (e *engine) startWorkflowFull(ns, workflowId, runId string, typ TypeRef, taskQueue string, input any, requestID string, searchAttrs map[string]any, memo any, conflictPolicy string) (*WorkflowExecution, error) {
	wf, _, err := e.startWorkflowOnce(ns, workflowId, runId, typ, taskQueue, input, requestID, searchAttrs, memo, conflictPolicy)
	return wf, err
}

// startWorkflowOnce is startWorkflowFull that also says whether this call made the
// run. It did not when requestID had already started one, or the conflict policy
// handed back the run that was there.
func (e *engine) startWorkflowOnce(ns, workflowId, runId string, typ TypeRef, taskQueue string, input any, requestID string, searchAttrs map[string]any, memo any, conflictPolicy string) (*WorkflowExecution, bool, error) {
	ns = normalizeNamespace(ns)
	if _, err := e.namespace(ns); err != nil {
		return nil, false, err
	}
	if typ.Name == "" {
		return nil, false, fmt.Errorf("workflow type required")
	}
	if workflowId == "" {
		workflowId = strings.ToLower(typ.Name) + "-" + newRunId()[:8]
	}
	if requestID != "" {
		// The check and the start that fills it are one step, across replicas: two that
		// start the same (workflowId, requestID) at once get one run, not two.
		unlock := e.cl.lock(e.principal.String() + "|start|" + ns + "|" + workflowId + "|" + requestID)
		defer unlock()
		existingRun, ok, err := e.lookupIdempotency(ns, workflowId, requestID)
		if err != nil {
			return nil, false, err
		}
		if ok {
			wf, ok, err := e.DescribeWorkflow(ns, workflowId, existingRun)
			if err != nil {
				return nil, false, err
			}
			if ok {
				return wf, false, nil
			}
		}
	}
	// Workflow-id reuse policy: an existing NON-terminal run under
	// workflowId is either reused, terminated, or rejected before a fresh
	// run is created. Default (empty) preserves the historical behaviour
	// (a new run is created under the same workflowId).
	if existing, handled, err := e.resolveWorkflowIdConflict(ns, workflowId, conflictPolicy); err != nil {
		return nil, false, err
	} else if handled {
		return existing, false, nil
	}
	if runId == "" {
		runId = newRunId()
	}
	if taskQueue == "" {
		taskQueue = "default"
	}
	// The run is visible to every replica from the open index on; whoever signals
	// it next waits for it to be whole.
	unlockRun := e.lockRun(ns, workflowId, runId)
	defer unlockRun()
	startTime := nowRFC3339()
	wf := WorkflowExecution{
		Execution:   ExecutionRef{WorkflowId: workflowId, RunId: runId},
		Type:        typ,
		StartTime:   startTime,
		Status:      "WORKFLOW_EXECUTION_STATUS_RUNNING",
		TaskQueue:   taskQueue,
		Input:       input,
		SearchAttrs: searchAttrs,
		Memo:        memo,
	}
	err := e.atomically(func(e *engine) error {
		if err := e.openRun(ns, wf.Execution); err != nil {
			return err
		}
		if err := e.store.put(runKey(ns, workflowId, runId), wf); err != nil {
			return err
		}
		if requestID != "" {
			if err := e.store.put(fmt.Sprintf("idem/%s/%s/%s", ns, workflowId, requestID), runId); err != nil {
				return err
			}
		}
		if _, err := e.appendHistory(ns, workflowId, runId, "WORKFLOW_EXECUTION_STARTED", map[string]any{
			"workflowType": typ.Name,
			"taskQueue":    taskQueue,
			"input":        input,
		}); err != nil {
			return err
		}
		// Reload to surface bumped HistoryLen.
		if reloaded, ok, _ := e.DescribeWorkflow(ns, workflowId, runId); ok {
			wf = *reloaded
		}
		// Deliver the first workflow task carrying the run's full history
		// (WORKFLOW_EXECUTION_STARTED); the worker replays it from event 0.
		if err := e.scheduleWorkflowTask(ns, workflowId, runId); err != nil {
			return err
		}
		e.emit(Event{
			Kind:       "workflow.started",
			Namespace:  ns,
			WorkflowID: workflowId,
			RunID:      runId,
			Data:       wf,
		})
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return &wf, true, nil
}

// resolveWorkflowIdConflict applies the workflow-id reuse policy against a
// live (non-terminal) run already under workflowId. Returns (existing,
// true) when the caller should short-circuit and reuse that run,
// (nil,false) to proceed with a fresh run, or an error for FAIL. An empty
// policy means "no policy" — proceed (historical behaviour). Recognised
// policies (long WORKFLOW_ID_CONFLICT_POLICY_* or the short suffix):
//   - USE_EXISTING       → reuse the live run
//   - TERMINATE_EXISTING → terminate the live run, then start fresh
//   - FAIL               → error if a live run exists
func (e *engine) resolveWorkflowIdConflict(ns, workflowId, policy string) (*WorkflowExecution, bool, error) {
	if policy == "" {
		return nil, false, nil
	}
	existing, ok, err := e.DescribeWorkflow(ns, workflowId, "")
	if err != nil {
		return nil, false, err
	}
	if !ok || isTerminal(existing.Status) {
		return nil, false, nil
	}
	switch normalizeConflictPolicy(policy) {
	case "USE_EXISTING":
		return existing, true, nil
	case "TERMINATE_EXISTING":
		if _, err := e.TerminateWorkflowWithReason(ns, existing.Execution.WorkflowId, existing.Execution.RunId, "superseded by workflow-id conflict policy", "engine"); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	case "FAIL":
		return nil, false, fmt.Errorf("workflow %q already running (conflict policy FAIL)", workflowId)
	}
	return nil, false, nil
}

func normalizeConflictPolicy(p string) string {
	p = strings.ToUpper(p)
	p = strings.TrimPrefix(p, "WORKFLOW_ID_CONFLICT_POLICY_")
	return p
}

// lookupIdempotency returns the runID previously associated with
// (workflowID, requestID), if any.
func (e *engine) lookupIdempotency(ns, workflowID, requestID string) (string, bool, error) {
	var runID string
	ok, err := e.store.get(fmt.Sprintf("idem/%s/%s/%s", ns, workflowID, requestID), &runID)
	return runID, ok, err
}

func (e *engine) DescribeWorkflow(ns, workflowId, runId string) (*WorkflowExecution, bool, error) {
	ns = normalizeNamespace(ns)
	if runId != "" {
		var wf WorkflowExecution
		ok, err := e.store.get(fmt.Sprintf("wf/%s/%s/%s", ns, workflowId, runId), &wf)
		if !ok {
			return nil, false, err
		}
		return &wf, true, err
	}
	// runId not supplied — return the CURRENT execution under workflowId: the
	// open (non-terminal) run if one exists, else the most recent. This makes
	// the successor of a continueAsNew (a fresh RUNNING run that may share the
	// closed run's second-granularity StartTime) the one resolved, so
	// signal / describe target the live run.
	rows, err := listInto[WorkflowExecution](e.store, fmt.Sprintf("wf/%s/%s/", ns, workflowId))
	if err != nil || len(rows) == 0 {
		return nil, false, err
	}
	best := 0
	for i := 1; i < len(rows); i++ {
		if moreCurrentRun(rows[i], rows[best]) {
			best = i
		}
	}
	return &rows[best], true, nil
}

// moreCurrentRun reports whether run a is a "more current" execution than b
// for the same workflowId: an open run outranks a terminal one; a
// CONTINUED_AS_NEW run (which always has a successor) is the least current, so
// the completed tail of a continue-as-new chain resolves over its closed
// predecessor even when they share a second-granularity StartTime; otherwise
// the later StartTime wins, with the runId as a deterministic tiebreak.
func moreCurrentRun(a, b WorkflowExecution) bool {
	aTerm, bTerm := isTerminal(a.Status), isTerminal(b.Status)
	if aTerm != bTerm {
		return !aTerm
	}
	const can = "WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW"
	if aCAN, bCAN := a.Status == can, b.Status == can; aCAN != bCAN {
		return !aCAN
	}
	if a.StartTime != b.StartTime {
		return a.StartTime > b.StartTime
	}
	return a.Execution.RunId > b.Execution.RunId
}

func (e *engine) ListWorkflows(ns string) ([]WorkflowExecution, error) {
	ns = normalizeNamespace(ns)
	return listInto[WorkflowExecution](e.store, fmt.Sprintf("wf/%s/", ns))
}

func (e *engine) terminalTransition(ns, workflowId, runId, status, evKind, eventType string, attrs map[string]any) (*WorkflowExecution, error) {
	wf, ok, err := e.DescribeWorkflow(ns, workflowId, runId)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("workflow %s/%s/%s not found", ns, workflowId, runId)
	}
	if isTerminal(wf.Status) {
		return wf, nil
	}
	wf.Status = status
	wf.CloseTime = nowRFC3339()
	if err := e.closeRun(ns, wf); err != nil {
		return nil, err
	}
	if _, err := e.appendHistory(ns, wf.Execution.WorkflowId, wf.Execution.RunId, eventType, attrs); err != nil {
		return nil, err
	}
	// Reload to capture the bumped HistoryLen.
	wf, _, _ = e.DescribeWorkflow(ns, wf.Execution.WorkflowId, wf.Execution.RunId)
	e.emit(Event{
		Kind:       evKind,
		Namespace:  ns,
		WorkflowID: wf.Execution.WorkflowId,
		RunID:      wf.Execution.RunId,
		Data:       wf,
	})
	// The other half of the silent path. An activity-level report cannot see
	// a decider that faults before it schedules anything (bad input, a panic
	// on episode 0): that workflow fails with no activity record to speak for
	// it, which is the same class of bug as the 11-day incident with an even
	// thinner trail. CANCELED/TERMINATED are operator actions, not faults, so
	// they neither record nor clear.
	switch status {
	case "WORKFLOW_EXECUTION_STATUS_FAILED":
		e.recordFailure(workflowFailureIdentity(ns, wf), false, workflowFailureText(attrs))
	case "WORKFLOW_EXECUTION_STATUS_COMPLETED":
		e.clearFailure(workflowFailureIdentity(ns, wf))
	}
	return wf, nil
}

// workflowFailureText renders the failure a terminal transition recorded into
// history. attrs["failure"] carries the encoded envelope the decider sent;
// decoding it yields the message a human reads, and temporal.Decode is
// fail-secure on hostile or absent bytes.
func workflowFailureText(attrs map[string]any) string {
	s, _ := attrs["failure"].(string)
	if s == "" {
		return ""
	}
	return temporal.Decode([]byte(s)).Error()
}

func isTerminal(status string) bool {
	switch status {
	case "WORKFLOW_EXECUTION_STATUS_COMPLETED",
		"WORKFLOW_EXECUTION_STATUS_FAILED",
		"WORKFLOW_EXECUTION_STATUS_CANCELED",
		"WORKFLOW_EXECUTION_STATUS_TERMINATED",
		"WORKFLOW_EXECUTION_STATUS_TIMED_OUT",
		"WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW":
		return true
	}
	return false
}

func (e *engine) CancelWorkflow(ns, workflowId, runId string) (*WorkflowExecution, error) {
	return e.CancelWorkflowWithReason(ns, workflowId, runId, "", "")
}

// lockedRun locks the run a caller names, which may be only a workflowId (the
// latest run), and returns its concrete runId with the unlock. A run that does not
// exist is locked under the id the caller gave, so the lock is the caller's to
// release either way.
func (e *engine) lockedRun(ns, workflowId, runId string) (string, func()) {
	if wf, ok, _ := e.DescribeWorkflow(ns, workflowId, runId); ok {
		workflowId, runId = wf.Execution.WorkflowId, wf.Execution.RunId
	}
	return runId, e.lockRun(ns, workflowId, runId)
}

// CancelWorkflowWithReason records WORKFLOW_EXECUTION_CANCEL_REQUESTED
// and transitions the workflow to CANCELING. If a worker is subscribed
// to the workflow's task queue, OpcodeDeliverCancelRequest is pushed
// and the engine waits for the worker to ack via a Canceled command on
// RespondWorkflowTaskCompleted. If no worker is subscribed, the cancel
// is auto-acked synchronously to CANCELED so the API converges in
// the absence of a cooperating worker.
func (e *engine) CancelWorkflowWithReason(ns, workflowId, runId, reason, identity string) (wf *WorkflowExecution, err error) {
	ns = normalizeNamespace(ns)
	runId, unlock := e.lockedRun(ns, workflowId, runId)
	defer unlock()
	err = e.atomically(func(e *engine) error {
		wf, err = e.cancelWorkflow(ns, workflowId, runId, reason, identity)
		return err
	})
	return wf, err
}

func (e *engine) cancelWorkflow(ns, workflowId, runId, reason, identity string) (*WorkflowExecution, error) {
	wf, ok, err := e.DescribeWorkflow(ns, workflowId, runId)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("workflow %s/%s/%s not found", ns, workflowId, runId)
	}
	if isTerminal(wf.Status) {
		return wf, nil
	}
	if wf.Status == "WORKFLOW_EXECUTION_STATUS_CANCELING" {
		// Re-cancel while CANCELING: push again to subscribers but do
		// not append a second CANCEL_REQUESTED.
		e.pushCancel(ns, wf, reason, identity)
		return wf, nil
	}
	if _, err := e.appendHistory(ns, workflowId, runId, "WORKFLOW_EXECUTION_CANCEL_REQUESTED", map[string]any{
		"reason":   reason,
		"identity": identity,
	}); err != nil {
		return nil, err
	}
	wf, _, _ = e.DescribeWorkflow(ns, workflowId, runId)
	subscribed := e.disp != nil && e.disp.HasSubscribers(ns, wf.TaskQueue, kindWorkflow)
	if !subscribed {
		// No worker — auto-ack to CANCELED synchronously.
		return e.terminalTransition(ns, workflowId, runId, "WORKFLOW_EXECUTION_STATUS_CANCELED", "workflow.canceled", "WORKFLOW_EXECUTION_CANCELED", map[string]any{
			"reason":   reason,
			"identity": identity,
		})
	}
	wf.Status = "WORKFLOW_EXECUTION_STATUS_CANCELING"
	if err := e.store.put(fmt.Sprintf("wf/%s/%s/%s", ns, wf.Execution.WorkflowId, wf.Execution.RunId), wf); err != nil {
		return nil, err
	}
	// The mark is a row, so the sweep that acks a cancel nobody answers is the
	// deployment's and not this process's.
	if err := e.store.put(cancelKey(ns, wf.Execution.WorkflowId, wf.Execution.RunId), cancelMark{Execution: wf.Execution, At: nowRFC3339()}); err != nil {
		return nil, err
	}
	e.then(func(e *engine) { e.wakeScheduler() })
	e.pushCancel(ns, wf, reason, identity)
	e.emit(Event{
		Kind:       "workflow.cancel_requested",
		Namespace:  ns,
		WorkflowID: wf.Execution.WorkflowId,
		RunID:      wf.Execution.RunId,
		Data:       wf,
	})
	return wf, nil
}

// pushCancel asks the workers of wf's queue to cancel it.
func (e *engine) pushCancel(ns string, wf *WorkflowExecution, reason, identity string) {
	e.then(func(e *engine) {
		if e.disp != nil {
			e.disp.PushCancelRequest(ns, wf.TaskQueue, wf.Execution.WorkflowId, wf.Execution.RunId, reason, identity)
		}
	})
}

// AckCanceled finalizes a CANCELING workflow → CANCELED. Idempotent
// against terminal states; called from the cancel sweeper. The respond-workflow-task
// ack path holds the run's lock already and calls ackCanceled.
func (e *engine) AckCanceled(ns, workflowID, runID, reason, identity string) (wf *WorkflowExecution, err error) {
	ns = normalizeNamespace(ns)
	runID, unlock := e.lockedRun(ns, workflowID, runID)
	defer unlock()
	err = e.atomically(func(e *engine) error {
		wf, err = e.ackCanceled(ns, workflowID, runID, reason, identity)
		return err
	})
	return wf, err
}

// ackCanceled is AckCanceled for a caller that holds the run's lock.
func (e *engine) ackCanceled(ns, workflowID, runID, reason, identity string) (*WorkflowExecution, error) {
	wf, err := e.terminalTransition(ns, workflowID, runID, "WORKFLOW_EXECUTION_STATUS_CANCELED", "workflow.canceled", "WORKFLOW_EXECUTION_CANCELED", map[string]any{
		"reason":   reason,
		"identity": identity,
	})
	if err != nil {
		return nil, err
	}
	return wf, e.store.del(cancelKey(ns, workflowID, runID))
}

// sweepCanceling auto-acks workflows that have been CANCELING longer
// than cancelTimeout, in every tenant. Called periodically by runScheduler, by the
// engine that leads the sweep.
func (e *engine) sweepCanceling() error {
	_, err := e.sweepCancelingNext()
	return err
}

func (e *engine) sweepCancelingNext() (time.Time, error) {
	type due struct {
		p           Principal
		ns, wf, run string
	}
	var dues []due
	var nextCancel time.Time
	now := time.Now()
	cutoff := now.Add(-cancelTimeout)
	if err := e.store.listEveryTenant("wfcancel/", func(p Principal, key string, body []byte) error {
		var m cancelMark
		if unmarshal(body, &m) != nil {
			return nil
		}
		at := parseTime(m.At, time.Time{})
		if !at.Before(cutoff) {
			if deadline := at.Add(cancelTimeout); nextCancel.IsZero() || deadline.Before(nextCancel) {
				nextCancel = deadline
			}
			return nil
		}
		_, ns, _, ok := storepkg.NsFromKey(key)
		if !ok {
			return nil
		}
		dues = append(dues, due{p, ns, m.Execution.WorkflowId, m.Execution.RunId})
		return nil
	}); err != nil {
		return nextCancel, err
	}
	for _, d := range dues {
		_, _ = e.As(d.p).AckCanceled(d.ns, d.wf, d.run, "sweep:cancel-timeout", "engine")
	}
	return nextCancel, nil
}

func (e *engine) TerminateWorkflow(ns, workflowId, runId string) (*WorkflowExecution, error) {
	return e.TerminateWorkflowWithReason(ns, workflowId, runId, "", "")
}

func (e *engine) TerminateWorkflowWithReason(ns, workflowId, runId, reason, identity string) (wf *WorkflowExecution, err error) {
	ns = normalizeNamespace(ns)
	runId, unlock := e.lockedRun(ns, workflowId, runId)
	defer unlock()
	err = e.atomically(func(e *engine) error {
		wf, err = e.terminalTransition(ns, workflowId, runId, "WORKFLOW_EXECUTION_STATUS_TERMINATED", "workflow.terminated", "WORKFLOW_EXECUTION_TERMINATED", map[string]any{
			"reason":   reason,
			"identity": identity,
		})
		return err
	})
	return wf, err
}

func (e *engine) SignalWorkflow(ns, workflowId, runId, name string, payload any) error {
	return e.signalWorkflow(ns, workflowId, runId, name, payload, "")
}

func (e *engine) signalWorkflow(ns, workflowId, runId, name string, payload any, identity string) error {
	ns = normalizeNamespace(ns)
	wf, ok, err := e.DescribeWorkflow(ns, workflowId, runId)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("workflow not found")
	}
	if isTerminal(wf.Status) {
		return fmt.Errorf("workflow not running: status=%s", wf.Status)
	}
	// Resolve to the concrete run so the signal event and the re-dispatched
	// workflow task both target the same run (DescribeWorkflow with an empty
	// runId returns the latest execution).
	wfID, run := wf.Execution.WorkflowId, wf.Execution.RunId
	// Serialize with the run's other advancers: append SIGNALED then
	// schedule a workflow task so the stateless worker replays the extended
	// history and delivers the signal to its handler. Without the
	// re-dispatch a signal-driven workflow (condition on a signal-populated
	// queue) would never wake until some other event advanced the run.
	unlock := e.lockRun(ns, wfID, run)
	defer unlock()
	return e.atomically(func(e *engine) error {
		if _, err := e.appendHistory(ns, wfID, run, "WORKFLOW_EXECUTION_SIGNALED", map[string]any{
			"signalName": name,
			"input":      payload,
			"identity":   identity,
		}); err != nil {
			return err
		}
		wf, _, _ = e.DescribeWorkflow(ns, wfID, run)
		e.emit(Event{
			Kind:       "workflow.signaled",
			Namespace:  ns,
			WorkflowID: wfID,
			RunID:      run,
			Data:       map[string]any{"signal": name, "input": payload, "history_length": wf.HistoryLen},
		})
		return e.scheduleWorkflowTask(ns, wfID, run)
	})
}

// SignalWithStartWorkflow signals an existing running workflow under
// workflowId; if none is running, starts a fresh one and signals that.
// The (start, signal) pair is atomic from the caller's view.
func (e *engine) SignalWithStartWorkflow(ns, workflowId, runId string, typ TypeRef, taskQueue string, input any, signalName string, signalPayload any, requestID string) (*WorkflowExecution, error) {
	return e.signalWithStartFull(ns, workflowId, runId, typ, taskQueue, input, signalName, signalPayload, requestID, nil, nil)
}

// signalWithStartFull is the search-attribute-aware form: on the
// fresh-start branch the execution is created with searchAttrs/memo (so a
// signalWithStart-created run is visibility-queryable just like a Start).
// USE_EXISTING semantics: a live run under workflowId is signalled, never
// duplicated.
func (e *engine) signalWithStartFull(ns, workflowId, runId string, typ TypeRef, taskQueue string, input any, signalName string, signalPayload any, requestID string, searchAttrs map[string]any, memo any) (*WorkflowExecution, error) {
	ns = normalizeNamespace(ns)
	if existing, ok, _ := e.DescribeWorkflow(ns, workflowId, ""); ok && !isTerminal(existing.Status) {
		if err := e.SignalWorkflow(ns, existing.Execution.WorkflowId, existing.Execution.RunId, signalName, signalPayload); err != nil {
			return nil, err
		}
		return existing, nil
	}
	wf, err := e.startWorkflowFull(ns, workflowId, runId, typ, taskQueue, input, requestID, searchAttrs, memo, "")
	if err != nil {
		return nil, err
	}
	if err := e.SignalWorkflow(ns, wf.Execution.WorkflowId, wf.Execution.RunId, signalName, signalPayload); err != nil {
		return nil, err
	}
	wf, _, _ = e.DescribeWorkflow(ns, wf.Execution.WorkflowId, wf.Execution.RunId)
	return wf, nil
}

// ── history ────────────────────────────────────────────────────────

// appendHistory writes a HistoryEvent to durable storage and bumps the
// workflow's HistoryLen. EventId is monotonic per (ns, workflowID,
// runID). Returns the appended event.
func (e *engine) appendHistory(ns, workflowID, runID, eventType string, attrs map[string]any) (*HistoryEvent, error) {
	wf, ok, err := e.DescribeWorkflow(ns, workflowID, runID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("workflow %s/%s/%s not found", ns, workflowID, runID)
	}
	wf.HistoryLen++
	ev := &HistoryEvent{
		EventId:    wf.HistoryLen,
		EventTime:  nowRFC3339(),
		EventType:  eventType,
		Attributes: attrs,
	}
	key := fmt.Sprintf("wfh/%s/%s/%s/%020d", ns, wf.Execution.WorkflowId, wf.Execution.RunId, ev.EventId)
	if err := e.store.put(key, ev); err != nil {
		return nil, err
	}
	if err := e.store.put(fmt.Sprintf("wf/%s/%s/%s", ns, wf.Execution.WorkflowId, wf.Execution.RunId), wf); err != nil {
		return nil, err
	}
	return ev, nil
}

// GetWorkflowHistory returns events in [afterEventID+1, +pageSize] in
// the requested order. afterEventID==0 starts from the beginning.
// pageSize<=0 defaults to 100.
func (e *engine) GetWorkflowHistory(ns, workflowID, runID string, afterEventID int64, pageSize int, reverse bool) ([]HistoryEvent, int64, error) {
	ns = normalizeNamespace(ns)
	if pageSize <= 0 {
		pageSize = 100
	}
	wf, ok, err := e.DescribeWorkflow(ns, workflowID, runID)
	if !ok {
		return nil, 0, fmt.Errorf("workflow not found")
	}
	if err != nil {
		return nil, 0, err
	}
	all, err := listInto[HistoryEvent](e.store, fmt.Sprintf("wfh/%s/%s/%s/", ns, wf.Execution.WorkflowId, wf.Execution.RunId))
	if err != nil {
		return nil, 0, err
	}
	if reverse {
		// Reverse in place.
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

// QueryWorkflow dispatches the query through the dispatcher push path:
// if a worker is subscribed to the workflow's task queue, the query is
// pushed via OpcodeDeliverQuery and the call blocks for the worker's
// OpcodeRespondQuery (default 5s timeout, ctx-overrideable). Built-in
// synthetic queries (__stack_trace, __workflow_metadata) are handled
// engine-side without round-tripping a worker. ErrNoWorkersSubscribed
// is returned when the workflow has a task queue with no subscribers.
func (e *engine) QueryWorkflow(ns, workflowID, runID, queryType string, args any) (any, error) {
	return e.QueryWorkflowCtx(context.Background(), ns, workflowID, runID, queryType, args)
}

func (e *engine) QueryWorkflowCtx(ctx context.Context, ns, workflowID, runID, queryType string, args any) (any, error) {
	ns = normalizeNamespace(ns)
	wf, ok, err := e.DescribeWorkflow(ns, workflowID, runID)
	if !ok {
		return nil, fmt.Errorf("workflow not found")
	}
	if err != nil {
		return nil, err
	}
	switch queryType {
	case "__stack_trace":
		return map[string]any{"stack": ""}, nil
	case "__workflow_metadata":
		return map[string]any{
			"workflowType": wf.Type.Name,
			"status":       wf.Status,
			"historyLen":   wf.HistoryLen,
		}, nil
	}
	if e.disp == nil {
		return nil, ErrNoWorkersSubscribed
	}
	var argBytes []byte
	if args != nil {
		argBytes, _ = json.Marshal(args)
	}
	token, ch, err := e.disp.PushQuery(ns, wf.TaskQueue, wf.Execution.WorkflowId, wf.Execution.RunId, queryType, argBytes)
	if err != nil {
		return nil, err
	}
	timeout := 5 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 && d < timeout {
			timeout = d
		}
	}
	select {
	case res := <-ch:
		if res.errMsg != "" {
			return nil, fmt.Errorf("query failed: %s", res.errMsg)
		}
		var out any
		if len(res.result) > 0 {
			if err := json.Unmarshal(res.result, &out); err != nil {
				return string(res.result), nil
			}
		}
		return out, nil
	case <-ctx.Done():
		e.disp.CancelQuery(token)
		return nil, ctx.Err()
	case <-time.After(timeout):
		e.disp.CancelQuery(token)
		return nil, fmt.Errorf("query timeout after %s", timeout)
	}
}

// ResetWorkflow forks a workflow's history at eventID, writes a fresh
// run starting from a synthetic START event and the truncated history,
// and links the runs via wf.ResetPoints (stored as a memo key).
func (e *engine) ResetWorkflow(ns, workflowID, runID string, eventID int64, reason, identity string) (*WorkflowExecution, error) {
	ns = normalizeNamespace(ns)
	runID, unlockSrc := e.lockedRun(ns, workflowID, runID)
	defer unlockSrc()
	src, ok, err := e.DescribeWorkflow(ns, workflowID, runID)
	if !ok {
		return nil, fmt.Errorf("workflow not found")
	}
	if err != nil {
		return nil, err
	}
	if eventID < 1 || eventID > src.HistoryLen {
		return nil, fmt.Errorf("invalid eventId %d (history has %d events)", eventID, src.HistoryLen)
	}
	all, err := listInto[HistoryEvent](e.store, fmt.Sprintf("wfh/%s/%s/%s/", ns, src.Execution.WorkflowId, src.Execution.RunId))
	if err != nil {
		return nil, err
	}
	newRun := newRunId()
	unlockNew := e.lockRun(ns, src.Execution.WorkflowId, newRun)
	defer unlockNew()
	newWf := WorkflowExecution{
		Execution: ExecutionRef{WorkflowId: src.Execution.WorkflowId, RunId: newRun},
		Type:      src.Type,
		StartTime: nowRFC3339(),
		Status:    "WORKFLOW_EXECUTION_STATUS_RUNNING",
		TaskQueue: src.TaskQueue,
		Input:     src.Input,
		Memo: map[string]any{
			"resetFromRunId":   src.Execution.RunId,
			"resetFromEventId": eventID,
			"resetReason":      reason,
			"resetIdentity":    identity,
		},
	}
	// Persist the new execution shell first so appendHistory finds it.
	if err := e.openRun(ns, newWf.Execution); err != nil {
		return nil, err
	}
	if err := e.store.put(fmt.Sprintf("wf/%s/%s/%s", ns, newWf.Execution.WorkflowId, newWf.Execution.RunId), newWf); err != nil {
		return nil, err
	}
	// Replay events [1..eventID] under the new runID with the same
	// EventId numbering so the fork is identical up to the cut.
	for _, ev := range all {
		if ev.EventId > eventID {
			break
		}
		key := fmt.Sprintf("wfh/%s/%s/%s/%020d", ns, newWf.Execution.WorkflowId, newWf.Execution.RunId, ev.EventId)
		if err := e.store.put(key, ev); err != nil {
			return nil, err
		}
	}
	newWf.HistoryLen = eventID
	if err := e.store.put(fmt.Sprintf("wf/%s/%s/%s", ns, newWf.Execution.WorkflowId, newWf.Execution.RunId), newWf); err != nil {
		return nil, err
	}
	if _, err := e.appendHistory(ns, newWf.Execution.WorkflowId, newWf.Execution.RunId, "WORKFLOW_EXECUTION_RESET", map[string]any{
		"baseRunId": src.Execution.RunId,
		"eventId":   eventID,
		"reason":    reason,
		"identity":  identity,
	}); err != nil {
		return nil, err
	}
	// Mark the source as terminated-by-reset; mirror Temporal semantics.
	src.Status = "WORKFLOW_EXECUTION_STATUS_TERMINATED"
	src.CloseTime = nowRFC3339()
	_ = e.closeRun(ns, src)
	// Deliver the forked run's first workflow task carrying its (truncated
	// + RESET) history so the worker replays from the fork point.
	if err := e.scheduleWorkflowTask(ns, newWf.Execution.WorkflowId, newWf.Execution.RunId); err != nil {
		return nil, err
	}
	out, _, _ := e.DescribeWorkflow(ns, newWf.Execution.WorkflowId, newWf.Execution.RunId)
	e.emit(Event{
		Kind:       "workflow.reset",
		Namespace:  ns,
		WorkflowID: out.Execution.WorkflowId,
		RunID:      out.Execution.RunId,
		Data:       out,
	})
	return out, nil
}

// ListWorkflowExecutions filters ListWorkflows by the supplied
// visibility query. The grammar:
//
//	expr   := orExpr
//	orExpr := andExpr ('OR' andExpr)*
//	andExpr:= notExpr ('AND' notExpr)*
//	notExpr:= 'NOT' notExpr | atom
//	atom   := '(' expr ')' | comparison
//	comparison := ident op value | ident 'IN' '(' values ')'
//	            | ident 'NOT' 'IN' '(' values ')'
//	            | ident 'BETWEEN' value 'AND' value
//	op     := '=' | '!=' | '>' | '<' | '>=' | '<='
//
// Empty query → no predicates → all rows match.
func (e *engine) ListWorkflowExecutions(ns, query string) ([]WorkflowExecution, error) {
	ns = normalizeNamespace(ns)
	rows, err := e.ListWorkflows(ns)
	if err != nil {
		return nil, err
	}
	expr, err := parseVisibilityQuery(query)
	if err != nil {
		return nil, err
	}
	out := make([]WorkflowExecution, 0, len(rows))
	for i := range rows {
		if expr == nil || expr.eval(&rows[i]) {
			out = append(out, rows[i])
		}
	}
	return out, nil
}

// visNode is the evaluator interface; concrete types implement eval.
type visNode interface {
	eval(*WorkflowExecution) bool
}

type visAnd struct{ a, b visNode }

func (n visAnd) eval(wf *WorkflowExecution) bool { return n.a.eval(wf) && n.b.eval(wf) }

type visOr struct{ a, b visNode }

func (n visOr) eval(wf *WorkflowExecution) bool { return n.a.eval(wf) || n.b.eval(wf) }

type visNot struct{ a visNode }

func (n visNot) eval(wf *WorkflowExecution) bool { return !n.a.eval(wf) }

type visFieldKind uint8

const (
	visFieldSearchAttr visFieldKind = iota
	visFieldWorkflowType
	visFieldWorkflowId
	visFieldRunId
	visFieldExecutionStatus
	visFieldStartTime
	visFieldCloseTime
	visFieldTaskQueue
)

func resolveVisField(f string) visFieldKind {
	switch f {
	case "WorkflowType":
		return visFieldWorkflowType
	case "WorkflowId":
		return visFieldWorkflowId
	case "RunId":
		return visFieldRunId
	case "ExecutionStatus":
		return visFieldExecutionStatus
	case "StartTime":
		return visFieldStartTime
	case "CloseTime":
		return visFieldCloseTime
	case "TaskQueue":
		return visFieldTaskQueue
	default:
		return visFieldSearchAttr
	}
}

type visCmp struct {
	field     string
	fieldKind visFieldKind
	op        string // = != > < >= <= IN NOT_IN BETWEEN
	value     string
	list      []string // for IN / NOT_IN
	low       string   // for BETWEEN
	high      string   // for BETWEEN
}

func makeVisCmp(field, op, value string, list []string, low, high string) visCmp {
	fk := resolveVisField(field)
	c := visCmp{
		field:     field,
		fieldKind: fk,
		op:        op,
		value:     value,
		list:      list,
		low:       low,
		high:      high,
	}
	if fk == visFieldExecutionStatus {
		if c.value != "" {
			c.value = normalizeStatus(c.value)
		}
		for i := range c.list {
			c.list[i] = normalizeStatus(c.list[i])
		}
		if c.low != "" {
			c.low = normalizeStatus(c.low)
		}
		if c.high != "" {
			c.high = normalizeStatus(c.high)
		}
	}
	return c
}

func (n visCmp) eval(wf *WorkflowExecution) bool { return matchCmp(wf, &n) }

// ── tokenizer ───────────────────────────────────────────────────────

type vtok struct {
	kind string // ident | str | num | sym | kw
	val  string
}

func vtokenize(q string) ([]vtok, error) {
	var out []vtok
	i := 0
	for i < len(q) {
		c := q[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			i++
		case c == '(' || c == ')' || c == ',':
			out = append(out, vtok{"sym", string(c)})
			i++
		case c == '=':
			out = append(out, vtok{"sym", "="})
			i++
		case c == '!':
			if i+1 < len(q) && q[i+1] == '=' {
				out = append(out, vtok{"sym", "!="})
				i += 2
			} else {
				return nil, fmt.Errorf("unexpected '!' at %d", i)
			}
		case c == '>':
			if i+1 < len(q) && q[i+1] == '=' {
				out = append(out, vtok{"sym", ">="})
				i += 2
			} else {
				out = append(out, vtok{"sym", ">"})
				i++
			}
		case c == '<':
			if i+1 < len(q) && q[i+1] == '=' {
				out = append(out, vtok{"sym", "<="})
				i += 2
			} else {
				out = append(out, vtok{"sym", "<"})
				i++
			}
		case c == '\'' || c == '"':
			quote := c
			i++
			start := i
			for i < len(q) && q[i] != quote {
				i++
			}
			if i >= len(q) {
				return nil, fmt.Errorf("unterminated string starting at %d", start-1)
			}
			out = append(out, vtok{"str", q[start:i]})
			i++
		case (c >= '0' && c <= '9') || c == '-' || c == '+':
			start := i
			i++
			for i < len(q) && ((q[i] >= '0' && q[i] <= '9') || q[i] == '.') {
				i++
			}
			out = append(out, vtok{"num", q[start:i]})
		case (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_':
			start := i
			for i < len(q) && ((q[i] >= 'A' && q[i] <= 'Z') || (q[i] >= 'a' && q[i] <= 'z') || (q[i] >= '0' && q[i] <= '9') || q[i] == '_') {
				i++
			}
			word := q[start:i]
			upper := strings.ToUpper(word)
			switch upper {
			case "AND", "OR", "NOT", "IN", "BETWEEN":
				out = append(out, vtok{"kw", upper})
			default:
				out = append(out, vtok{"ident", word})
			}
		default:
			return nil, fmt.Errorf("unexpected char %q at %d", c, i)
		}
	}
	return out, nil
}

// ── parser ─────────────────────────────────────────────────────────

type vparser struct {
	toks []vtok
	pos  int
}

func (p *vparser) peek() *vtok {
	if p.pos >= len(p.toks) {
		return nil
	}
	return &p.toks[p.pos]
}

func (p *vparser) eat() *vtok {
	t := p.peek()
	if t != nil {
		p.pos++
	}
	return t
}

func (p *vparser) expectSym(s string) error {
	t := p.eat()
	if t == nil || t.kind != "sym" || t.val != s {
		return fmt.Errorf("expected %q", s)
	}
	return nil
}

func parseVisibilityQuery(q string) (visNode, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	toks, err := vtokenize(q)
	if err != nil {
		return nil, err
	}
	p := &vparser{toks: toks}
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.pos != len(toks) {
		return nil, fmt.Errorf("trailing tokens at pos %d", p.pos)
	}
	return n, nil
}

func (p *vparser) parseOr() (visNode, error) {
	a, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t == nil || t.kind != "kw" || t.val != "OR" {
			return a, nil
		}
		p.eat()
		b, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		a = visOr{a, b}
	}
}

func (p *vparser) parseAnd() (visNode, error) {
	a, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t == nil || t.kind != "kw" || t.val != "AND" {
			return a, nil
		}
		p.eat()
		b, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		a = visAnd{a, b}
	}
}

func (p *vparser) parseNot() (visNode, error) {
	t := p.peek()
	if t != nil && t.kind == "kw" && t.val == "NOT" {
		// "NOT IN" only valid as part of an IN comparison; we look ahead
		// for an ident before consuming.
		if p.pos+1 < len(p.toks) && p.toks[p.pos+1].kind == "ident" {
			// Could still be "NOT atom"; only treat as NOT IN if the
			// ident is followed by IN — but that's parsed inside the
			// atom's comparison. So here, NOT followed by ident is a
			// NOT-of-comparison.
		}
		p.eat()
		inner, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return visNot{inner}, nil
	}
	return p.parseAtom()
}

func (p *vparser) parseAtom() (visNode, error) {
	t := p.peek()
	if t == nil {
		return nil, fmt.Errorf("unexpected end of query")
	}
	if t.kind == "sym" && t.val == "(" {
		p.eat()
		n, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if err := p.expectSym(")"); err != nil {
			return nil, err
		}
		return n, nil
	}
	return p.parseComparison()
}

func (p *vparser) parseComparison() (visNode, error) {
	id := p.eat()
	if id == nil || id.kind != "ident" {
		return nil, fmt.Errorf("expected identifier, got %+v", id)
	}
	op := p.eat()
	if op == nil {
		return nil, fmt.Errorf("expected operator after %q", id.val)
	}
	// IN / NOT IN / BETWEEN.
	if op.kind == "kw" {
		switch op.val {
		case "IN":
			vs, err := p.parseValueList()
			if err != nil {
				return nil, err
			}
			return makeVisCmp(id.val, "IN", "", vs, "", ""), nil
		case "NOT":
			n2 := p.eat()
			if n2 == nil || n2.kind != "kw" || n2.val != "IN" {
				return nil, fmt.Errorf("expected IN after NOT")
			}
			vs, err := p.parseValueList()
			if err != nil {
				return nil, err
			}
			return makeVisCmp(id.val, "NOT_IN", "", vs, "", ""), nil
		case "BETWEEN":
			lo, err := p.parseValue()
			if err != nil {
				return nil, err
			}
			and := p.eat()
			if and == nil || and.kind != "kw" || and.val != "AND" {
				return nil, fmt.Errorf("expected AND in BETWEEN")
			}
			hi, err := p.parseValue()
			if err != nil {
				return nil, err
			}
			return makeVisCmp(id.val, "BETWEEN", "", nil, lo, hi), nil
		}
		return nil, fmt.Errorf("unexpected keyword %q", op.val)
	}
	if op.kind != "sym" {
		return nil, fmt.Errorf("expected operator, got %+v", op)
	}
	switch op.val {
	case "=", "!=", ">", "<", ">=", "<=":
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		return makeVisCmp(id.val, op.val, v, nil, "", ""), nil
	}
	return nil, fmt.Errorf("unexpected operator %q", op.val)
}

func (p *vparser) parseValue() (string, error) {
	t := p.eat()
	if t == nil {
		return "", fmt.Errorf("expected value")
	}
	switch t.kind {
	case "str", "num", "ident":
		return t.val, nil
	}
	return "", fmt.Errorf("expected value, got %+v", t)
}

func (p *vparser) parseValueList() ([]string, error) {
	if err := p.expectSym("("); err != nil {
		return nil, err
	}
	var out []string
	for {
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		t := p.peek()
		if t != nil && t.kind == "sym" && t.val == "," {
			p.eat()
			continue
		}
		break
	}
	if err := p.expectSym(")"); err != nil {
		return nil, err
	}
	return out, nil
}

// ── evaluator ───────────────────────────────────────────────────────

func matchCmp(wf *WorkflowExecution, c *visCmp) bool {
	var got string
	switch c.fieldKind {
	case visFieldWorkflowType:
		got = wf.Type.Name
	case visFieldWorkflowId:
		got = wf.Execution.WorkflowId
	case visFieldRunId:
		got = wf.Execution.RunId
	case visFieldExecutionStatus:
		got = normalizeStatus(wf.Status)
	case visFieldStartTime:
		got = wf.StartTime
	case visFieldCloseTime:
		got = wf.CloseTime
	case visFieldTaskQueue:
		got = wf.TaskQueue
	default:
		if v, ok := wf.SearchAttrs[c.field]; ok {
			if s, isStr := v.(string); isStr {
				got = s
			} else {
				got = fmt.Sprint(v)
			}
		}
	}
	switch c.op {
	case "=":
		return got == c.value
	case "!=":
		return got != c.value
	case ">":
		return got > c.value
	case "<":
		return got < c.value
	case ">=":
		return got >= c.value
	case "<=":
		return got <= c.value
	case "IN":
		for _, v := range c.list {
			if got == v {
				return true
			}
		}
		return false
	case "NOT_IN":
		for _, v := range c.list {
			if got == v {
				return false
			}
		}
		return true
	case "BETWEEN":
		return got >= c.low && got <= c.high
	}
	return false
}

func normalizeStatus(s string) string {
	const prefix = "WORKFLOW_EXECUTION_STATUS_"
	if strings.HasPrefix(s, prefix) {
		allUpper := true
		for i := len(prefix); i < len(s); i++ {
			if s[i] >= 'a' && s[i] <= 'z' || s[i] >= 0x80 {
				allUpper = false
				break
			}
		}
		if allUpper {
			return s
		}
	}
	s = strings.ToUpper(s)
	if !strings.HasPrefix(s, prefix) {
		s = prefix + s
	}
	return s
}

// ── schedules ───────────────────────────────────────────────────────

func (e *engine) CreateSchedule(s Schedule) error {
	if s.ScheduleId == "" {
		return fmt.Errorf("scheduleId required")
	}
	s.Namespace = normalizeNamespace(s.Namespace)
	if _, err := e.namespace(s.Namespace); err != nil {
		return err
	}
	s.Info.CreateTime = nowRFC3339()
	if next, ok := nextScheduleFire(s, time.Now().UTC()); ok {
		s.Info.NextActionTime = next.UTC().Format(time.RFC3339)
	}
	if err := e.store.put(fmt.Sprintf("sc/%s/%s", s.Namespace, s.ScheduleId), s); err != nil {
		return err
	}
	e.wakeScheduler()
	e.emit(Event{Kind: "schedule.created", Namespace: s.Namespace, ScheduleID: s.ScheduleId, Data: s})
	return nil
}

func (e *engine) DescribeSchedule(ns, id string) (*Schedule, bool, error) {
	ns = normalizeNamespace(ns)
	var s Schedule
	ok, err := e.store.get(fmt.Sprintf("sc/%s/%s", ns, id), &s)
	if !ok {
		return nil, false, err
	}
	return &s, true, err
}

func (e *engine) ListSchedules(ns string) ([]Schedule, error) {
	ns = normalizeNamespace(ns)
	return listInto[Schedule](e.store, fmt.Sprintf("sc/%s/", ns))
}

func (e *engine) DeleteSchedule(ns, id string) error {
	ns = normalizeNamespace(ns)
	// Drop the failure throttle with the row it belongs to. A schedule
	// deleted while broken never fires again, so nothing else would ever
	// clear its counter.
	e.fails.ok(scheduleKey(e.principal, ns, id))
	if err := e.store.del(fmt.Sprintf("sc/%s/%s", ns, id)); err != nil {
		return err
	}
	e.wakeScheduler()
	return nil
}

func (e *engine) PauseSchedule(ns, id string, paused bool, note string) error {
	ns = normalizeNamespace(ns)
	if _, ok, err := e.DescribeSchedule(ns, id); !ok || err != nil {
		return fmt.Errorf("schedule not found")
	}
	return e.editSchedule(ns, id, func(cur *Schedule) {
		cur.State.Paused = paused
		cur.State.Note = note
		cur.Info.UpdateTime = nowRFC3339()
	})
}

// ── search attributes ───────────────────────────────────────────────

var validSearchAttrTypes = map[string]bool{
	"Keyword": true, "Text": true, "Int": true, "Double": true,
	"Bool": true, "Datetime": true, "KeywordList": true,
}

// reservedSearchAttrNames are the system fields the visibility evaluator
// interprets directly. Allowing user code to register a custom attribute
// with one of these names would let it shadow the real workflow field
// (e.g. ExecutionStatus="*") and silently widen list results. Names
// starting with "Temporal" are reserved for upstream-compat fields.
var reservedSearchAttrNames = map[string]bool{
	"WorkflowType": true, "WorkflowId": true, "RunId": true,
	"ExecutionStatus": true, "StartTime": true, "CloseTime": true,
	"TaskQueue": true,
}

func (e *engine) AddSearchAttribute(ns string, sa SearchAttribute) error {
	ns = normalizeNamespace(ns)
	if _, err := e.namespace(ns); err != nil {
		return err
	}
	if sa.Name == "" {
		return fmt.Errorf("search attribute name required")
	}
	if reservedSearchAttrNames[sa.Name] || strings.HasPrefix(sa.Name, "Temporal") {
		return fmt.Errorf("search attribute %q is reserved", sa.Name)
	}
	if !validSearchAttrTypes[sa.Type] {
		return fmt.Errorf("invalid search attribute type %q", sa.Type)
	}
	key := fmt.Sprintf("sa/%s/%s", ns, sa.Name)
	var existing SearchAttribute
	if ok, _ := e.store.get(key, &existing); ok {
		return fmt.Errorf("search attribute %q already exists", sa.Name)
	}
	return e.store.put(key, sa)
}

func (e *engine) ListSearchAttributes(ns string) ([]SearchAttribute, error) {
	ns = normalizeNamespace(ns)
	return listInto[SearchAttribute](e.store, fmt.Sprintf("sa/%s/", ns))
}

// ── namespace metadata ──────────────────────────────────────────────

// NamespaceMetadataPatch carries the fields a metadata update may set.
// Empty string fields are ignored; non-nil maps fully replace.
type NamespaceMetadataPatch struct {
	Description             *string           `json:"description,omitempty"`
	OwnerEmail              *string           `json:"ownerEmail,omitempty"`
	Retention               *string           `json:"retention,omitempty"`
	HistoryArchivalState    *string           `json:"historyArchivalState,omitempty"`
	HistoryArchivalUri      *string           `json:"historyArchivalUri,omitempty"`
	VisibilityArchivalState *string           `json:"visibilityArchivalState,omitempty"`
	VisibilityArchivalUri   *string           `json:"visibilityArchivalUri,omitempty"`
	CustomData              map[string]string `json:"customData,omitempty"`
}

func (e *engine) UpdateNamespaceMetadata(name string, p NamespaceMetadataPatch) (*Namespace, error) {
	if name == "" {
		name = defaultNamespace
		if _, err := e.namespace(name); err != nil {
			return nil, err
		}
	} else if name == defaultNamespace {
		if _, err := e.namespace(name); err != nil {
			return nil, err
		}
	}
	n, ok, err := e.DescribeNamespace(name)
	if !ok {
		return nil, fmt.Errorf("namespace %q not registered", name)
	}
	if err != nil {
		return nil, err
	}
	if p.Description != nil {
		n.NamespaceInfo.Description = *p.Description
	}
	if p.OwnerEmail != nil {
		n.NamespaceInfo.OwnerEmail = *p.OwnerEmail
	}
	if p.Retention != nil {
		n.Config.WorkflowExecutionRetentionTtl = *p.Retention
	}
	if p.HistoryArchivalState != nil {
		n.Config.HistoryArchivalState = *p.HistoryArchivalState
	}
	if p.HistoryArchivalUri != nil {
		n.Config.HistoryArchivalUri = *p.HistoryArchivalUri
	}
	if p.VisibilityArchivalState != nil {
		n.Config.VisibilityArchivalState = *p.VisibilityArchivalState
	}
	if p.VisibilityArchivalUri != nil {
		n.Config.VisibilityArchivalUri = *p.VisibilityArchivalUri
	}
	if p.CustomData != nil {
		n.Config.CustomData = p.CustomData
	}
	if err := e.store.put("ns/"+name, *n); err != nil {
		return nil, err
	}
	return n, nil
}

// ── workflow user metadata ──────────────────────────────────────────

func (e *engine) UpdateWorkflowMetadata(ns, workflowID, runID string, m WorkflowUserMetadata) (*WorkflowExecution, error) {
	ns = normalizeNamespace(ns)
	runID, unlock := e.lockedRun(ns, workflowID, runID)
	defer unlock()
	wf, ok, err := e.DescribeWorkflow(ns, workflowID, runID)
	if !ok {
		return nil, fmt.Errorf("workflow not found")
	}
	if err != nil {
		return nil, err
	}
	prev := wf.UserMetadata
	cur := WorkflowUserMetadata{}
	if prev != nil {
		cur = *prev
	}
	if m.Summary != "" {
		cur.Summary = m.Summary
	}
	if m.Details != "" {
		cur.Details = m.Details
	}
	cur.UpdatedBy = m.UpdatedBy
	cur.UpdatedAt = nowRFC3339()
	wf.UserMetadata = &cur
	if err := e.store.put(fmt.Sprintf("wf/%s/%s/%s", ns, wf.Execution.WorkflowId, wf.Execution.RunId), wf); err != nil {
		return nil, err
	}
	return wf, nil
}

// ── batches ─────────────────────────────────────────────────────────

func (e *engine) StartBatch(b BatchOperation) (*BatchOperation, error) {
	b.Namespace = normalizeNamespace(b.Namespace)
	if _, err := e.namespace(b.Namespace); err != nil {
		return nil, err
	}
	if b.BatchId == "" {
		b.BatchId = "batch-" + newRunId()[:12]
	}
	b.State = "BATCH_OPERATION_STATE_RUNNING"
	b.StartTime = nowRFC3339()
	if err := e.store.put(fmt.Sprintf("bt/%s/%s", b.Namespace, b.BatchId), b); err != nil {
		return nil, err
	}
	return &b, nil
}

func (e *engine) DescribeBatch(ns, id string) (*BatchOperation, bool, error) {
	ns = normalizeNamespace(ns)
	var b BatchOperation
	ok, err := e.store.get(fmt.Sprintf("bt/%s/%s", ns, id), &b)
	if !ok {
		return nil, false, err
	}
	return &b, true, err
}

func (e *engine) ListBatches(ns string) ([]BatchOperation, error) {
	ns = normalizeNamespace(ns)
	return listInto[BatchOperation](e.store, fmt.Sprintf("bt/%s/", ns))
}

// TerminateBatch marks a batch as terminated and appends a terminate
// event to the namespace's batch event log. Idempotent: if the batch is
// already terminated, returns the existing record without re-emitting.
func (e *engine) TerminateBatch(ns, batchID, reason, identity string) (*BatchOperation, error) {
	ns = normalizeNamespace(ns)
	b, ok, err := e.DescribeBatch(ns, batchID)
	if !ok {
		return nil, fmt.Errorf("batch not found")
	}
	if err != nil {
		return nil, err
	}
	if b.State == "BATCH_OPERATION_STATE_TERMINATED" {
		return b, nil
	}
	b.State = "BATCH_OPERATION_STATE_TERMINATED"
	b.CloseTime = nowRFC3339()
	if err := e.store.put(fmt.Sprintf("bt/%s/%s", ns, b.BatchId), b); err != nil {
		return nil, err
	}
	e.emit(Event{
		Kind:      "batch.terminated",
		Namespace: ns,
		BatchID:   b.BatchId,
		Data: map[string]any{
			"reason":   reason,
			"identity": identity,
		},
	})
	return b, nil
}

// ── deployments ─────────────────────────────────────────────────────

// CreateDeployment registers a new deployment series. Returns 409-style
// error if the name already exists in the namespace. Caller must check
// for "already exists" substring to map to HTTP 409.
func (e *engine) CreateDeployment(ns, name, description, ownerEmail, defaultCompute string) (*Deployment, error) {
	ns = normalizeNamespace(ns)
	if _, err := e.namespace(ns); err != nil {
		return nil, err
	}
	if name == "" {
		return nil, fmt.Errorf("name required")
	}
	key := fmt.Sprintf("dp/%s/%s", ns, name)
	var existing Deployment
	if ok, _ := e.store.get(key, &existing); ok {
		return nil, fmt.Errorf("deployment %q already exists", name)
	}
	d := Deployment{
		Name:           name,
		Namespace:      ns,
		Description:    description,
		OwnerEmail:     ownerEmail,
		DefaultCompute: defaultCompute,
		Versions:       []DeploymentVersion{},
		CreateTime:     nowRFC3339(),
	}
	if err := e.store.put(key, d); err != nil {
		return nil, err
	}
	return &d, nil
}

func (e *engine) ListDeployments(ns string) ([]Deployment, error) {
	ns = normalizeNamespace(ns)
	return listInto[Deployment](e.store, fmt.Sprintf("dp/%s/", ns))
}

// DescribeDeployment returns a single deployment by name.
func (e *engine) DescribeDeployment(ns, name string) (*Deployment, bool, error) {
	ns = normalizeNamespace(ns)
	var d Deployment
	ok, err := e.store.get(fmt.Sprintf("dp/%s/%s", ns, name), &d)
	if !ok {
		return nil, false, err
	}
	return &d, true, err
}

// ── nexus ───────────────────────────────────────────────────────────

func (e *engine) CreateNexusEndpoint(n NexusEndpoint) error {
	if n.Name == "" {
		return fmt.Errorf("nexus endpoint name required")
	}
	n.Namespace = normalizeNamespace(n.Namespace)
	if _, err := e.namespace(n.Namespace); err != nil {
		return err
	}
	n.CreateTime = nowRFC3339()
	return e.store.put(fmt.Sprintf("nx/%s/%s", n.Namespace, n.Name), n)
}

func (e *engine) ListNexusEndpoints(ns string) ([]NexusEndpoint, error) {
	ns = normalizeNamespace(ns)
	return listInto[NexusEndpoint](e.store, fmt.Sprintf("nx/%s/", ns))
}

// ListAllNexusEndpoints aggregates Nexus endpoints across all namespaces.
// Used by the cross-namespace top-level UI route.
func (e *engine) ListAllNexusEndpoints() ([]NexusEndpoint, error) {
	return listInto[NexusEndpoint](e.store, "nx/")
}

// ── identities ──────────────────────────────────────────────────────

func (e *engine) GrantIdentity(i Identity) error {
	if i.Email == "" {
		return fmt.Errorf("email required")
	}
	i.Namespace = normalizeNamespace(i.Namespace)
	if _, err := e.namespace(i.Namespace); err != nil {
		return err
	}
	i.GrantTime = nowRFC3339()
	return e.store.put(fmt.Sprintf("id/%s/%s", i.Namespace, i.Email), i)
}

func (e *engine) ListIdentities(ns string) ([]Identity, error) {
	ns = normalizeNamespace(ns)
	return listInto[Identity](e.store, fmt.Sprintf("id/%s/", ns))
}

// ── cron sweeper ────────────────────────────────────────────────────

// scheduleKey identifies a schedule across every tenant's shard. Also the
// tracker key, so counts follow the schedule and not the engine view.
func scheduleKey(p Principal, ns, id string) string { return p.String() + "|" + ns + "|" + id }

// sweepAllKey tracks whole-sweep failures under the same throttle as a
// single broken schedule. CreateSchedule rejects an empty namespace and an
// empty scheduleId, so this all-empty triple can never collide with a real
// schedule's key.
var sweepAllKey = scheduleKey(Principal{}, "", "")

// The cron sweeper's report messages. Consts rather than literals so a test
// asserting on them cannot drift from the line the engine actually writes.
const (
	msgActionFailed    = "tasks: cron schedule action failed"
	msgActionRecovered = "tasks: cron schedule action recovered"
	msgSweepFailed     = "tasks: schedule sweep failed, no schedule fired this tick"
)

// unreached names the fault in a fire that STARTED but has nowhere to go:
// the workflow task is enqueued on (ns, queue) and sits in the dispatcher's
// backlog until some worker subscribes. nil when a live subscriber is there
// to take it.
//
// This is what a cron entry naming a namespace nobody serves looks like now
// that a namespace is created on demand: the start succeeds, the run is
// recorded, and nothing ever executes it. It is also what a schedule whose
// worker died looks like, and a schedule whose task queue was renamed — the
// three shapes of "the nightly backup did not run" that no start-time check
// can see. Ask AFTER the start, because the enqueue prunes subscriptions
// whose peer the transport can no longer reach (deliverWFLocked): a worker
// that died without unsubscribing is gone from the registry by the time we
// look.
func (e *engine) unreached(ns, queue string) error {
	if e.disp != nil && e.disp.HasSubscribers(ns, queue, kindWorkflow) {
		return nil
	}
	return fmt.Errorf("%w %q in namespace %q", ErrNoWorkersSubscribed, queue, ns)
}

// reportFire is the ONE place a schedule fire's outcome is reported. A nil
// fault closes any open streak; a non-nil one opens or extends it, throttled.
//
// Isolation must not mean SILENCE. cloud's clients/cron fires a JobWorkflow
// per entry; when its activity could not read the entry's ConfigMap (the
// cloud ServiceAccount was missing the RBAC) every fire failed for 11 days
// while the engine reported nothing and every dashboard read healthy — six
// nightly backups produced nothing and it was caught only by hand-reading
// the engine's durable records. So every field needed to act on it goes on
// the line: which org, which namespace, which schedule, what it was trying
// to start and where, and how long it has been failing.
//
// Throttled because a broken schedule stays broken: at a 5s tick that is
// ~17k identical lines a day, which buries the signal as thoroughly as
// silence did. At failReportThrottle=60 the heartbeat is one line per ≈5
// minutes, so any 15-minute dashboard window still holds at least three.
func (e *engine) reportFire(p Principal, s Schedule, fault error) {
	key := scheduleKey(p, s.Namespace, s.ScheduleId)
	if fault == nil {
		if n := e.fails.ok(key); n > 0 {
			// Closes the loop the throttle opens: without a recovery line an
			// operator cannot tell a schedule that was fixed from one whose
			// next throttled error line simply has not come round yet.
			e.log.Info(msgActionRecovered,
				"org", p.Org,
				"namespace", s.Namespace,
				"scheduleId", s.ScheduleId,
				"afterConsecutiveFailures", n)
		}
		return
	}
	if n, report := e.fails.fail(key); report {
		args := []any{
			"org", p.Org,
			"namespace", s.Namespace,
			"scheduleId", s.ScheduleId,
			"workflowType", s.Action.WorkflowType.Name,
			"taskQueue", s.Action.TaskQueue,
			"consecutiveFailures", n,
			"error", fault,
		}
		if s.Action.ActivityType.Name != "" {
			args = append(args, "activityType", s.Action.ActivityType.Name)
		}
		e.log.Error(msgActionFailed, args...)
	}
}

// runScheduler ticks every e.sweep and fires due schedules through StartWorkflow.
// Cron specs are parsed via robfig/cron with seconds-optional 5/6-field
// syntax; first invalid spec is skipped without aborting the sweep.
//
// Every replica fires schedules, and the fire is idempotent (see sweepSchedules); the
// rest of the sweep, which any one replica can do for all, runs on the one that leads
// "sweep". The leadership is what keeps the others from reading every tenant's
// cancels every tick to find that the leader has acked them.
// maxIdleSweep caps how long runScheduler sleeps when no cron schedules or
// canceling workflows have an earlier deadline. Mutations and PG notifications
// wake it immediately via schedWake.
const maxIdleSweep = 10 * time.Minute

func (e *engine) runScheduler(stop <-chan struct{}) {
	for {
		nextDue := e.sweepOnceNext()
		wait := maxIdleSweep
		if !nextDue.IsZero() {
			if d := time.Until(nextDue); d < wait {
				wait = max(10*time.Millisecond, d)
			}
		}
		if e.sweep > 0 && e.sweep < time.Second && wait > e.sweep {
			wait = e.sweep
		}
		timer := time.NewTimer(wait)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-e.schedWake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (e *engine) sweepOnce() {
	_ = e.sweepOnceNext()
}

func (e *engine) sweepOnceNext() time.Time {
	nextDue, err := e.sweepSchedulesNext()
	if err != nil {
		if n, report := e.fails.fail(sweepAllKey); report {
			e.log.Error(msgSweepFailed,
				"org", e.principal.Org, "consecutiveFailures", n, "error", err)
		}
		retry := time.Now().Add(e.sweep)
		if e.sweep <= 0 {
			retry = time.Now().Add(5 * time.Second)
		}
		if nextDue.IsZero() || retry.Before(nextDue) {
			nextDue = retry
		}
	} else {
		e.fails.ok(sweepAllKey)
		due := nextDue
		if due.IsZero() {
			due = time.Now().Add(maxIdleSweep)
		}
		e.due.Store(due.UnixNano())
	}
	if !e.cl.lead("sweep") {
		return nextDue
	}
	if nextCancel, err := e.sweepCancelingNext(); err != nil {
		if n, report := e.fails.fail(sweepCancelKey); report {
			e.log.Error(msgSweepCancelFailed, "consecutiveFailures", n, "error", err)
		}
	} else {
		e.fails.ok(sweepCancelKey)
		if !nextCancel.IsZero() && (nextDue.IsZero() || nextCancel.Before(nextDue)) {
			nextDue = nextCancel
		}
	}
	e.sweepLeases()
	return nextDue
}

// sweepCancelKey tracks whole cancel-sweep failures under the same throttle.
var sweepCancelKey = scheduleKey(Principal{}, "", "cancel")

const msgSweepCancelFailed = "tasks: cancel sweep failed, no stuck cancel was acked this tick"

// sweepLeases reaps expired activity leases across every tenant and namespace
// using the partial lease index (bounded batch, zero full table scans), so a
// claimed activity stranded by a dead worker is reclaimed even when no worker
// is actively polling that org.
func (e *engine) sweepLeases() {
	_ = e.reapExpiredLeasesGlobal()
}

func (e *engine) sweepSchedules() error {
	_, err := e.sweepSchedulesNext()
	return err
}

func (e *engine) sweepSchedulesNext() (time.Time, error) {
	now := time.Now().UTC()
	var earliest time.Time
	consider := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	// Phase 1: COLLECT due schedules. Firing inside the List callback would
	// nest a query on the same single-connection SQLite shard and deadlock,
	// so the scan only gathers.
	type due struct {
		principal Principal
		s         Schedule
		tick      time.Time // the nominal fire this sweep is making up
	}
	var dues []due
	if err := e.store.listEveryTenant("sc/", func(p Principal, _ string, body []byte) error {
		var s Schedule
		if err := unmarshal(body, &s); err != nil {
			return nil // skip one corrupt record, never poison the sweep
		}
		if s.State.Paused {
			return nil
		}
		next, ok := nextScheduleFire(s, anchorTime(s, now))
		if !ok {
			return nil
		}
		if next.After(now) {
			consider(next)
			return nil
		}
		dues = append(dues, due{principal: p, s: s, tick: next})
		return nil
	}); err != nil {
		return earliest, err
	}
	// Phase 2: fire AT MOST ONE action per schedule per sweep and re-anchor
	// at NOW. A schedule that missed many ticks (engine downtime, a long-
	// paused window) must not storm its whole backlog on recovery — cron
	// semantics are "run on schedule", not "replay history". Sub-5s specs
	// quantize to the sweep cadence.
	var broken error // the store failed a fire: the sweep did not do its work
	for _, d := range dues {
		s := d.s
		oe := e.As(d.principal)
		isActivity := s.Action.ActivityType.Name != "" && s.Action.WorkflowType.Name == ""
		// Among replicas, the one that can hand the run to a worker fires it. A
		// replica whose worker for this namespace and queue is not up (an app starts
		// one the first time a request needs it) leaves the tick to one that has it,
		// until the tick is overdue by more than a few sweeps: then no replica has
		// one, and it fires anyway so the run exists and the fire is reported as
		// unreached, as it is when an engine is alone. Pull-claimed standalone
		// activities have no push subscription on any replica, so they fire
		// immediately via their replica-locked idempotency key.
		if !isActivity && e.cl.shared() && !e.serves(s.Namespace, s.Action.TaskQueue, kindWorkflow) && now.Sub(d.tick) < 3*e.sweep {
			consider(d.tick.Add(3 * e.sweep))
			continue
		}
		tick := d.tick.UTC().Format(time.RFC3339)
		var (
			created  bool
			startErr error
			fault    error
		)
		if isActivity {
			if _, nsErr := oe.namespace(s.Namespace); nsErr != nil {
				startErr = nsErr
			} else {
				actID := fmt.Sprintf("%s-%d", s.ScheduleId, d.tick.UTC().Unix())
				_, created, startErr = oe.startActivityOnce(
					s.Namespace,
					s.ScheduleId,
					actID,
					"",
					s.Action.ActivityType,
					s.Action.TaskQueue,
					s.Action.Input,
					s.Action.RetryPolicy,
					s.Action.ScheduleToCloseTimeout,
					"",
					s.Action.StartToCloseTimeout,
					s.Action.HeartbeatTimeout,
					"",
					"tick:"+tick,
				)
			}
			fault = startErr
		} else {
			// Stamp the originating schedule on the run. The 11-day incident's
			// fault was one layer below this call — StartWorkflow succeeded 4489
			// times while the ACTIVITY it started failed every time — and without
			// this attribute the failure report one layer down can only say "some
			// JobWorkflow is broken", never "the nightly backup has not run".
			//
			// The run is named by the tick it is for, and started under a request id
			// that is that tick, so the same tick fired twice (a leader that stalled past
			// its term, a successor reading the schedule before the first fire
			// re-anchored it) is one run: the second start finds the first.
			var wf *WorkflowExecution
			wf, created, startErr = oe.startWorkflowOnce(s.Namespace, scheduledWorkflowID(d.principal, s, tick), "", s.Action.WorkflowType, s.Action.TaskQueue, s.Action.Input, "tick:"+tick,
				map[string]any{searchAttrScheduleID: s.ScheduleId, searchAttrScheduledStart: tick}, nil, "")
			fault = startErr
			if fault == nil {
				fault = e.unreached(s.Namespace, wf.TaskQueue)
			}
		}
		e.reportFire(d.principal, s, fault)
		if startErr != nil {
			// Per-schedule isolation: a broken action skips this entry and
			// the sweep continues; it is re-attempted soon.
			if isFault(startErr) {
				broken = startErr
			}
			consider(now.Add(5 * time.Second))
			continue
		}
		// Re-anchored under the schedule's lock, on the row as it is now: a pause
		// or an edit that landed while the run started is kept, and a fire that
		// found its run already made does not count it twice.
		var nextAfter time.Time
		if err := oe.editSchedule(s.Namespace, s.ScheduleId, func(cur *Schedule) {
			if created {
				cur.Info.ActionCount++
			}
			cur.Info.UpdateTime = now.Format(time.RFC3339)
			if n2, ok2 := nextScheduleFire(*cur, now); ok2 {
				cur.Info.NextActionTime = n2.UTC().Format(time.RFC3339)
				nextAfter = n2
			}
		}); err != nil {
			broken = err
			consider(now.Add(5 * time.Second))
			continue
		}
		consider(nextAfter)
	}
	return earliest, broken
}

// scheduledWorkflowID names the run a schedule's tick starts: the workflow type, as
// an unnamed start names it, and eight hex digits that are a function of the
// tenant, the schedule and the tick and nothing else.
func scheduledWorkflowID(p Principal, s Schedule, tick string) string {
	sum := sha256.Sum256([]byte(p.String() + "|" + s.Namespace + "|" + s.ScheduleId + "|" + tick))
	return strings.ToLower(s.Action.WorkflowType.Name) + "-" + hex.EncodeToString(sum[:4])
}

// editSchedule applies fn to the schedule's row under the schedule's lock, so the
// replicas that touch one schedule (a fire, a pause, an edit, a trigger) each change
// the row as the last left it. A schedule deleted meanwhile is left deleted.
func (e *engine) editSchedule(ns, id string, fn func(*Schedule)) error {
	ns = normalizeNamespace(ns)
	unlock := e.cl.lock(e.principal.String() + "|schedule|" + ns + "|" + id)
	defer unlock()
	cur, ok, err := e.DescribeSchedule(ns, id)
	if err != nil || !ok {
		return err
	}
	fn(cur)
	if err := e.store.put(fmt.Sprintf("sc/%s/%s", ns, id), cur); err != nil {
		return err
	}
	e.wakeScheduler()
	return nil
}

// anchorTime returns the timestamp from which the next cron firing
// should be computed. Uses the last update time if present, otherwise
// the create time, otherwise now.
func anchorTime(s Schedule, fallback time.Time) time.Time {
	for _, ts := range []string{s.Info.UpdateTime, s.Info.CreateTime} {
		if ts == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			return t
		}
	}
	return fallback
}

// cronParser parses both 5-field (minute precision) and 6-field
// (with-seconds) crontab syntax. Robfig defaults to 5 fields; we add
// the optional seconds descriptor so workflows can be sub-minute.
var cronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

const maxCronCacheEntries = 4096

var (
	cronSchedCache     sync.Map
	cronSchedCacheSize atomic.Int32
)

func parseCronCached(spec string) (cron.Schedule, error) {
	if v, ok := cronSchedCache.Load(spec); ok {
		return v.(cron.Schedule), nil
	}
	sched, err := cronParser.Parse(spec)
	if err != nil {
		return nil, err
	}
	if cronSchedCacheSize.Load() < maxCronCacheEntries {
		if _, loaded := cronSchedCache.LoadOrStore(spec, sched); !loaded {
			cronSchedCacheSize.Add(1)
		}
	}
	return sched, nil
}

// nextScheduleFire computes the next fire time across all configured
// cron strings AND interval specs, returning the earliest. (false, _)
// means the schedule has no valid spec. An interval fires one interval
// after the anchor (the last fire / create time), so re-anchoring on
// each fire yields steady every-N cadence.
func nextScheduleFire(s Schedule, after time.Time) (time.Time, bool) {
	var earliest time.Time
	for _, cs := range s.Spec.CronString {
		sched, err := parseCronCached(cs)
		if err != nil {
			continue
		}
		t := sched.Next(after)
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	for _, iv := range s.Spec.Interval {
		d, err := time.ParseDuration(iv.Interval)
		if err != nil || d <= 0 {
			continue
		}
		t := after.Add(d)
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	if earliest.IsZero() {
		return time.Time{}, false
	}
	return earliest, true
}

func unmarshal(b []byte, v any) error {
	if err := jsonUnmarshal(b, v); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}
