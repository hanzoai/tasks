// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"errors"
	"sort"
	"sync"
	"time"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// ErrTooManyWaiters is returned when the activity long-poll waiter registry is
// at capacity (backpressure admission control).
var ErrTooManyWaiters = errors.New("activity wait queue saturated: too many concurrent waiters")

// defaultMaxActivityWaiters bounds concurrent long-polling activity waiters per
// engine instance so unbounded polling cannot exhaust memory.
const defaultMaxActivityWaiters = 10000

// fairPrincipalKey is an internal sentinel key for cross-tenant fair waiters.
// Valid principal strings cannot contain '\x00'.
const fairPrincipalKey = "\x00fair"

type activityWaitKey struct {
	principal string
	ns        string
	taskQueue string
}

type activityWaiter struct {
	key activityWaitKey
	ch  chan struct{}
	// round is the bucket's round this waiter was last woken in, or registered in: it
	// has looked, or is about to look, at what that round is about.
	round uint64
}

type activityWaitBucket struct {
	waiters []*activityWaiter
	// round counts the wakeups that came from outside: work that appeared or fell due.
	round    uint64
	dueAt    time.Time
	dueTimer *time.Timer
	dueGen   uint64
}

// activityNotifier provides targeted, FIFO-fair, zero-thundering-herd wakeups
// and single-shared-timer next-due scheduling per (principal, ns, taskQueue).
type activityNotifier struct {
	mu         sync.Mutex
	buckets    map[activityWaitKey]*activityWaitBucket
	total      int
	maxWaiters int
	closed     bool
}

func newActivityNotifier(maxWaiters int) *activityNotifier {
	if maxWaiters <= 0 {
		maxWaiters = defaultMaxActivityWaiters
	}
	return &activityNotifier{
		buckets:    make(map[activityWaitKey]*activityWaitBucket),
		maxWaiters: maxWaiters,
	}
}

func (n *activityNotifier) SetMaxWaiters(limit int) {
	n.mu.Lock()
	if limit > 0 {
		n.maxWaiters = limit
	}
	n.mu.Unlock()
}

func (n *activityNotifier) WaiterCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.total
}

// Register adds a waiter to the bucket for (principal, ns, taskQueue) BEFORE
// the caller queries the database so no concurrent wakeup can slip between the
// check and the sleep.
func (n *activityNotifier) Register(principal, ns, taskQueue string) (*activityWaiter, error) {
	key := activityWaitKey{principal: principal, ns: ns, taskQueue: taskQueue}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return nil, storepkg.ErrClosed
	}
	if n.total >= n.maxWaiters {
		return nil, ErrTooManyWaiters
	}
	b := n.buckets[key]
	if b == nil {
		b = &activityWaitBucket{}
		n.buckets[key] = b
	}
	w := &activityWaiter{
		key:   key,
		ch:    make(chan struct{}, 1),
		round: b.round,
	}
	b.waiters = append(b.waiters, w)
	n.total++
	return w, nil
}

// Unregister removes w from its bucket. If w still holds an unconsumed wakeup
// signal (e.g. canceled or exited right as a signal arrived), that signal is
// forwarded to the next waiter so zero wakeups are ever lost.
func (n *activityNotifier) Unregister(w *activityWaiter) {
	if w == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.buckets[w.key]
	if b == nil {
		return
	}
	removed := false
	for i, cur := range b.waiters {
		if cur == w {
			copy(b.waiters[i:], b.waiters[i+1:])
			b.waiters[len(b.waiters)-1] = nil
			b.waiters = b.waiters[:len(b.waiters)-1]
			n.total--
			removed = true
			break
		}
	}
	if !removed {
		return
	}
	// Forward any unconsumed wakeup token so cancellation never drops a notification.
	hasToken := false
	select {
	case <-w.ch:
		hasToken = true
	default:
	}
	if len(b.waiters) == 0 {
		if b.dueTimer != nil {
			b.dueTimer.Stop()
			b.dueTimer = nil
		}
		delete(n.buckets, w.key)
		return
	}
	if hasToken {
		n.wakeBucketLocked(b, 1)
	}
}

// ScheduleDue arms a single shared timer on the (principal, ns, taskQueue)
// bucket to wake one waiter after d. If an earlier timer is already armed, it
// is kept.
func (n *activityNotifier) ScheduleDue(principal, ns, taskQueue string, d time.Duration) {
	if d <= 0 {
		return
	}
	due := time.Now().Add(d)
	key := activityWaitKey{principal: principal, ns: ns, taskQueue: taskQueue}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	if b := n.buckets[key]; b != nil {
		n.armDueLocked(key, b, due, d)
	}
}

// HandleWakeup processes an in-process or Postgres LISTEN/NOTIFY wakeup hint.
func (n *activityNotifier) HandleWakeup(w storepkg.ActivityWakeup) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	if w.Reconcile {
		// Reconnect recovery: wake 1 waiter per active bucket; if multiple items
		// exist, cascade wakeup drains the rest without a 1000-worker stampede.
		for _, b := range n.buckets {
			n.wakeBucketLocked(b, 1)
		}
		return
	}
	now := time.Now()
	if w.RunAtNs > 0 {
		due := time.Unix(0, w.RunAtNs)
		if d := due.Sub(now); d > 0 {
			n.armDueForTargetsLocked(w.Principal, w.Namespace, w.TaskQueue, due, d)
			return
		}
	}
	count := w.Count
	if count <= 0 {
		count = 1
	}
	rem := count
	// 1. Specific (principal, ns, taskQueue) waiters.
	if w.TaskQueue != "" {
		if b := n.buckets[activityWaitKey{principal: w.Principal, ns: w.Namespace, taskQueue: w.TaskQueue}]; b != nil {
			rem -= n.wakeBucketLocked(b, rem)
		}
	}
	// 2. Wildcard-queue (principal, ns, "") waiters.
	if rem > 0 {
		if b := n.buckets[activityWaitKey{principal: w.Principal, ns: w.Namespace, taskQueue: ""}]; b != nil {
			rem -= n.wakeBucketLocked(b, rem)
		}
	}
	// 3. Cross-tenant fair waiters on (ns, taskQueue) or (ns, "").
	if rem > 0 && w.TaskQueue != "" {
		if b := n.buckets[activityWaitKey{principal: fairPrincipalKey, ns: w.Namespace, taskQueue: w.TaskQueue}]; b != nil {
			rem -= n.wakeBucketLocked(b, rem)
		}
	}
	if rem > 0 {
		if b := n.buckets[activityWaitKey{principal: fairPrincipalKey, ns: w.Namespace, taskQueue: ""}]; b != nil {
			n.wakeBucketLocked(b, rem)
		}
	}
}

// CascadeWake wakes 1 additional waiter on (principal, ns, taskQueue) after a
// woken waiter successfully claimed work, so batches that matured at the same
// timestamp or coalesced NOTIFYs drain rapidly without waking all idle workers.
func (n *activityNotifier) CascadeWake(principal, ns, taskQueue string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	if b := n.buckets[activityWaitKey{principal: principal, ns: ns, taskQueue: taskQueue}]; b != nil {
		n.wakeBucketLocked(b, 1)
	}
}

// PassWake hands w's wakeup on when what woke it was nothing w could take: the next
// waiter of the bucket that has not been woken for this round looks instead. Each
// waiter is asked once a round, so waiters that can take nothing never wake each
// other in circles.
func (n *activityNotifier) PassWake(w *activityWaiter) {
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.buckets[w.key]
	if n.closed || b == nil {
		return
	}
	for _, next := range b.waiters {
		if next == w || next.round == b.round {
			continue
		}
		next.round = b.round
		select {
		case next.ch <- struct{}{}:
			return
		default:
			// It has a wakeup it has not looked at yet, which covers this one.
			return
		}
	}
}

func (n *activityNotifier) armDueForTargetsLocked(principal, ns, taskQueue string, due time.Time, d time.Duration) {
	keys := []activityWaitKey{
		{principal: principal, ns: ns, taskQueue: ""},
		{principal: fairPrincipalKey, ns: ns, taskQueue: ""},
	}
	if taskQueue != "" {
		keys = append(keys,
			activityWaitKey{principal: principal, ns: ns, taskQueue: taskQueue},
			activityWaitKey{principal: fairPrincipalKey, ns: ns, taskQueue: taskQueue},
		)
	}
	for _, k := range keys {
		if b := n.buckets[k]; b != nil {
			n.armDueLocked(k, b, due, d)
		}
	}
}

func (n *activityNotifier) armDueLocked(key activityWaitKey, b *activityWaitBucket, due time.Time, d time.Duration) {
	if len(b.waiters) == 0 {
		return
	}
	if b.dueTimer != nil && !b.dueAt.IsZero() && !due.Before(b.dueAt) {
		return // already armed for an earlier or equal time
	}
	if b.dueTimer != nil {
		b.dueTimer.Stop()
	}
	b.dueAt = due
	b.dueGen++
	gen := b.dueGen
	b.dueTimer = time.AfterFunc(d, func() {
		n.onDueTimer(key, gen)
	})
}

func (n *activityNotifier) onDueTimer(key activityWaitKey, gen uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	b := n.buckets[key]
	if b == nil || b.dueGen != gen {
		return
	}
	b.dueTimer = nil
	b.dueAt = time.Time{}
	n.wakeBucketLocked(b, 1)
}

// wakeBucketLocked signals up to count waiters in FIFO order, rotating signaled
// waiters to the back for fairness. Returns the number of waiters newly signaled.
func (n *activityNotifier) wakeBucketLocked(b *activityWaitBucket, count int) int {
	if count <= 0 || len(b.waiters) == 0 {
		return 0
	}
	b.round++
	woken := 0
	limit := len(b.waiters)
	// Scan at most len(waiters) entries so we never spin if all are already signaled.
	checked := 0
	for checked < limit && woken < count {
		w := b.waiters[0]
		// Rotate front to back for strict FIFO fairness.
		copy(b.waiters, b.waiters[1:])
		b.waiters[len(b.waiters)-1] = w
		checked++
		select {
		case w.ch <- struct{}{}:
			w.round = b.round
			woken++
		default:
			// Already has a pending wakeup signal.
		}
	}
	return woken
}

// Close stops all pending due timers and wakes remaining waiters to exit cleanly.
func (n *activityNotifier) Close() {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	n.closed = true
	for k, b := range n.buckets {
		if b.dueTimer != nil {
			b.dueTimer.Stop()
			b.dueTimer = nil
		}
		for _, w := range b.waiters {
			select {
			case w.ch <- struct{}{}:
			default:
			}
		}
		delete(n.buckets, k)
	}
	n.total = 0
	n.mu.Unlock()
}

// ── Multi-tenant fair scheduler tracker ─────────────────────────────────────

type fairKey struct {
	ns        string
	taskQueue string
	principal string
}

// fairTenantTracker tracks per-tenant last-served sequence numbers so
// ClaimNextActivityFair delivers strict priority ordering combined with
// round-robin / least-active fairness across tenants without hot-row DB locks.
type fairTenantTracker struct {
	mu      sync.Mutex
	seq     uint64
	lastSeq map[fairKey]uint64
}

func newFairTenantTracker() *fairTenantTracker {
	return &fairTenantTracker{
		lastSeq: make(map[fairKey]uint64),
	}
}

func (f *fairTenantTracker) markServed(ns, taskQueue string, p Principal) {
	f.mu.Lock()
	f.seq++
	f.lastSeq[fairKey{ns: ns, taskQueue: taskQueue, principal: p.String()}] = f.seq
	f.mu.Unlock()
}

// sortCandidates orders tenants by:
//  1. MaxPriority DESC (high-priority work always wins)
//  2. ActiveCount ASC (tenant with fewest currently running activities goes first)
//  3. lastServedSeq ASC (least-recently-served tenant goes first; prevents starvation even with 1 worker)
//  4. Principal string ASC (deterministic tiebreaker)
func (f *fairTenantTracker) sortCandidates(ns, taskQueue string, candidates []storepkg.ReadyTenant) {
	if len(candidates) <= 1 {
		return
	}
	f.mu.Lock()
	seqs := make([]uint64, len(candidates))
	for i, c := range candidates {
		seqs[i] = f.lastSeq[fairKey{ns: ns, taskQueue: taskQueue, principal: c.Principal.String()}]
	}
	f.mu.Unlock()

	type item struct {
		rt  storepkg.ReadyTenant
		seq uint64
	}
	items := make([]item, len(candidates))
	for i := range candidates {
		items[i] = item{rt: candidates[i], seq: seqs[i]}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].rt.MaxPriority != items[j].rt.MaxPriority {
			return items[i].rt.MaxPriority > items[j].rt.MaxPriority
		}
		if items[i].rt.ActiveCount != items[j].rt.ActiveCount {
			return items[i].rt.ActiveCount < items[j].rt.ActiveCount
		}
		if items[i].seq != items[j].seq {
			return items[i].seq < items[j].seq
		}
		return items[i].rt.Principal.String() < items[j].rt.Principal.String()
	})
	for i := range items {
		candidates[i] = items[i].rt
	}
}
