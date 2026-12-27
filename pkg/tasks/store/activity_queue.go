// Copyright © 2026 Hanzo AI. MIT License.

package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"strings"
	"time"

	"github.com/hanzoai/pgx/v5"
	"github.com/hanzoai/pgx/v5/stdlib"
)

// Activity task status constants mirrored in tasks_activity_queue so partial
// composite indexes isolate active rows from terminal history.
const (
	ActivityStatusScheduled = "ACTIVITY_TASK_STATE_SCHEDULED"
	ActivityStatusStarted   = "ACTIVITY_TASK_STATE_STARTED"
	ActivityStatusPaused    = "ACTIVITY_TASK_STATE_PAUSED"
	ActivityStatusCompleted = "ACTIVITY_TASK_STATE_COMPLETED"
	ActivityStatusFailed    = "ACTIVITY_TASK_STATE_FAILED"
	ActivityStatusCanceled  = "ACTIVITY_TASK_STATE_CANCELED"
)

// ActivityWakeupChannel is the PostgreSQL LISTEN/NOTIFY channel used for
// cross-replica activity wakeups. Durable database state remains authoritative.
const ActivityWakeupChannel = "tasks_activity_wakeup"

// PoolConfig bounds the shared database connection pool. Zero fields keep
// DefaultPoolConfig values when applied via OpenSharedWithPool.
type PoolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// DefaultPoolConfig returns bounded pool settings suitable for a shared
// multi-tenant PostgreSQL database (no per-tenant pools).
func DefaultPoolConfig() PoolConfig {
	return PoolConfig{
		MaxOpenConns:    32,
		MaxIdleConns:    16,
		ConnMaxLifetime: 30 * time.Minute,
		ConnMaxIdleTime: 5 * time.Minute,
	}
}

// ActivityQueueEntry holds the indexed scheduling and lease metadata for an
// active (SCHEDULED or leased STARTED) standalone activity.
type ActivityQueueEntry struct {
	Principal      Principal
	Namespace      string
	ActivityID     string
	RunID          string
	TaskQueue      string
	Status         string
	Priority       int
	ScheduledAtNs  int64
	RunAtNs        int64
	LeaseExpiresNs int64
	LeaseEpoch     int64
	LeaseToken     string
	Identity       string
	Attempt        int
	MaxAttempts    int
	HeartbeatNs    int64
	UpdatedAtNs    int64
}

// ActivityWakeup is a compact wakeup hint broadcast via in-process signaling
// and PostgreSQL LISTEN/NOTIFY. Durable database state is always authoritative.
type ActivityWakeup struct {
	Origin    string `json:"o,omitempty"` // Shared instance originID to skip self-echoes
	Principal string `json:"p,omitempty"`
	Namespace string `json:"n,omitempty"`
	TaskQueue string `json:"q,omitempty"`
	RunAtNs   int64  `json:"r,omitempty"` // > now ⇒ arm next-due timer instead of immediate claim
	Count     int    `json:"c,omitempty"` // number of ready items (<=0 treated as 1)
	Reconcile bool   `json:"x,omitempty"` // true after LISTEN reconnect ⇒ wake all waiters
}

// ActivityQueueAction describes how MutateActivity updates tasks_activity_queue.
type ActivityQueueAction int

const (
	ActivityQueueUpsert ActivityQueueAction = iota
	ActivityQueueDelete
)

// ActivityMutationPlan is returned by a pure in-memory mutation callback and
// applied atomically with the activity's kv and history writes.
type ActivityMutationPlan struct {
	ActJSON  []byte
	HistKey  string
	HistJSON []byte
	Action   ActivityQueueAction
	Entry    ActivityQueueEntry
	Wakeup   *ActivityWakeup
}

// ActivityReapPlan is returned by a pure in-memory reap callback for one
// expired-lease row.
type ActivityReapPlan struct {
	Failed   bool
	Cause    string
	ActJSON  []byte
	HistKey  string
	HistJSON []byte
	Entry    ActivityQueueEntry
	Wakeup   *ActivityWakeup
}

// ActivityReapedEvent describes one expired lease handled during reaping so the
// engine can emit events and update failure streaks after the transaction commits.
type ActivityReapedEvent struct {
	Principal  Principal
	Namespace  string
	ActivityID string
	RunID      string
	TaskQueue  string
	Failed     bool
	Cause      string
	Value      []byte
}

// ActivityClaimResult holds either the atomically claimed activity or the next
// due timestamp (earliest future RunAtNs or LeaseExpiresNs) when none is ready.
type ActivityClaimResult struct {
	Found      bool
	Principal  Principal
	Namespace  string
	ActivityID string
	RunID      string
	TaskQueue  string
	LeaseEpoch int64
	LeaseToken string
	Value      []byte
	NowNs      int64
	NextDueNs  int64
	Reaped     []ActivityReapedEvent
}

// ActivityEnqueueResult reports whether EnqueueActivity created a new activity
// or converged onto an existing idempotency record.
type ActivityEnqueueResult struct {
	Created bool
	Value   []byte
	NowNs   int64
}

// ReadyTenant summarizes a tenant's currently claimable work for multi-tenant
// fair scheduling.
type ReadyTenant struct {
	Principal   Principal
	MaxPriority int
	ActiveCount int64
}

// ActivityClaimMutator mutates one locked SCHEDULED activity JSON into STARTED
// state. It must be pure CPU (no DB calls).
type ActivityClaimMutator func(rawAct []byte, newEpoch int64, newToken string, now time.Time) (actJSON []byte, histKey string, histJSON []byte, leaseExpiresNs int64, heartbeatNs int64, err error)

// ActivityReapMutator transforms one expired-lease STARTED activity JSON into
// either a requeued SCHEDULED row or a terminal FAILED row. Pure CPU only.
type ActivityReapMutator func(p Principal, ns string, rawAct []byte, now time.Time) (ActivityReapPlan, error)

// ActivityMutator validates and transforms one locked activity JSON. Pure CPU only.
type ActivityMutator func(rawAct []byte, qEntry *ActivityQueueEntry, now time.Time) (ActivityMutationPlan, error)

// NewLeaseToken generates a 128-bit cryptographically random fencing token.
func NewLeaseToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func isActivityTerminalStatus(status string) bool {
	switch status {
	case ActivityStatusCompleted, ActivityStatusFailed, ActivityStatusCanceled:
		return true
	}
	return false
}

// activityQueueSchema returns the DDL for tasks_activity_queue and its
// composite partial indexes on Shared (Postgres or SQLite).
func (s *Shared) activityQueueSchema() []string {
	text := "TEXT"
	if s.pg {
		text = `TEXT COLLATE "C"`
	}
	return []string{
		`CREATE TABLE IF NOT EXISTS tasks_activity_queue (
			principal        ` + text + ` NOT NULL,
			namespace        ` + text + ` NOT NULL,
			activity_id      ` + text + ` NOT NULL,
			run_id           ` + text + ` NOT NULL,
			task_queue       ` + text + ` NOT NULL,
			status           ` + text + ` NOT NULL,
			priority         INTEGER NOT NULL DEFAULT 0,
			scheduled_at_ns  BIGINT NOT NULL,
			run_at_ns        BIGINT NOT NULL,
			lease_expires_ns BIGINT NOT NULL DEFAULT 0,
			lease_epoch      BIGINT NOT NULL DEFAULT 0,
			lease_token      TEXT NOT NULL DEFAULT '',
			identity         TEXT NOT NULL DEFAULT '',
			attempt          INTEGER NOT NULL DEFAULT 1,
			max_attempts     INTEGER NOT NULL DEFAULT 0,
			heartbeat_ns     BIGINT NOT NULL DEFAULT 0,
			updated_at_ns    BIGINT NOT NULL,
			PRIMARY KEY (principal, namespace, activity_id, run_id)
		)`,
		// Specific-queue claim index: priority DESC, run_at_ns ASC, scheduled_at_ns ASC.
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_claim
			ON tasks_activity_queue (principal, namespace, task_queue, priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC)
			WHERE status = '` + ActivityStatusScheduled + `'`,
		// Wildcard (any task_queue) claim index.
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_claim_any
			ON tasks_activity_queue (principal, namespace, priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC)
			WHERE status = '` + ActivityStatusScheduled + `'`,
		// Specific-queue next-due deferred/scheduled index.
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_due
			ON tasks_activity_queue (principal, namespace, task_queue, run_at_ns ASC)
			WHERE status = '` + ActivityStatusScheduled + `'`,
		// Any-queue next-due deferred/scheduled index.
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_due_any
			ON tasks_activity_queue (principal, namespace, run_at_ns ASC)
			WHERE status = '` + ActivityStatusScheduled + `'`,
		// Specific-queue expired-lease & next-lease-expiry index (ignores presence rows where lease_expires_ns=0).
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_lease_q
			ON tasks_activity_queue (principal, namespace, task_queue, lease_expires_ns ASC)
			WHERE status = '` + ActivityStatusStarted + `' AND lease_expires_ns > 0`,
		// Namespace-wide expired-lease & next-lease-expiry index.
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_lease
			ON tasks_activity_queue (principal, namespace, lease_expires_ns ASC)
			WHERE status = '` + ActivityStatusStarted + `' AND lease_expires_ns > 0`,
		// Global expired-lease index for cross-tenant leader sweep.
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_lease_global
			ON tasks_activity_queue (lease_expires_ns ASC)
			WHERE status = '` + ActivityStatusStarted + `' AND lease_expires_ns > 0`,
		// Cross-tenant fair scheduling index.
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_fair
			ON tasks_activity_queue (namespace, task_queue, priority DESC, run_at_ns ASC, principal)
			WHERE status = '` + ActivityStatusScheduled + `'`,
		// Active in-flight count per tenant for fair scheduling.
		`CREATE INDEX IF NOT EXISTS idx_tasks_act_q_active_tenant
			ON tasks_activity_queue (namespace, principal)
			WHERE status = '` + ActivityStatusStarted + `'`,
	}
}

// shardActivityQueueSchema is the SQLite DDL for per-shard activity indexing.
const shardActivityQueueSchema = `
CREATE TABLE IF NOT EXISTS tasks_activity_queue (
  namespace        TEXT NOT NULL,
  activity_id      TEXT NOT NULL,
  run_id           TEXT NOT NULL,
  task_queue       TEXT NOT NULL,
  status           TEXT NOT NULL,
  priority         INTEGER NOT NULL DEFAULT 0,
  scheduled_at_ns  INTEGER NOT NULL,
  run_at_ns        INTEGER NOT NULL,
  lease_expires_ns INTEGER NOT NULL DEFAULT 0,
  lease_epoch      INTEGER NOT NULL DEFAULT 0,
  lease_token      TEXT NOT NULL DEFAULT '',
  identity         TEXT NOT NULL DEFAULT '',
  attempt          INTEGER NOT NULL DEFAULT 1,
  max_attempts     INTEGER NOT NULL DEFAULT 0,
  heartbeat_ns     INTEGER NOT NULL DEFAULT 0,
  updated_at_ns    INTEGER NOT NULL,
  PRIMARY KEY (namespace, activity_id, run_id)
);

CREATE INDEX IF NOT EXISTS idx_shard_act_q_claim
  ON tasks_activity_queue (namespace, task_queue, priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC)
  WHERE status = 'ACTIVITY_TASK_STATE_SCHEDULED';

CREATE INDEX IF NOT EXISTS idx_shard_act_q_claim_any
  ON tasks_activity_queue (namespace, priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC)
  WHERE status = 'ACTIVITY_TASK_STATE_SCHEDULED';

CREATE INDEX IF NOT EXISTS idx_shard_act_q_due
  ON tasks_activity_queue (namespace, task_queue, run_at_ns ASC)
  WHERE status = 'ACTIVITY_TASK_STATE_SCHEDULED';

CREATE INDEX IF NOT EXISTS idx_shard_act_q_due_any
  ON tasks_activity_queue (namespace, run_at_ns ASC)
  WHERE status = 'ACTIVITY_TASK_STATE_SCHEDULED';

CREATE INDEX IF NOT EXISTS idx_shard_act_q_lease_q
  ON tasks_activity_queue (namespace, task_queue, lease_expires_ns ASC)
  WHERE status = 'ACTIVITY_TASK_STATE_STARTED' AND lease_expires_ns > 0;

CREATE INDEX IF NOT EXISTS idx_shard_act_q_lease
  ON tasks_activity_queue (namespace, lease_expires_ns ASC)
  WHERE status = 'ACTIVITY_TASK_STATE_STARTED' AND lease_expires_ns > 0;
`

// actDocProjection extracts only the queue-index fields from a StandaloneActivity
// JSON document for one-time migration backfill, PutMany, and replicated applyFrame.
type actDocProjection struct {
	Execution struct {
		WorkflowId string `json:"workflowId"`
		RunId      string `json:"runId"`
	} `json:"execution"`
	TaskQueue        string `json:"taskQueue"`
	Status           string `json:"status"`
	Priority         int    `json:"priority"`
	StartTime        string `json:"startTime"`
	NotBefore        string `json:"notBefore"`
	LeaseExpiry      string `json:"leaseExpiry"`
	LeaseEpoch       int64  `json:"leaseEpoch"`
	LeaseToken       string `json:"leaseToken"`
	Identity         string `json:"identity"`
	Attempt          int    `json:"attempt"`
	MaximumAttempts  int    `json:"maximumAttempts"`
	HeartbeatTimeout string `json:"heartbeatTimeout"`
}

func parseTimestampNs(s string) int64 {
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().UnixNano()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().UnixNano()
	}
	return 0
}

// ParseActKey splits "act/<ns>/<activityId>/<runId>".
func ParseActKey(key string) (ns, activityID, runID string, ok bool) {
	if !strings.HasPrefix(key, "act/") {
		return "", "", "", false
	}
	rest := key[4:]
	i := strings.IndexByte(rest, '/')
	if i <= 0 {
		return "", "", "", false
	}
	ns = rest[:i]
	rest = rest[i+1:]
	j := strings.LastIndexByte(rest, '/')
	if j <= 0 || j == len(rest)-1 {
		return "", "", "", false
	}
	return ns, rest[:j], rest[j+1:], true
}

// ParseActivityQueueEntry builds an ActivityQueueEntry from a kv row under "act/".
// Returns (entry, true) if the activity is active and should be present in
// tasks_activity_queue, or (_, false) if terminal or presence-only.
func ParseActivityQueueEntry(p Principal, key string, raw []byte) (ActivityQueueEntry, bool) {
	ns, actID, runID, ok := ParseActKey(key)
	if !ok {
		return ActivityQueueEntry{}, false
	}
	var doc actDocProjection
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ActivityQueueEntry{}, false
	}
	if isActivityTerminalStatus(doc.Status) {
		return ActivityQueueEntry{}, false
	}
	leaseExpNs := parseTimestampNs(doc.LeaseExpiry)
	// Presence-only STARTED rows have no lease and are never claimed or reaped.
	if doc.Status == ActivityStatusStarted && leaseExpNs == 0 {
		return ActivityQueueEntry{}, false
	}
	if doc.Status != ActivityStatusScheduled && doc.Status != ActivityStatusStarted {
		return ActivityQueueEntry{}, false
	}
	schedNs := parseTimestampNs(doc.StartTime)
	if schedNs == 0 {
		schedNs = time.Now().UTC().UnixNano()
	}
	runAtNs := schedNs
	if nbNs := parseTimestampNs(doc.NotBefore); nbNs > runAtNs {
		runAtNs = nbNs
	}
	if doc.Status == ActivityStatusStarted {
		runAtNs = 0
	}
	var hbNs int64
	if d, err := time.ParseDuration(doc.HeartbeatTimeout); err == nil && d > 0 {
		hbNs = d.Nanoseconds()
	}
	tq := doc.TaskQueue
	if tq == "" {
		tq = "default"
	}
	attempt := doc.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	return ActivityQueueEntry{
		Principal:      p,
		Namespace:      ns,
		ActivityID:     actID,
		RunID:          runID,
		TaskQueue:      tq,
		Status:         doc.Status,
		Priority:       doc.Priority,
		ScheduledAtNs:  schedNs,
		RunAtNs:        runAtNs,
		LeaseExpiresNs: leaseExpNs,
		LeaseEpoch:     doc.LeaseEpoch,
		LeaseToken:     doc.LeaseToken,
		Identity:       doc.Identity,
		Attempt:        attempt,
		MaxAttempts:    doc.MaximumAttempts,
		HeartbeatNs:    hbNs,
		UpdatedAtNs:    time.Now().UTC().UnixNano(),
	}, true
}

// ── Shared (PostgreSQL + SQLite) implementation ─────────────────────────────

func (s *Shared) nowNsTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	if !s.pg {
		return time.Now().UTC().UnixNano(), nil
	}
	var ns int64
	if err := tx.QueryRowContext(ctx, `SELECT FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000000000)::bigint`).Scan(&ns); err != nil {
		return 0, err
	}
	return ns, nil
}

func (s *Shared) notifyWakeupTx(ctx context.Context, tx *sql.Tx, w ActivityWakeup) {
	if !s.pg || s.disableNotify.Load() {
		return
	}
	w.Origin = s.originID
	payload, err := json.Marshal(w)
	if err != nil {
		return
	}
	_, _ = tx.ExecContext(ctx, `SELECT pg_notify($1, $2)`, ActivityWakeupChannel, string(payload))
	s.notifySent.Add(1)
}

func (s *Shared) acquireClaimSlot(ctx context.Context) error {
	if s.claimSem == nil {
		return nil
	}
	select {
	case s.claimSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Shared) releaseClaimSlot() {
	if s.claimSem != nil {
		<-s.claimSem
	}
}

func (s *Shared) runTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if s.pg {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	// SQLite: serialize in-process writers and retry cross-handle SQLITE_BUSY.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for attempt := 0; ; attempt++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			if attempt >= 40 || ctx.Err() != nil || !isSQLiteBusy(err) {
				return err
			}
			sleepRetry(ctx, attempt)
			continue
		}
		err = fn(tx)
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
		if err == nil {
			return nil
		}
		if attempt >= 40 || ctx.Err() != nil || !isSQLiteBusy(err) {
			return err
		}
		sleepRetry(ctx, attempt)
	}
}

func sleepRetry(ctx context.Context, attempt int) {
	base := min(time.Duration(1+attempt*2)*time.Millisecond, 25*time.Millisecond)
	jitter := time.Duration(mrand.IntN(int(base) + 1))
	t := time.NewTimer(base + jitter)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func upsertQueueRowTx(ctx context.Context, tx *sql.Tx, e ActivityQueueEntry) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO tasks_activity_queue (
			principal, namespace, activity_id, run_id, task_queue, status,
			priority, scheduled_at_ns, run_at_ns, lease_expires_ns,
			lease_epoch, lease_token, identity, attempt, max_attempts,
			heartbeat_ns, updated_at_ns
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		ON CONFLICT (principal, namespace, activity_id, run_id) DO UPDATE SET
			task_queue       = excluded.task_queue,
			status           = excluded.status,
			priority         = excluded.priority,
			scheduled_at_ns  = excluded.scheduled_at_ns,
			run_at_ns        = excluded.run_at_ns,
			lease_expires_ns = excluded.lease_expires_ns,
			lease_epoch      = excluded.lease_epoch,
			lease_token      = excluded.lease_token,
			identity         = excluded.identity,
			attempt          = excluded.attempt,
			max_attempts     = excluded.max_attempts,
			heartbeat_ns     = excluded.heartbeat_ns,
			updated_at_ns    = excluded.updated_at_ns`,
		e.Principal.String(), e.Namespace, e.ActivityID, e.RunID, e.TaskQueue, e.Status,
		e.Priority, e.ScheduledAtNs, e.RunAtNs, e.LeaseExpiresNs,
		e.LeaseEpoch, e.LeaseToken, e.Identity, e.Attempt, e.MaxAttempts,
		e.HeartbeatNs, e.UpdatedAtNs,
	)
	return err
}

func deleteQueueRowTx(ctx context.Context, tx *sql.Tx, p Principal, ns, actID, runID string) error {
	_, err := tx.ExecContext(ctx,
		`DELETE FROM tasks_activity_queue WHERE principal = $1 AND namespace = $2 AND activity_id = $3 AND run_id = $4`,
		p.String(), ns, actID, runID,
	)
	return err
}

// EnqueueActivity atomically checks idempotency (when idemKey != ""), writes
// act/ + ahist/ + aidem/ rows to tasks_kv, indexes the activity in
// tasks_activity_queue, and emits a transactional Postgres NOTIFY.
func (s *Shared) EnqueueActivity(
	ctx context.Context,
	p Principal,
	idemKey string,
	build func(now time.Time) (entry ActivityQueueEntry, actKey string, actJSON []byte, histKey string, histJSON []byte, idemJSON []byte, err error),
) (ActivityEnqueueResult, error) {
	if s.closed.Load() {
		return ActivityEnqueueResult{}, ErrClosed
	}
	s.actQueries.Add(1)
	var out ActivityEnqueueResult
	err := s.runTx(ctx, func(tx *sql.Tx) error {
		nowNs, err := s.nowNsTx(ctx, tx)
		if err != nil {
			return err
		}
		out.NowNs = nowNs
		now := time.Unix(0, nowNs).UTC()

		entry, actKey, actJSON, histKey, histJSON, idemJSON, err := build(now)
		if err != nil {
			return err
		}
		pStr := p.String()
		if idemKey != "" {
			if _, err := s.check(idemKey); err != nil {
				return err
			}
			// Atomic idempotency claim: ON CONFLICT DO NOTHING blocks on PG until a
			// concurrent inserter commits, then yields 0 rows so we return the winner.
			res, err := tx.ExecContext(ctx,
				`INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('aidem', $1, $2, $3, $4)
				 ON CONFLICT (kind, principal, key) DO NOTHING`,
				pStr, idemKey, idemJSON, nowNs,
			)
			if err != nil {
				return err
			}
			affected, _ := res.RowsAffected()
			if affected == 0 {
				var prevIdem []byte
				if err := tx.QueryRowContext(ctx,
					`SELECT value FROM tasks_kv WHERE kind = 'aidem' AND principal = $1 AND key = $2`,
					pStr, idemKey,
				).Scan(&prevIdem); err == nil {
					var idRec struct {
						RunId string `json:"runId"`
					}
					if json.Unmarshal(prevIdem, &idRec) == nil && idRec.RunId != "" {
						prevActKey := fmt.Sprintf("act/%s/%s/%s", entry.Namespace, entry.ActivityID, idRec.RunId)
						var existing []byte
						if err := tx.QueryRowContext(ctx,
							`SELECT value FROM tasks_kv WHERE kind = 'act' AND principal = $1 AND key = $2`,
							pStr, prevActKey,
						).Scan(&existing); err == nil {
							out.Created = false
							out.Value = existing
							return nil
						}
					}
				}
				// Prior activity row was purged; overwrite aidem with the new run.
				if _, err := tx.ExecContext(ctx,
					`UPDATE tasks_kv SET value = $1, upd = $2 WHERE kind = 'aidem' AND principal = $3 AND key = $4`,
					idemJSON, nowNs, pStr, idemKey,
				); err != nil {
					return err
				}
			}
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('act', $1, $2, $3, $4)
			 ON CONFLICT (kind, principal, key) DO UPDATE SET value = excluded.value, upd = excluded.upd`,
			pStr, actKey, actJSON, nowNs,
		); err != nil {
			return err
		}
		if histKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('ahist', $1, $2, $3, $4)
				 ON CONFLICT (kind, principal, key) DO UPDATE SET value = excluded.value, upd = excluded.upd`,
				pStr, histKey, histJSON, nowNs,
			); err != nil {
				return err
			}
		}
		entry.Principal = p
		entry.UpdatedAtNs = nowNs
		if err := upsertQueueRowTx(ctx, tx, entry); err != nil {
			return err
		}
		runAtHint := int64(0)
		if entry.RunAtNs > nowNs {
			runAtHint = entry.RunAtNs
		}
		s.notifyWakeupTx(ctx, tx, ActivityWakeup{
			Principal: pStr,
			Namespace: entry.Namespace,
			TaskQueue: entry.TaskQueue,
			RunAtNs:   runAtHint,
			Count:     1,
		})
		out.Created = true
		out.Value = actJSON
		return nil
	})
	return out, err
}

// ClaimActivity atomically reaps a bounded batch of expired leases and claims
// the single highest-priority ready activity in (p, ns, taskQueue) using
// FOR UPDATE SKIP LOCKED on PostgreSQL and a serialized transaction on SQLite.
// When no activity is ready, it also returns NextDueNs from index-only probes
// in the same transaction.
func (s *Shared) ClaimActivity(
	ctx context.Context,
	p Principal,
	ns, taskQueue, identity string,
	maxReap int,
	reapFn ActivityReapMutator,
	claimFn ActivityClaimMutator,
) (ActivityClaimResult, error) {
	return s.ClaimActivityRef(ctx, p, ns, taskQueue, identity, ActivityRef{}, maxReap, reapFn, claimFn)
}

// ClaimActivityRef is ClaimActivity for one named activity: it is claimed if it is
// still ready on the queue, and nothing else is. The zero ref is any activity.
func (s *Shared) ClaimActivityRef(
	ctx context.Context,
	p Principal,
	ns, taskQueue, identity string,
	only ActivityRef,
	maxReap int,
	reapFn ActivityReapMutator,
	claimFn ActivityClaimMutator,
) (ActivityClaimResult, error) {
	if s.closed.Load() {
		return ActivityClaimResult{}, ErrClosed
	}
	if err := s.acquireClaimSlot(ctx); err != nil {
		return ActivityClaimResult{}, err
	}
	defer s.releaseClaimSlot()
	s.actQueries.Add(1)

	if maxReap <= 0 {
		maxReap = 16
	}
	var out ActivityClaimResult
	err := s.runTx(ctx, func(tx *sql.Tx) error {
		nowNs, err := s.nowNsTx(ctx, tx)
		if err != nil {
			return err
		}
		out = ActivityClaimResult{NowNs: nowNs}
		now := time.Unix(0, nowNs).UTC()
		pStr := p.String()

		// 1. Bounded expired-lease reap using the partial lease index.
		reaped, err := s.reapExpiredTx(ctx, tx, p, ns, taskQueue, nowNs, maxReap, reapFn)
		if err != nil {
			return err
		}
		out.Reaped = reaped

		// 2. Indexed single-row atomic claim on tasks_activity_queue (pure partial
		// index scan; never touches tasks_kv when empty).
		var q string
		var args []any
		if taskQueue != "" {
			q = `SELECT activity_id, run_id, task_queue, lease_epoch
				FROM tasks_activity_queue
				WHERE principal = $1
				  AND namespace = $2
				  AND task_queue = $3
				  AND status = '` + ActivityStatusScheduled + `'
				  AND run_at_ns <= $4
				ORDER BY priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC
				LIMIT 1`
			args = []any{pStr, ns, taskQueue, nowNs}
		} else {
			q = `SELECT activity_id, run_id, task_queue, lease_epoch
				FROM tasks_activity_queue
				WHERE principal = $1
				  AND namespace = $2
				  AND status = '` + ActivityStatusScheduled + `'
				  AND run_at_ns <= $3
				ORDER BY priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC
				LIMIT 1`
			args = []any{pStr, ns, nowNs}
		}
		if only != (ActivityRef{}) {
			q = `SELECT activity_id, run_id, task_queue, lease_epoch
				FROM tasks_activity_queue
				WHERE principal = $1
				  AND namespace = $2
				  AND activity_id = $3
				  AND run_id = $4
				  AND status = '` + ActivityStatusScheduled + `'
				  AND run_at_ns <= $5
				  AND ($6 = '' OR task_queue = $6)`
			args = []any{pStr, ns, only.ActivityID, only.RunID, nowNs, taskQueue}
		}
		if s.pg {
			q += ` FOR UPDATE SKIP LOCKED`
		}

		var actID, runID, tq string
		var curEpoch int64
		err = tx.QueryRowContext(ctx, q, args...).Scan(&actID, &runID, &tq, &curEpoch)
		if errors.Is(err, sql.ErrNoRows) {
			nextDue, nerr := s.nextDueTx(ctx, tx, pStr, ns, taskQueue, nowNs)
			if nerr != nil {
				return nerr
			}
			out.NextDueNs = nextDue
			return nil
		}
		if err != nil {
			return err
		}

		actKey := fmt.Sprintf("act/%s/%s/%s", ns, actID, runID)
		var rawAct []byte
		if err := tx.QueryRowContext(ctx,
			`SELECT value FROM tasks_kv WHERE kind = 'act' AND principal = $1 AND key = $2`,
			pStr, actKey,
		).Scan(&rawAct); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				// Orphan queue entry (activity row deleted); clean it up.
				_ = deleteQueueRowTx(ctx, tx, p, ns, actID, runID)
				return nil
			}
			return err
		}

		newEpoch := curEpoch + 1
		newToken := NewLeaseToken()
		actJSON, histKey, histJSON, leaseExpiresNs, heartbeatNs, err := claimFn(rawAct, newEpoch, newToken, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks_activity_queue
			SET status = $1,
			    identity = $2,
			    run_at_ns = 0,
			    lease_expires_ns = $3,
			    lease_epoch = $4,
			    lease_token = $5,
			    heartbeat_ns = $6,
			    updated_at_ns = $7
			WHERE principal = $8 AND namespace = $9 AND activity_id = $10 AND run_id = $11`,
			ActivityStatusStarted, identity, leaseExpiresNs, newEpoch, newToken, heartbeatNs, nowNs,
			pStr, ns, actID, runID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE tasks_kv SET value = $1, upd = $2 WHERE kind = 'act' AND principal = $3 AND key = $4`,
			actJSON, nowNs, pStr, actKey,
		); err != nil {
			return err
		}
		if histKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('ahist', $1, $2, $3, $4)
				 ON CONFLICT (kind, principal, key) DO UPDATE SET value = excluded.value, upd = excluded.upd`,
				pStr, histKey, histJSON, nowNs,
			); err != nil {
				return err
			}
		}

		// If additional leases were reaped beyond the one we just claimed, notify peers.
		extraRequeued := 0
		for _, r := range reaped {
			if !r.Failed && (r.ActivityID != actID || r.RunID != runID) {
				extraRequeued++
			}
		}
		if extraRequeued > 0 {
			s.notifyWakeupTx(ctx, tx, ActivityWakeup{
				Principal: pStr,
				Namespace: ns,
				TaskQueue: taskQueue,
				Count:     extraRequeued,
			})
		}

		out.Found = true
		out.Principal = p
		out.Namespace = ns
		out.ActivityID = actID
		out.RunID = runID
		out.TaskQueue = tq
		out.LeaseEpoch = newEpoch
		out.LeaseToken = newToken
		out.Value = actJSON
		return nil
	})
	return out, err
}

func (s *Shared) reapExpiredTx(
	ctx context.Context,
	tx *sql.Tx,
	p Principal,
	ns, taskQueue string,
	nowNs int64,
	limit int,
	reapFn ActivityReapMutator,
) ([]ActivityReapedEvent, error) {
	if reapFn == nil || limit <= 0 {
		return nil, nil
	}
	pStr := p.String()
	var q string
	var args []any
	if taskQueue != "" {
		q = `SELECT activity_id, run_id, task_queue
			FROM tasks_activity_queue
			WHERE principal = $1
			  AND namespace = $2
			  AND task_queue = $3
			  AND status = '` + ActivityStatusStarted + `'
			  AND lease_expires_ns > 0
			  AND lease_expires_ns < $4
			ORDER BY lease_expires_ns ASC
			LIMIT $5`
		args = []any{pStr, ns, taskQueue, nowNs, limit}
	} else {
		q = `SELECT activity_id, run_id, task_queue
			FROM tasks_activity_queue
			WHERE principal = $1
			  AND namespace = $2
			  AND status = '` + ActivityStatusStarted + `'
			  AND lease_expires_ns > 0
			  AND lease_expires_ns < $3
			ORDER BY lease_expires_ns ASC
			LIMIT $4`
		args = []any{pStr, ns, nowNs, limit}
	}
	if s.pg {
		q += ` FOR UPDATE SKIP LOCKED`
	}

	type expiredRow struct {
		actID, runID, tq string
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var batch []expiredRow
	for rows.Next() {
		var r expiredRow
		if err := rows.Scan(&r.actID, &r.runID, &r.tq); err != nil {
			_ = rows.Close()
			return nil, err
		}
		batch = append(batch, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(batch) == 0 {
		return nil, nil
	}

	now := time.Unix(0, nowNs).UTC()
	var events []ActivityReapedEvent
	for _, r := range batch {
		actKey := fmt.Sprintf("act/%s/%s/%s", ns, r.actID, r.runID)
		var raw []byte
		if err := tx.QueryRowContext(ctx,
			`SELECT value FROM tasks_kv WHERE kind = 'act' AND principal = $1 AND key = $2`,
			pStr, actKey,
		).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				_ = deleteQueueRowTx(ctx, tx, p, ns, r.actID, r.runID)
				continue
			}
			return nil, err
		}
		plan, err := reapFn(p, ns, raw, now)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE tasks_kv SET value = $1, upd = $2 WHERE kind = 'act' AND principal = $3 AND key = $4`,
			plan.ActJSON, nowNs, pStr, actKey,
		); err != nil {
			return nil, err
		}
		if plan.HistKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('ahist', $1, $2, $3, $4)
				 ON CONFLICT (kind, principal, key) DO UPDATE SET value = excluded.value, upd = excluded.upd`,
				pStr, plan.HistKey, plan.HistJSON, nowNs,
			); err != nil {
				return nil, err
			}
		}
		if plan.Failed {
			if err := deleteQueueRowTx(ctx, tx, p, ns, r.actID, r.runID); err != nil {
				return nil, err
			}
		} else {
			plan.Entry.Principal = p
			plan.Entry.UpdatedAtNs = nowNs
			if err := upsertQueueRowTx(ctx, tx, plan.Entry); err != nil {
				return nil, err
			}
		}
		events = append(events, ActivityReapedEvent{
			Principal:  p,
			Namespace:  ns,
			ActivityID: r.actID,
			RunID:      r.runID,
			TaskQueue:  r.tq,
			Failed:     plan.Failed,
			Cause:      plan.Cause,
			Value:      plan.ActJSON,
		})
	}
	return events, nil
}

// ReapExpiredActivities reaps up to limit expired leases for (p, ns, taskQueue).
func (s *Shared) ReapExpiredActivities(
	ctx context.Context,
	p Principal,
	ns, taskQueue string,
	limit int,
	reapFn ActivityReapMutator,
) ([]ActivityReapedEvent, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if limit <= 0 {
		limit = 64
	}
	s.actQueries.Add(1)
	var events []ActivityReapedEvent
	err := s.runTx(ctx, func(tx *sql.Tx) error {
		nowNs, err := s.nowNsTx(ctx, tx)
		if err != nil {
			return err
		}
		ev, err := s.reapExpiredTx(ctx, tx, p, ns, taskQueue, nowNs, limit, reapFn)
		if err != nil {
			return err
		}
		events = ev
		// Notify any requeued tasks.
		counts := map[string]int{}
		for _, e := range ev {
			if !e.Failed {
				counts[e.TaskQueue]++
			}
		}
		for tq, c := range counts {
			s.notifyWakeupTx(ctx, tx, ActivityWakeup{
				Principal: p.String(),
				Namespace: ns,
				TaskQueue: tq,
				Count:     c,
			})
		}
		return nil
	})
	return events, err
}

// ReapExpiredActivitiesGlobal reaps up to limit expired leases across ALL
// principals and namespaces using idx_tasks_act_q_lease_global.
func (s *Shared) ReapExpiredActivitiesGlobal(
	ctx context.Context,
	limit int,
	reapFn ActivityReapMutator,
) ([]ActivityReapedEvent, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if limit <= 0 {
		limit = 256
	}
	s.actQueries.Add(1)
	var events []ActivityReapedEvent
	err := s.runTx(ctx, func(tx *sql.Tx) error {
		nowNs, err := s.nowNsTx(ctx, tx)
		if err != nil {
			return err
		}
		q := `SELECT principal, namespace, activity_id, run_id, task_queue
			FROM tasks_activity_queue
			WHERE status = '` + ActivityStatusStarted + `'
			  AND lease_expires_ns > 0
			  AND lease_expires_ns < $1
			ORDER BY lease_expires_ns ASC
			LIMIT $2`
		if s.pg {
			q += ` FOR UPDATE SKIP LOCKED`
		}
		type expiredRow struct {
			pStr, ns, actID, runID, tq string
		}
		rows, err := tx.QueryContext(ctx, q, nowNs, limit)
		if err != nil {
			return err
		}
		var batch []expiredRow
		for rows.Next() {
			var r expiredRow
			if err := rows.Scan(&r.pStr, &r.ns, &r.actID, &r.runID, &r.tq); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		now := time.Unix(0, nowNs).UTC()
		type wKey struct{ p, ns, tq string }
		wakeCounts := map[wKey]int{}
		for _, r := range batch {
			p, perr := ParsePrincipal(r.pStr)
			if perr != nil {
				continue
			}
			actKey := fmt.Sprintf("act/%s/%s/%s", r.ns, r.actID, r.runID)
			var raw []byte
			if err := tx.QueryRowContext(ctx,
				`SELECT value FROM tasks_kv WHERE kind = 'act' AND principal = $1 AND key = $2`,
				r.pStr, actKey,
			).Scan(&raw); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					_ = deleteQueueRowTx(ctx, tx, p, r.ns, r.actID, r.runID)
					continue
				}
				return err
			}
			plan, err := reapFn(p, r.ns, raw, now)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE tasks_kv SET value = $1, upd = $2 WHERE kind = 'act' AND principal = $3 AND key = $4`,
				plan.ActJSON, nowNs, r.pStr, actKey,
			); err != nil {
				return err
			}
			if plan.HistKey != "" {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('ahist', $1, $2, $3, $4)
					 ON CONFLICT (kind, principal, key) DO UPDATE SET value = excluded.value, upd = excluded.upd`,
					r.pStr, plan.HistKey, plan.HistJSON, nowNs,
				); err != nil {
					return err
				}
			}
			if plan.Failed {
				if err := deleteQueueRowTx(ctx, tx, p, r.ns, r.actID, r.runID); err != nil {
					return err
				}
			} else {
				plan.Entry.Principal = p
				plan.Entry.UpdatedAtNs = nowNs
				if err := upsertQueueRowTx(ctx, tx, plan.Entry); err != nil {
					return err
				}
				wakeCounts[wKey{r.pStr, r.ns, r.tq}]++
			}
			events = append(events, ActivityReapedEvent{
				Principal:  p,
				Namespace:  r.ns,
				ActivityID: r.actID,
				RunID:      r.runID,
				TaskQueue:  r.tq,
				Failed:     plan.Failed,
				Cause:      plan.Cause,
				Value:      plan.ActJSON,
			})
		}
		for k, c := range wakeCounts {
			s.notifyWakeupTx(ctx, tx, ActivityWakeup{
				Principal: k.p,
				Namespace: k.ns,
				TaskQueue: k.tq,
				Count:     c,
			})
		}
		return nil
	})
	return events, err
}

func (s *Shared) nextDueTx(ctx context.Context, tx *sql.Tx, pStr, ns, taskQueue string, nowNs int64) (int64, error) {
	var schedDue, leaseDue sql.NullInt64
	if taskQueue != "" {
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(run_at_ns) FROM tasks_activity_queue
			 WHERE principal = $1 AND namespace = $2 AND task_queue = $3
			   AND status = '`+ActivityStatusScheduled+`' AND run_at_ns > $4`,
			pStr, ns, taskQueue, nowNs,
		).Scan(&schedDue); err != nil {
			return 0, err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
			 WHERE principal = $1 AND namespace = $2 AND task_queue = $3
			   AND status = '`+ActivityStatusStarted+`' AND lease_expires_ns > 0`,
			pStr, ns, taskQueue,
		).Scan(&leaseDue); err != nil {
			return 0, err
		}
	} else {
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(run_at_ns) FROM tasks_activity_queue
			 WHERE principal = $1 AND namespace = $2
			   AND status = '`+ActivityStatusScheduled+`' AND run_at_ns > $3`,
			pStr, ns, nowNs,
		).Scan(&schedDue); err != nil {
			return 0, err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
			 WHERE principal = $1 AND namespace = $2
			   AND status = '`+ActivityStatusStarted+`' AND lease_expires_ns > 0`,
			pStr, ns,
		).Scan(&leaseDue); err != nil {
			return 0, err
		}
	}
	return minPositive(schedDue, leaseDue), nil
}

func minPositive(a, b sql.NullInt64) int64 {
	var best int64
	if a.Valid && a.Int64 > 0 {
		best = a.Int64
	}
	if b.Valid && b.Int64 > 0 && (best == 0 || b.Int64 < best) {
		best = b.Int64
	}
	return best
}

// NextActivityDue returns the earliest future run_at_ns or lease_expires_ns
// for (p, ns, taskQueue) along with the store's current timestamp.
func (s *Shared) NextActivityDue(ctx context.Context, p Principal, ns, taskQueue string) (nextDueNs, nowNs int64, err error) {
	if s.closed.Load() {
		return 0, 0, ErrClosed
	}
	s.actQueries.Add(1)
	err = s.runTx(ctx, func(tx *sql.Tx) error {
		var nerr error
		nowNs, nerr = s.nowNsTx(ctx, tx)
		if nerr != nil {
			return nerr
		}
		nextDueNs, nerr = s.nextDueTx(ctx, tx, p.String(), ns, taskQueue, nowNs)
		return nerr
	})
	return nextDueNs, nowNs, err
}

// MutateActivity atomically locks one standalone activity row, invokes mutateFn,
// persists updated act/ + ahist/ + tasks_activity_queue changes in one
// transaction, and emits a transactional Postgres NOTIFY if Wakeup != nil.
func (s *Shared) MutateActivity(
	ctx context.Context,
	p Principal,
	ns, activityID, runID string,
	mutateFn ActivityMutator,
) ([]byte, *ActivityWakeup, error) {
	if s.closed.Load() {
		return nil, nil, ErrClosed
	}
	s.actQueries.Add(1)
	pStr := p.String()
	actKey := fmt.Sprintf("act/%s/%s/%s", ns, activityID, runID)
	var updated []byte
	var wakeup *ActivityWakeup
	err := s.runTx(ctx, func(tx *sql.Tx) error {
		nowNs, err := s.nowNsTx(ctx, tx)
		if err != nil {
			return err
		}
		now := time.Unix(0, nowNs).UTC()

		selKV := `SELECT value FROM tasks_kv WHERE kind = 'act' AND principal = $1 AND key = $2`
		if s.pg {
			selKV += ` FOR UPDATE`
		}
		var rawAct []byte
		err = tx.QueryRowContext(ctx, selKV, pStr, actKey).Scan(&rawAct)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("activity not found")
		}
		if err != nil {
			return err
		}

		selQ := `SELECT task_queue, status, priority, scheduled_at_ns, run_at_ns, lease_expires_ns,
		                lease_epoch, lease_token, identity, attempt, max_attempts, heartbeat_ns, updated_at_ns
		         FROM tasks_activity_queue
		         WHERE principal = $1 AND namespace = $2 AND activity_id = $3 AND run_id = $4`
		if s.pg {
			selQ += ` FOR UPDATE`
		}
		var qe ActivityQueueEntry
		var qePtr *ActivityQueueEntry
		err = tx.QueryRowContext(ctx, selQ, pStr, ns, activityID, runID).Scan(
			&qe.TaskQueue, &qe.Status, &qe.Priority, &qe.ScheduledAtNs, &qe.RunAtNs, &qe.LeaseExpiresNs,
			&qe.LeaseEpoch, &qe.LeaseToken, &qe.Identity, &qe.Attempt, &qe.MaxAttempts, &qe.HeartbeatNs, &qe.UpdatedAtNs,
		)
		if err == nil {
			qe.Principal = p
			qe.Namespace = ns
			qe.ActivityID = activityID
			qe.RunID = runID
			qePtr = &qe
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		plan, err := mutateFn(rawAct, qePtr, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE tasks_kv SET value = $1, upd = $2 WHERE kind = 'act' AND principal = $3 AND key = $4`,
			plan.ActJSON, nowNs, pStr, actKey,
		); err != nil {
			return err
		}
		if plan.HistKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('ahist', $1, $2, $3, $4)
				 ON CONFLICT (kind, principal, key) DO UPDATE SET value = excluded.value, upd = excluded.upd`,
				pStr, plan.HistKey, plan.HistJSON, nowNs,
			); err != nil {
				return err
			}
		}
		if plan.Action == ActivityQueueDelete {
			if err := deleteQueueRowTx(ctx, tx, p, ns, activityID, runID); err != nil {
				return err
			}
		} else {
			plan.Entry.Principal = p
			plan.Entry.UpdatedAtNs = nowNs
			if err := upsertQueueRowTx(ctx, tx, plan.Entry); err != nil {
				return err
			}
		}
		if plan.Wakeup != nil {
			w := *plan.Wakeup
			w.Principal = pStr
			s.notifyWakeupTx(ctx, tx, w)
			wakeup = &w
		}
		updated = plan.ActJSON
		return nil
	})
	return updated, wakeup, err
}

// ReadyTenants returns tenants that currently have claimable SCHEDULED work in
// (ns, taskQueue), along with each tenant's highest ready priority and active
// STARTED count, for multi-tenant fair claiming.
func (s *Shared) ReadyTenants(ctx context.Context, ns, taskQueue string) ([]ReadyTenant, int64, int64, error) {
	if s.closed.Load() {
		return nil, 0, 0, ErrClosed
	}
	s.actQueries.Add(1)
	var out []ReadyTenant
	var nextDueNs, nowNs int64
	err := s.runTx(ctx, func(tx *sql.Tx) error {
		var err error
		nowNs, err = s.nowNsTx(ctx, tx)
		if err != nil {
			return err
		}
		var q string
		var args []any
		if taskQueue != "" {
			q = `WITH ready AS (
					SELECT principal, MAX(priority) AS max_prio
					FROM tasks_activity_queue
					WHERE namespace = $1 AND task_queue = $2
					  AND status = '` + ActivityStatusScheduled + `'
					  AND run_at_ns <= $3
					GROUP BY principal
				),
				active AS (
					SELECT principal, COUNT(*) AS active_n
					FROM tasks_activity_queue
					WHERE namespace = $1
					  AND status = '` + ActivityStatusStarted + `'
					GROUP BY principal
				)
				SELECT r.principal, r.max_prio, COALESCE(a.active_n, 0)
				FROM ready r
				LEFT JOIN active a ON a.principal = r.principal
				ORDER BY r.max_prio DESC, COALESCE(a.active_n, 0) ASC, r.principal ASC`
			args = []any{ns, taskQueue, nowNs}
		} else {
			q = `WITH ready AS (
					SELECT principal, MAX(priority) AS max_prio
					FROM tasks_activity_queue
					WHERE namespace = $1
					  AND status = '` + ActivityStatusScheduled + `'
					  AND run_at_ns <= $2
					GROUP BY principal
				),
				active AS (
					SELECT principal, COUNT(*) AS active_n
					FROM tasks_activity_queue
					WHERE namespace = $1
					  AND status = '` + ActivityStatusStarted + `'
					GROUP BY principal
				)
				SELECT r.principal, r.max_prio, COALESCE(a.active_n, 0)
				FROM ready r
				LEFT JOIN active a ON a.principal = r.principal
				ORDER BY r.max_prio DESC, COALESCE(a.active_n, 0) ASC, r.principal ASC`
			args = []any{ns, nowNs}
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var pStr string
			var maxPrio int
			var activeN int64
			if err := rows.Scan(&pStr, &maxPrio, &activeN); err != nil {
				_ = rows.Close()
				return err
			}
			p, perr := ParsePrincipal(pStr)
			if perr != nil {
				continue
			}
			out = append(out, ReadyTenant{Principal: p, MaxPriority: maxPrio, ActiveCount: activeN})
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(out) == 0 {
			var schedDue, leaseDue sql.NullInt64
			if taskQueue != "" {
				_ = tx.QueryRowContext(ctx,
					`SELECT MIN(run_at_ns) FROM tasks_activity_queue
					 WHERE namespace = $1 AND task_queue = $2 AND status = '`+ActivityStatusScheduled+`' AND run_at_ns > $3`,
					ns, taskQueue, nowNs,
				).Scan(&schedDue)
				_ = tx.QueryRowContext(ctx,
					`SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
					 WHERE namespace = $1 AND task_queue = $2 AND status = '`+ActivityStatusStarted+`' AND lease_expires_ns > 0`,
					ns, taskQueue,
				).Scan(&leaseDue)
			} else {
				_ = tx.QueryRowContext(ctx,
					`SELECT MIN(run_at_ns) FROM tasks_activity_queue
					 WHERE namespace = $1 AND status = '`+ActivityStatusScheduled+`' AND run_at_ns > $2`,
					ns, nowNs,
				).Scan(&schedDue)
				_ = tx.QueryRowContext(ctx,
					`SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
					 WHERE namespace = $1 AND status = '`+ActivityStatusStarted+`' AND lease_expires_ns > 0`,
					ns,
				).Scan(&leaseDue)
			}
			nextDueNs = minPositive(schedDue, leaseDue)
		}
		return nil
	})
	return out, nextDueNs, nowNs, err
}

// ── PostgreSQL LISTEN/NOTIFY cross-replica wakeup listener ──────────────────

// SubscribeActivityWakeups registers fn to receive cross-replica Postgres
// LISTEN/NOTIFY activity wakeup hints. Starts at most ONE dedicated pgx LISTEN
// connection per Shared store (never per tenant or per worker). No-op on SQLite.
func (s *Shared) SubscribeActivityWakeups(fn func(ActivityWakeup)) {
	if !s.pg || fn == nil || s.closed.Load() {
		return
	}
	s.listenMu.Lock()
	s.listenHandlers = append(s.listenHandlers, fn)
	alreadyStarted := s.listenStarted
	if !alreadyStarted {
		s.listenStarted = true
		ctx, cancel := context.WithCancel(context.Background())
		s.listenStop = cancel
		s.listenDone = make(chan struct{})
		go s.runActivityListener(ctx)
	}
	s.listenMu.Unlock()
}

// ListenHealthy reports whether the dedicated PostgreSQL LISTEN connection is
// currently active and receiving notifications.
func (s *Shared) ListenHealthy() bool {
	return s.listenHealthy.Load()
}

// ActivityQueryCount returns the cumulative number of activity-queue DB
// operations executed by this Shared store (for observability and idle-query tests).
func (s *Shared) ActivityQueryCount() int64 {
	return s.actQueries.Load()
}

// SetDisableNotifyForTest suppresses outgoing pg_notify calls on this Shared
// instance so tests can deterministically exercise missed-notification recovery.
func (s *Shared) SetDisableNotifyForTest(disabled bool) {
	s.disableNotify.Store(disabled)
}

// ForceReconnectListenerForTest cancels the active PG LISTEN connection's
// wait context so the listener drops, reconnects, and triggers missed-NOTIFY
// reconciliation without racing on pgx.Conn.
func (s *Shared) ForceReconnectListenerForTest() {
	s.listenMu.Lock()
	cancel := s.listenConnCancel
	s.listenMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Shared) dispatchWakeup(w ActivityWakeup) {
	s.listenMu.Lock()
	hs := make([]func(ActivityWakeup), len(s.listenHandlers))
	copy(hs, s.listenHandlers)
	s.listenMu.Unlock()
	for _, h := range hs {
		h(w)
	}
}

func (s *Shared) extractPgxConfig(ctx context.Context) (*pgx.ConnConfig, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	var cfg *pgx.ConnConfig
	err = conn.Raw(func(driverConn any) error {
		cur := driverConn
		for depth := 0; cur != nil && depth < 16; depth++ {
			switch c := cur.(type) {
			case *stdlib.Conn:
				if pc := c.Conn(); pc != nil {
					cfg = pc.Config().Copy()
					return nil
				}
				return errors.New("nil pgx stdlib connection")
			case interface{ PgxConn() *pgx.Conn }:
				if pc := c.PgxConn(); pc != nil {
					cfg = pc.Config().Copy()
					return nil
				}
				return errors.New("nil wrapped pgx connection")
			case interface{ Conn() *pgx.Conn }:
				if pc := c.Conn(); pc != nil {
					cfg = pc.Config().Copy()
					return nil
				}
				return errors.New("nil pgx connection")
			case interface{ Unwrap() driver.Conn }:
				cur = c.Unwrap()
				continue
			}
			break
		}
		return errors.New("not a pgx stdlib connection")
	})
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("nil pgx config")
	}
	// Clear callbacks bound to the pool's connection so pgx.ConnectConfig
	// binds WaitForNotification cleanly to the dedicated LISTEN connection.
	cfg.OnNotification = nil
	return cfg, nil
}

func (s *Shared) runActivityListener(ctx context.Context) {
	defer close(s.listenDone)
	defer s.listenHealthy.Store(false)

	backoff := 100 * time.Millisecond
	everConnected := false
	for {
		if ctx.Err() != nil || s.closed.Load() {
			return
		}
		dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cfg, err := s.extractPgxConfig(dialCtx)
		if err == nil {
			var pgxConn *pgx.Conn
			pgxConn, err = pgx.ConnectConfig(dialCtx, cfg)
			cancel()
			if err == nil {
				_, err = pgxConn.Exec(ctx, "LISTEN "+ActivityWakeupChannel)
				if err != nil {
					closeCtx, c2 := context.WithTimeout(context.Background(), time.Second)
					_ = pgxConn.Close(closeCtx)
					c2()
				} else {
					connCtx, connCancel := context.WithCancel(ctx)
					s.listenMu.Lock()
					s.listenConnCancel = connCancel
					s.listenMu.Unlock()
					s.listenHealthy.Store(true)
					backoff = 100 * time.Millisecond
					// After any reconnect, trigger reconcile so notifications
					// emitted during disconnect are recovered immediately.
					if everConnected {
						s.dispatchWakeup(ActivityWakeup{Reconcile: true})
					}
					everConnected = true
					for {
						notif, werr := pgxConn.WaitForNotification(connCtx)
						if werr != nil {
							break
						}
						if notif == nil {
							continue
						}
						var w ActivityWakeup
						if json.Unmarshal([]byte(notif.Payload), &w) == nil {
							if w.Origin != "" && w.Origin == s.originID {
								// Local process already notified actNotify synchronously on commit.
								continue
							}
							s.dispatchWakeup(w)
						} else {
							s.dispatchWakeup(ActivityWakeup{Reconcile: true})
						}
					}
					s.listenHealthy.Store(false)
					s.listenMu.Lock()
					s.listenConnCancel = nil
					s.listenMu.Unlock()
					connCancel()
					closeCtx, c2 := context.WithTimeout(context.Background(), time.Second)
					_ = pgxConn.Close(closeCtx)
					c2()
					continue
				}
			}
		} else {
			cancel()
			if errors.Is(err, sql.ErrConnDone) || strings.Contains(err.Error(), "database is closed") {
				return
			}
		}

		s.listenHealthy.Store(false)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff = min(backoff*2, 5*time.Second)
	}
}

// backfillActivityQueueTx migrates any pre-existing non-terminal act/ rows from
// tasks_kv into tasks_activity_queue once per database.
func (s *Shared) backfillActivityQueueTx(ctx context.Context, tx *sql.Tx) error {
	var done string
	err := tx.QueryRowContext(ctx, `SELECT value FROM tasks_meta WHERE key = 'activity_queue_backfilled'`).Scan(&done)
	if err == nil && done == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	type kvRow struct {
		principal, key string
		val            []byte
	}
	r, err := tx.QueryContext(ctx, `SELECT principal, key, value FROM tasks_kv WHERE kind = 'act'`)
	if err != nil {
		return err
	}
	var batch []kvRow
	for r.Next() {
		var x kvRow
		if err := r.Scan(&x.principal, &x.key, &x.val); err != nil {
			_ = r.Close()
			return err
		}
		batch = append(batch, x)
	}
	if err := errors.Join(r.Err(), r.Close()); err != nil {
		return err
	}
	for _, x := range batch {
		p, perr := ParsePrincipal(x.principal)
		if perr != nil {
			continue
		}
		if entry, ok := ParseActivityQueueEntry(p, x.key, x.val); ok {
			if err := upsertQueueRowTx(ctx, tx, entry); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO tasks_meta (key, value) VALUES ('activity_queue_backfilled', '1')
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
	)
	return err
}

// ── Shard (per-namespace SQLite file) implementation ────────────────────────

func (s *Shard) runWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.closed.Load() {
		return ErrClosed
	}
	s.touch()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for attempt := 0; ; attempt++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			if attempt >= 40 || ctx.Err() != nil || !isSQLiteBusy(err) {
				return err
			}
			sleepRetry(ctx, attempt)
			continue
		}
		err = fn(tx)
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
		if err == nil {
			return nil
		}
		if attempt >= 40 || ctx.Err() != nil || !isSQLiteBusy(err) {
			return err
		}
		sleepRetry(ctx, attempt)
	}
}

func upsertShardQueueRowTx(ctx context.Context, tx *sql.Tx, e ActivityQueueEntry) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO tasks_activity_queue (
			namespace, activity_id, run_id, task_queue, status,
			priority, scheduled_at_ns, run_at_ns, lease_expires_ns,
			lease_epoch, lease_token, identity, attempt, max_attempts,
			heartbeat_ns, updated_at_ns
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (namespace, activity_id, run_id) DO UPDATE SET
			task_queue       = excluded.task_queue,
			status           = excluded.status,
			priority         = excluded.priority,
			scheduled_at_ns  = excluded.scheduled_at_ns,
			run_at_ns        = excluded.run_at_ns,
			lease_expires_ns = excluded.lease_expires_ns,
			lease_epoch      = excluded.lease_epoch,
			lease_token      = excluded.lease_token,
			identity         = excluded.identity,
			attempt          = excluded.attempt,
			max_attempts     = excluded.max_attempts,
			heartbeat_ns     = excluded.heartbeat_ns,
			updated_at_ns    = excluded.updated_at_ns`,
		e.Namespace, e.ActivityID, e.RunID, e.TaskQueue, e.Status,
		e.Priority, e.ScheduledAtNs, e.RunAtNs, e.LeaseExpiresNs,
		e.LeaseEpoch, e.LeaseToken, e.Identity, e.Attempt, e.MaxAttempts,
		e.HeartbeatNs, e.UpdatedAtNs,
	)
	return err
}

func deleteShardQueueRowTx(ctx context.Context, tx *sql.Tx, ns, actID, runID string) error {
	_, err := tx.ExecContext(ctx,
		`DELETE FROM tasks_activity_queue WHERE namespace = ? AND activity_id = ? AND run_id = ?`,
		ns, actID, runID,
	)
	return err
}

func (s *Shard) syncQueueForPut(key string, value []byte) error {
	if !strings.HasPrefix(key, "act/") {
		return nil
	}
	ns, actID, runID, ok := ParseActKey(key)
	if !ok {
		return nil
	}
	entry, active := ParseActivityQueueEntry(s.principal, key, value)
	if !active {
		_, err := s.db.Exec(`DELETE FROM tasks_activity_queue WHERE namespace = ? AND activity_id = ? AND run_id = ?`, ns, actID, runID)
		return err
	}
	_, err := s.db.Exec(`
		INSERT INTO tasks_activity_queue (
			namespace, activity_id, run_id, task_queue, status,
			priority, scheduled_at_ns, run_at_ns, lease_expires_ns,
			lease_epoch, lease_token, identity, attempt, max_attempts,
			heartbeat_ns, updated_at_ns
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (namespace, activity_id, run_id) DO UPDATE SET
			task_queue       = excluded.task_queue,
			status           = excluded.status,
			priority         = excluded.priority,
			scheduled_at_ns  = excluded.scheduled_at_ns,
			run_at_ns        = excluded.run_at_ns,
			lease_expires_ns = excluded.lease_expires_ns,
			lease_epoch      = excluded.lease_epoch,
			lease_token      = excluded.lease_token,
			identity         = excluded.identity,
			attempt          = excluded.attempt,
			max_attempts     = excluded.max_attempts,
			heartbeat_ns     = excluded.heartbeat_ns,
			updated_at_ns    = excluded.updated_at_ns`,
		entry.Namespace, entry.ActivityID, entry.RunID, entry.TaskQueue, entry.Status,
		entry.Priority, entry.ScheduledAtNs, entry.RunAtNs, entry.LeaseExpiresNs,
		entry.LeaseEpoch, entry.LeaseToken, entry.Identity, entry.Attempt, entry.MaxAttempts,
		entry.HeartbeatNs, entry.UpdatedAtNs,
	)
	return err
}

func (s *Shard) syncQueueForDel(key string) error {
	if !strings.HasPrefix(key, "act/") {
		return nil
	}
	ns, actID, runID, ok := ParseActKey(key)
	if !ok {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM tasks_activity_queue WHERE namespace = ? AND activity_id = ? AND run_id = ?`, ns, actID, runID)
	return err
}

func backfillShardActivityQueue(db *sql.DB, p Principal) error {
	var done string
	err := db.QueryRow(`SELECT value FROM meta WHERE key = 'activity_queue_backfilled'`).Scan(&done)
	if err == nil && done == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	type kvRow struct {
		key string
		val []byte
	}
	rows, err := db.Query(`SELECT key, value FROM kv WHERE key >= 'act/' AND key < 'act0'`)
	if err != nil {
		return err
	}
	var batch []kvRow
	for rows.Next() {
		var x kvRow
		if err := rows.Scan(&x.key, &x.val); err != nil {
			_ = rows.Close()
			return err
		}
		batch = append(batch, x)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, x := range batch {
		if entry, ok := ParseActivityQueueEntry(p, x.key, x.val); ok {
			if err := upsertShardQueueRowTx(context.Background(), tx, entry); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES ('activity_queue_backfilled', '1') ON CONFLICT(key) DO UPDATE SET value=excluded.value`); err != nil {
		return err
	}
	return tx.Commit()
}

// EnqueueActivity atomically creates (or idempotently returns) an activity on a Shard.
func (s *Shard) EnqueueActivity(
	ctx context.Context,
	idemKey string,
	build func(now time.Time) (entry ActivityQueueEntry, actKey string, actJSON []byte, histKey string, histJSON []byte, idemJSON []byte, err error),
) (ActivityEnqueueResult, error) {
	var out ActivityEnqueueResult
	err := s.runWriteTx(ctx, func(tx *sql.Tx) error {
		nowNs := time.Now().UTC().UnixNano()
		out.NowNs = nowNs
		now := time.Unix(0, nowNs).UTC()

		entry, actKey, actJSON, histKey, histJSON, idemJSON, err := build(now)
		if err != nil {
			return err
		}
		if idemKey != "" {
			var prevIdem []byte
			err := tx.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, idemKey).Scan(&prevIdem)
			if err == nil {
				var idRec struct {
					RunId string `json:"runId"`
				}
				if json.Unmarshal(prevIdem, &idRec) == nil && idRec.RunId != "" {
					prevActKey := fmt.Sprintf("act/%s/%s/%s", entry.Namespace, entry.ActivityID, idRec.RunId)
					var existing []byte
					if err := tx.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, prevActKey).Scan(&existing); err == nil {
						out.Created = false
						out.Value = existing
						return nil
					}
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO kv (key, value, upd) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, upd=excluded.upd`,
				idemKey, idemJSON, nowNs,
			); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kv (key, value, upd) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, upd=excluded.upd`,
			actKey, actJSON, nowNs,
		); err != nil {
			return err
		}
		if histKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO kv (key, value, upd) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, upd=excluded.upd`,
				histKey, histJSON, nowNs,
			); err != nil {
				return err
			}
		}
		entry.Principal = s.principal
		entry.UpdatedAtNs = nowNs
		if err := upsertShardQueueRowTx(ctx, tx, entry); err != nil {
			return err
		}
		out.Created = true
		out.Value = actJSON
		return nil
	})
	return out, err
}

// ClaimActivity atomically reaps bounded expired leases and claims the single
// highest-priority ready activity in (ns, taskQueue) on this Shard.
func (s *Shard) ClaimActivity(
	ctx context.Context,
	ns, taskQueue, identity string,
	maxReap int,
	reapFn ActivityReapMutator,
	claimFn ActivityClaimMutator,
) (ActivityClaimResult, error) {
	return s.ClaimActivityRef(ctx, ns, taskQueue, identity, ActivityRef{}, maxReap, reapFn, claimFn)
}

// ClaimActivityRef is ClaimActivity for one named activity: it is claimed if it is
// still ready on the queue, and nothing else is. The zero ref is any activity.
func (s *Shard) ClaimActivityRef(
	ctx context.Context,
	ns, taskQueue, identity string,
	only ActivityRef,
	maxReap int,
	reapFn ActivityReapMutator,
	claimFn ActivityClaimMutator,
) (ActivityClaimResult, error) {
	if maxReap <= 0 {
		maxReap = 16
	}
	var out ActivityClaimResult
	err := s.runWriteTx(ctx, func(tx *sql.Tx) error {
		nowNs := time.Now().UTC().UnixNano()
		now := time.Unix(0, nowNs).UTC()
		out = ActivityClaimResult{NowNs: nowNs}

		reaped, err := s.reapExpiredShardTx(ctx, tx, ns, taskQueue, nowNs, maxReap, reapFn)
		if err != nil {
			return err
		}
		out.Reaped = reaped

		var q string
		var args []any
		if taskQueue != "" {
			q = `SELECT q.activity_id, q.run_id, q.task_queue, q.lease_epoch, kv.value
				FROM tasks_activity_queue q
				JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
				WHERE q.namespace = ?
				  AND q.task_queue = ?
				  AND q.status = '` + ActivityStatusScheduled + `'
				  AND q.run_at_ns <= ?
				ORDER BY q.priority DESC, q.run_at_ns ASC, q.scheduled_at_ns ASC, q.activity_id ASC, q.run_id ASC
				LIMIT 1`
			args = []any{ns, taskQueue, nowNs}
		} else {
			q = `SELECT q.activity_id, q.run_id, q.task_queue, q.lease_epoch, kv.value
				FROM tasks_activity_queue q
				JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
				WHERE q.namespace = ?
				  AND q.status = '` + ActivityStatusScheduled + `'
				  AND q.run_at_ns <= ?
				ORDER BY q.priority DESC, q.run_at_ns ASC, q.scheduled_at_ns ASC, q.activity_id ASC, q.run_id ASC
				LIMIT 1`
			args = []any{ns, nowNs}
		}
		if only != (ActivityRef{}) {
			q = `SELECT q.activity_id, q.run_id, q.task_queue, q.lease_epoch, kv.value
				FROM tasks_activity_queue q
				JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
				WHERE q.namespace = ?
				  AND q.activity_id = ?
				  AND q.run_id = ?
				  AND q.status = '` + ActivityStatusScheduled + `'
				  AND q.run_at_ns <= ?
				  AND (? = '' OR q.task_queue = ?)`
			args = []any{ns, only.ActivityID, only.RunID, nowNs, taskQueue, taskQueue}
		}
		var actID, runID, tq string
		var curEpoch int64
		var rawAct []byte
		err = tx.QueryRowContext(ctx, q, args...).Scan(&actID, &runID, &tq, &curEpoch, &rawAct)
		if errors.Is(err, sql.ErrNoRows) {
			nextDue, nerr := shardNextDueTx(ctx, tx, ns, taskQueue, nowNs)
			if nerr != nil {
				return nerr
			}
			out.NextDueNs = nextDue
			return nil
		}
		if err != nil {
			return err
		}

		newEpoch := curEpoch + 1
		newToken := NewLeaseToken()
		actJSON, histKey, histJSON, leaseExpiresNs, heartbeatNs, err := claimFn(rawAct, newEpoch, newToken, now)
		if err != nil {
			return err
		}
		actKey := fmt.Sprintf("act/%s/%s/%s", ns, actID, runID)
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks_activity_queue
			SET status = ?,
			    identity = ?,
			    run_at_ns = 0,
			    lease_expires_ns = ?,
			    lease_epoch = ?,
			    lease_token = ?,
			    heartbeat_ns = ?,
			    updated_at_ns = ?
			WHERE namespace = ? AND activity_id = ? AND run_id = ?`,
			ActivityStatusStarted, identity, leaseExpiresNs, newEpoch, newToken, heartbeatNs, nowNs,
			ns, actID, runID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE kv SET value = ?, upd = ? WHERE key = ?`, actJSON, nowNs, actKey); err != nil {
			return err
		}
		if histKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO kv (key, value, upd) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, upd=excluded.upd`,
				histKey, histJSON, nowNs,
			); err != nil {
				return err
			}
		}
		out.Found = true
		out.Principal = s.principal
		out.Namespace = ns
		out.ActivityID = actID
		out.RunID = runID
		out.TaskQueue = tq
		out.LeaseEpoch = newEpoch
		out.LeaseToken = newToken
		out.Value = actJSON
		return nil
	})
	return out, err
}

func (s *Shard) reapExpiredShardTx(
	ctx context.Context,
	tx *sql.Tx,
	ns, taskQueue string,
	nowNs int64,
	limit int,
	reapFn ActivityReapMutator,
) ([]ActivityReapedEvent, error) {
	if reapFn == nil || limit <= 0 {
		return nil, nil
	}
	var q string
	var args []any
	if taskQueue != "" {
		q = `SELECT q.activity_id, q.run_id, q.task_queue, kv.value
			FROM tasks_activity_queue q
			JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
			WHERE q.namespace = ? AND q.task_queue = ?
			  AND q.status = '` + ActivityStatusStarted + `'
			  AND q.lease_expires_ns > 0
			  AND q.lease_expires_ns < ?
			ORDER BY q.lease_expires_ns ASC
			LIMIT ?`
		args = []any{ns, taskQueue, nowNs, limit}
	} else {
		q = `SELECT q.activity_id, q.run_id, q.task_queue, kv.value
			FROM tasks_activity_queue q
			JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
			WHERE q.namespace = ?
			  AND q.status = '` + ActivityStatusStarted + `'
			  AND q.lease_expires_ns > 0
			  AND q.lease_expires_ns < ?
			ORDER BY q.lease_expires_ns ASC
			LIMIT ?`
		args = []any{ns, nowNs, limit}
	}
	type expiredRow struct {
		actID, runID, tq string
		raw              []byte
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var batch []expiredRow
	for rows.Next() {
		var r expiredRow
		if err := rows.Scan(&r.actID, &r.runID, &r.tq, &r.raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
		batch = append(batch, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(batch) == 0 {
		return nil, nil
	}
	now := time.Unix(0, nowNs).UTC()
	var events []ActivityReapedEvent
	for _, r := range batch {
		plan, err := reapFn(s.principal, ns, r.raw, now)
		if err != nil {
			return nil, err
		}
		actKey := fmt.Sprintf("act/%s/%s/%s", ns, r.actID, r.runID)
		if _, err := tx.ExecContext(ctx, `UPDATE kv SET value = ?, upd = ? WHERE key = ?`, plan.ActJSON, nowNs, actKey); err != nil {
			return nil, err
		}
		if plan.HistKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO kv (key, value, upd) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, upd=excluded.upd`,
				plan.HistKey, plan.HistJSON, nowNs,
			); err != nil {
				return nil, err
			}
		}
		if plan.Failed {
			if err := deleteShardQueueRowTx(ctx, tx, ns, r.actID, r.runID); err != nil {
				return nil, err
			}
		} else {
			plan.Entry.Principal = s.principal
			plan.Entry.UpdatedAtNs = nowNs
			if err := upsertShardQueueRowTx(ctx, tx, plan.Entry); err != nil {
				return nil, err
			}
		}
		events = append(events, ActivityReapedEvent{
			Principal:  s.principal,
			Namespace:  ns,
			ActivityID: r.actID,
			RunID:      r.runID,
			TaskQueue:  r.tq,
			Failed:     plan.Failed,
			Cause:      plan.Cause,
			Value:      plan.ActJSON,
		})
	}
	return events, nil
}

// ReapExpiredActivities reaps up to limit expired leases on this Shard.
func (s *Shard) ReapExpiredActivities(
	ctx context.Context,
	ns, taskQueue string,
	limit int,
	reapFn ActivityReapMutator,
) ([]ActivityReapedEvent, error) {
	if limit <= 0 {
		limit = 64
	}
	var events []ActivityReapedEvent
	err := s.runWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		events, err = s.reapExpiredShardTx(ctx, tx, ns, taskQueue, time.Now().UTC().UnixNano(), limit, reapFn)
		return err
	})
	return events, err
}

func shardNextDueTx(ctx context.Context, tx *sql.Tx, ns, taskQueue string, nowNs int64) (int64, error) {
	var schedDue, leaseDue sql.NullInt64
	if taskQueue != "" {
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(run_at_ns) FROM tasks_activity_queue
			 WHERE namespace = ? AND task_queue = ? AND status = '`+ActivityStatusScheduled+`' AND run_at_ns > ?`,
			ns, taskQueue, nowNs,
		).Scan(&schedDue); err != nil {
			return 0, err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
			 WHERE namespace = ? AND task_queue = ? AND status = '`+ActivityStatusStarted+`' AND lease_expires_ns > 0`,
			ns, taskQueue,
		).Scan(&leaseDue); err != nil {
			return 0, err
		}
	} else {
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(run_at_ns) FROM tasks_activity_queue
			 WHERE namespace = ? AND status = '`+ActivityStatusScheduled+`' AND run_at_ns > ?`,
			ns, nowNs,
		).Scan(&schedDue); err != nil {
			return 0, err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
			 WHERE namespace = ? AND status = '`+ActivityStatusStarted+`' AND lease_expires_ns > 0`,
			ns,
		).Scan(&leaseDue); err != nil {
			return 0, err
		}
	}
	return minPositive(schedDue, leaseDue), nil
}

// NextActivityDue returns the earliest future run_at_ns or lease_expires_ns on this Shard.
func (s *Shard) NextActivityDue(ctx context.Context, ns, taskQueue string) (nextDueNs, nowNs int64, err error) {
	err = s.runWriteTx(ctx, func(tx *sql.Tx) error {
		nowNs = time.Now().UTC().UnixNano()
		var nerr error
		nextDueNs, nerr = shardNextDueTx(ctx, tx, ns, taskQueue, nowNs)
		return nerr
	})
	return nextDueNs, nowNs, err
}

// MutateActivity atomically updates one standalone activity on this Shard.
func (s *Shard) MutateActivity(
	ctx context.Context,
	ns, activityID, runID string,
	mutateFn ActivityMutator,
) ([]byte, *ActivityWakeup, error) {
	actKey := fmt.Sprintf("act/%s/%s/%s", ns, activityID, runID)
	var updated []byte
	var wakeup *ActivityWakeup
	err := s.runWriteTx(ctx, func(tx *sql.Tx) error {
		nowNs := time.Now().UTC().UnixNano()
		now := time.Unix(0, nowNs).UTC()

		var rawAct []byte
		err := tx.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, actKey).Scan(&rawAct)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("activity not found")
		}
		if err != nil {
			return err
		}

		var qe ActivityQueueEntry
		var qePtr *ActivityQueueEntry
		err = tx.QueryRowContext(ctx,
			`SELECT task_queue, status, priority, scheduled_at_ns, run_at_ns, lease_expires_ns,
			        lease_epoch, lease_token, identity, attempt, max_attempts, heartbeat_ns, updated_at_ns
			 FROM tasks_activity_queue
			 WHERE namespace = ? AND activity_id = ? AND run_id = ?`,
			ns, activityID, runID,
		).Scan(
			&qe.TaskQueue, &qe.Status, &qe.Priority, &qe.ScheduledAtNs, &qe.RunAtNs, &qe.LeaseExpiresNs,
			&qe.LeaseEpoch, &qe.LeaseToken, &qe.Identity, &qe.Attempt, &qe.MaxAttempts, &qe.HeartbeatNs, &qe.UpdatedAtNs,
		)
		if err == nil {
			qe.Principal = s.principal
			qe.Namespace = ns
			qe.ActivityID = activityID
			qe.RunID = runID
			qePtr = &qe
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		plan, err := mutateFn(rawAct, qePtr, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE kv SET value = ?, upd = ? WHERE key = ?`, plan.ActJSON, nowNs, actKey); err != nil {
			return err
		}
		if plan.HistKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO kv (key, value, upd) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, upd=excluded.upd`,
				plan.HistKey, plan.HistJSON, nowNs,
			); err != nil {
				return err
			}
		}
		if plan.Action == ActivityQueueDelete {
			if err := deleteShardQueueRowTx(ctx, tx, ns, activityID, runID); err != nil {
				return err
			}
		} else {
			plan.Entry.Principal = s.principal
			plan.Entry.UpdatedAtNs = nowNs
			if err := upsertShardQueueRowTx(ctx, tx, plan.Entry); err != nil {
				return err
			}
		}
		if plan.Wakeup != nil {
			w := *plan.Wakeup
			w.Principal = s.principal.String()
			wakeup = &w
		}
		updated = plan.ActJSON
		return nil
	})
	return updated, wakeup, err
}

// ReadyTenantSummary returns the max ready priority and active count for this Shard.
func (s *Shard) ReadyTenantSummary(ctx context.Context, ns, taskQueue string) (ReadyTenant, bool, int64, int64, error) {
	var rt ReadyTenant
	var found bool
	var nextDueNs, nowNs int64
	err := s.runWriteTx(ctx, func(tx *sql.Tx) error {
		nowNs = time.Now().UTC().UnixNano()
		var maxPrio sql.NullInt64
		if taskQueue != "" {
			if err := tx.QueryRowContext(ctx,
				`SELECT MAX(priority) FROM tasks_activity_queue
				 WHERE namespace = ? AND task_queue = ? AND status = '`+ActivityStatusScheduled+`' AND run_at_ns <= ?`,
				ns, taskQueue, nowNs,
			).Scan(&maxPrio); err != nil {
				return err
			}
		} else {
			if err := tx.QueryRowContext(ctx,
				`SELECT MAX(priority) FROM tasks_activity_queue
				 WHERE namespace = ? AND status = '`+ActivityStatusScheduled+`' AND run_at_ns <= ?`,
				ns, nowNs,
			).Scan(&maxPrio); err != nil {
				return err
			}
		}
		if maxPrio.Valid {
			var activeN int64
			_ = tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM tasks_activity_queue WHERE namespace = ? AND status = '`+ActivityStatusStarted+`'`,
				ns,
			).Scan(&activeN)
			rt = ReadyTenant{Principal: s.principal, MaxPriority: int(maxPrio.Int64), ActiveCount: activeN}
			found = true
			return nil
		}
		var err error
		nextDueNs, err = shardNextDueTx(ctx, tx, ns, taskQueue, nowNs)
		return err
	})
	return rt, found, nextDueNs, nowNs, err
}
