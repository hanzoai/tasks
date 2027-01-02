// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"time"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// store is the engine-facing facade. Each operation goes to a backend: the
// per-(principal, namespace) SQLite shards of ONE process (files), or the tables of
// one database that several replicas open (shared). Keys are parsed to determine
// routing on the files — the canonical layout encodes the namespace as the second
// segment for every kind except `ns/<name>` (which is the namespace's own registry
// row, stored in that namespace's shard) and bare cross-namespace scans. On the
// shared database a key already carries its namespace and there is nothing to route.
//
// The zero principal is the root tenant: the embedded / dev path.
type store struct {
	be        backend
	mgr       *storepkg.Manager // the files; nil on a shared database
	shared    *storepkg.Shared  // the shared database; nil on files
	principal Principal
}

// backend is where the rows live. Both homes keep the same keyed documents and
// answer the same prefix scans; what differs is who may open them at once.
type backend interface {
	put(ctx context.Context, p Principal, key string, value []byte) error
	get(ctx context.Context, p Principal, key string) ([]byte, bool, error)
	del(ctx context.Context, p Principal, key string) error
	write(ctx context.Context, p Principal, puts []storepkg.Row, dels []string) error
	list(ctx context.Context, p Principal, prefix string, fn func(key string, body []byte) error) error
	scan(ctx context.Context, p Principal, prefix, after string, limit int, fn func(key string, body []byte) error) error
	every(ctx context.Context, prefix string, fn func(p Principal, key string, body []byte) error) error
	tenants(ctx context.Context) ([]Principal, error)
	reclaim(ctx context.Context, p Principal, ns string, rebuild bool) error
	enqueueActivity(ctx context.Context, p Principal, ns, idemKey string, build func(now time.Time) (storepkg.ActivityQueueEntry, string, []byte, string, []byte, []byte, error)) (storepkg.ActivityEnqueueResult, error)
	claimActivity(ctx context.Context, p Principal, ns, taskQueue, identity string, maxReap int, reapFn storepkg.ActivityReapMutator, claimFn storepkg.ActivityClaimMutator) (storepkg.ActivityClaimResult, error)
	mutateActivity(ctx context.Context, p Principal, ns, activityID, runID string, mutateFn storepkg.ActivityMutator) ([]byte, *storepkg.ActivityWakeup, error)
	reapExpiredActivities(ctx context.Context, p Principal, ns, taskQueue string, limit int, reapFn storepkg.ActivityReapMutator) ([]storepkg.ActivityReapedEvent, error)
	reapExpiredActivitiesGlobal(ctx context.Context, limit int, reapFn storepkg.ActivityReapMutator) ([]storepkg.ActivityReapedEvent, error)
	nextActivityDue(ctx context.Context, p Principal, ns, taskQueue string) (nextDueNs, nowNs int64, err error)
	readyTenants(ctx context.Context, ns, taskQueue string) ([]storepkg.ReadyTenant, int64, int64, error)
	hasPausedKey(ctx context.Context, p Principal, ns, k1, k2, k3 string) bool
	close() error
}

// newStore returns a sqlite-backed single-shard store rooted at a temp dir.
// Used by tests that previously called newStore() against memdb.
func newStore() *store {
	dir, err := os.MkdirTemp("", "tasks-store-")
	if err != nil {
		panic(fmt.Errorf("newStore: tempdir: %w", err))
	}
	mgr, err := storepkg.New(dir, nil)
	if err != nil {
		panic(fmt.Errorf("newStore: %w", err))
	}
	return newFileStore(mgr)
}

func newFileStore(mgr *storepkg.Manager) *store {
	return &store{be: files{mgr}, mgr: mgr}
}

// newSharedStore keeps the engine's rows in db, which several replicas open at once.
func newSharedStore(ctx context.Context, db *sql.DB) (*store, error) {
	sh, err := storepkg.OpenShared(ctx, db)
	if err != nil {
		return nil, err
	}
	return &store{be: shared{sh}, shared: sh}, nil
}

// newStoreFromEnv selects the backend by TASKSD_STORE.
//
//	(unset) | "sqlite"  → per-namespace SQLite shards under dataDir
//	"memory"            → temp directory under os.TempDir() (volatile)
//	any other value     → error
//
// master is the root key every shard's DEK is wrapped under; nil opens
// shards plaintext.
func newStoreFromEnv(dataDir string, master []byte) (*store, error) {
	mode := os.Getenv("TASKSD_STORE")
	switch mode {
	case "", "sqlite":
		if dataDir == "" {
			return nil, fmt.Errorf("TASKSD_STORE=sqlite requires non-empty data dir")
		}
		mgr, err := storepkg.New(dataDir, master)
		if err != nil {
			return nil, err
		}
		return newFileStore(mgr), nil
	case "memory":
		return newStore(), nil
	default:
		return nil, fmt.Errorf("TASKSD_STORE=%q: unsupported (sqlite | memory)", mode)
	}
}

// Manager exposes the underlying shard manager (for migration / cluster diagnostics).
// It is nil when the rows are on a shared database.
func (s *store) Manager() *storepkg.Manager { return s.mgr }

// as returns a store view scoped to p; it shares the backend.
func (s *store) as(p Principal) *store {
	if p == s.principal {
		return s
	}
	return &store{be: s.be, mgr: s.mgr, shared: s.shared, principal: p}
}

func (s *store) close() error {
	if s == nil || s.be == nil {
		return nil
	}
	return s.be.close()
}

// No call to the store waits for ever: a reply that was lost with its connection would
// stop the scheduler, or hold a run, for the life of the process.
const (
	// opLimit bounds one operation. It is shorter than the term of a lock
	// (timing.lock), so a holder whose write is lost lets go before a peer takes over.
	opLimit = 10 * time.Second
	// scanLimit bounds a walk over many rows.
	scanLimit = 2 * time.Minute
)

func limited(limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), limit)
}

// put serializes v and writes it for the store's tenant.
func (s *store) put(key string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("store.put: marshal: %w", err)
	}
	ctx, cancel := limited(opLimit)
	defer cancel()
	return faulted(s.be.put(ctx, s.principal, key, body))
}

// get loads JSON at key into v. Returns false if missing.
func (s *store) get(key string, v any) (bool, error) {
	ctx, cancel := limited(opLimit)
	defer cancel()
	body, ok, err := s.be.get(ctx, s.principal, key)
	if err != nil || !ok {
		return false, faulted(err)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return false, fmt.Errorf("store.get: unmarshal: %w", err)
	}
	return true, nil
}

// del removes a key.
func (s *store) del(key string) error {
	ctx, cancel := limited(opLimit)
	defer cancel()
	return faulted(s.be.del(ctx, s.principal, key))
}

// write puts and removes rows as one: all of them or none.
func (s *store) write(puts []storepkg.Row, dels []string) error {
	ctx, cancel := limited(opLimit)
	defer cancel()
	return faulted(s.be.write(ctx, s.principal, puts, dels))
}

// list iterates entries with the given prefix in lexicographic order.
// Cross-namespace scans (ns/, nx/) fan out across every shard the
// org owns.
func (s *store) list(prefix string, fn func(key string, body []byte) error) error {
	ctx, cancel := limited(scanLimit)
	defer cancel()
	return faulted(s.be.list(ctx, s.principal, prefix, fn))
}

// scan walks one page of a single namespace's entries under prefix: at most
// limit of them, after the key `after` (see storepkg.Shard.Scan).
func (s *store) scan(prefix, after string, limit int, fn func(key string, body []byte) error) error {
	ctx, cancel := limited(scanLimit)
	defer cancel()
	return s.be.scan(ctx, s.principal, prefix, after, limit, fn)
}

// reclaim gives ns's free pages back to the filesystem (see
// storepkg.Shard.Reclaim). A shared database has no file to shrink.
func (s *store) reclaim(ns string, rebuild bool) error {
	return s.be.reclaim(context.Background(), s.principal, ns, rebuild)
}

// listEveryTenant iterates entries with the given prefix across EVERY
// tenant's shards — the root cron sweeper's view of the world. fn receives
// the owning principal alongside each entry so the caller can act through
// that tenant's engine view (engine.as) and hit the right shard.
func (s *store) listEveryTenant(prefix string, fn func(p Principal, key string, body []byte) error) error {
	ctx, cancel := limited(scanLimit)
	defer cancel()
	return s.be.every(ctx, prefix, fn)
}

// tenants lists every tenant that owns a row.
func (s *store) tenants() ([]Principal, error) {
	ctx, cancel := limited(scanLimit)
	defer cancel()
	return s.be.tenants(ctx)
}

func (s *store) enqueueActivity(ns, idemKey string, build func(now time.Time) (storepkg.ActivityQueueEntry, string, []byte, string, []byte, []byte, error)) (storepkg.ActivityEnqueueResult, error) {
	ctx, cancel := limited(opLimit)
	defer cancel()
	return s.be.enqueueActivity(ctx, s.principal, ns, idemKey, build)
}

func (s *store) mutateActivity(ns, activityID, runID string, fn storepkg.ActivityMutator) ([]byte, *storepkg.ActivityWakeup, error) {
	ctx, cancel := limited(opLimit)
	defer cancel()
	return s.be.mutateActivity(ctx, s.principal, ns, activityID, runID, fn)
}

func (s *store) hasPausedKey(ns, k1, k2, k3 string) bool {
	ctx, cancel := limited(opLimit)
	defer cancel()
	return s.be.hasPausedKey(ctx, s.principal, ns, k1, k2, k3)
}

// files is the backend of one process: a SQLite file per (tenant, namespace).
type files struct{ mgr *storepkg.Manager }

func (f files) shardFor(ctx context.Context, p Principal, key string) (*storepkg.Shard, error) {
	_, ns, _, ok := storepkg.NsFromKey(key)
	if !ok {
		return nil, fmt.Errorf("store: cannot route key %q", key)
	}
	return f.mgr.Get(ctx, p, ns)
}

func (f files) put(ctx context.Context, p Principal, key string, value []byte) error {
	sh, err := f.shardFor(ctx, p, key)
	if err != nil {
		return err
	}
	return sh.Put(ctx, key, value)
}

func (f files) get(ctx context.Context, p Principal, key string) ([]byte, bool, error) {
	sh, err := f.shardFor(ctx, p, key)
	if err != nil {
		return nil, false, err
	}
	return sh.Get(ctx, key)
}

func (f files) del(ctx context.Context, p Principal, key string) error {
	sh, err := f.shardFor(ctx, p, key)
	if err != nil {
		return err
	}
	return sh.Del(ctx, key)
}

// write is one process's: what it has written when it dies, Recover reads.
func (f files) write(ctx context.Context, p Principal, puts []storepkg.Row, dels []string) error {
	for _, r := range puts {
		if err := f.put(ctx, p, r.Key, r.Value); err != nil {
			return err
		}
	}
	for _, key := range dels {
		if err := f.del(ctx, p, key); err != nil {
			return err
		}
	}
	return nil
}

func (f files) list(ctx context.Context, p Principal, prefix string, fn func(key string, body []byte) error) error {
	if storepkg.IsCrossNamespacePrefix(prefix) {
		shards, err := f.mgr.ListShards(ctx, p)
		if err != nil {
			return err
		}
		for _, sh := range shards {
			if err := sh.List(ctx, prefix, fn); err != nil {
				return err
			}
		}
		return nil
	}
	_, ns, _ := storepkg.SplitPrefix(prefix)
	if ns == "" {
		return fmt.Errorf("store.list: missing namespace in prefix %q", prefix)
	}
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return err
	}
	return sh.List(ctx, prefix, fn)
}

func (f files) scan(ctx context.Context, p Principal, prefix, after string, limit int, fn func(key string, body []byte) error) error {
	_, ns, _ := storepkg.SplitPrefix(prefix)
	if ns == "" || storepkg.IsCrossNamespacePrefix(prefix) {
		return fmt.Errorf("store.scan: prefix %q does not name one namespace", prefix)
	}
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return err
	}
	return sh.Scan(ctx, prefix, after, limit, fn)
}

func (f files) every(ctx context.Context, prefix string, fn func(p Principal, key string, body []byte) error) error {
	tenants, err := f.mgr.ListPrincipals(ctx)
	if err != nil {
		return err
	}
	for _, p := range tenants {
		shards, err := f.mgr.ListShards(ctx, p)
		if err != nil {
			return err
		}
		for _, sh := range shards {
			if err := sh.List(ctx, prefix, func(key string, body []byte) error {
				return fn(p, key, body)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f files) tenants(ctx context.Context) ([]Principal, error) { return f.mgr.ListPrincipals(ctx) }

func (f files) reclaim(ctx context.Context, p Principal, ns string, rebuild bool) error {
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return err
	}
	return sh.Reclaim(ctx, rebuild)
}

func (f files) enqueueActivity(ctx context.Context, p Principal, ns, idemKey string, build func(now time.Time) (storepkg.ActivityQueueEntry, string, []byte, string, []byte, []byte, error)) (storepkg.ActivityEnqueueResult, error) {
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return storepkg.ActivityEnqueueResult{}, err
	}
	return sh.EnqueueActivity(ctx, idemKey, build)
}

func (f files) claimActivity(ctx context.Context, p Principal, ns, taskQueue, identity string, maxReap int, reapFn storepkg.ActivityReapMutator, claimFn storepkg.ActivityClaimMutator) (storepkg.ActivityClaimResult, error) {
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return storepkg.ActivityClaimResult{}, err
	}
	return sh.ClaimActivity(ctx, ns, taskQueue, identity, maxReap, reapFn, claimFn)
}

func (f files) mutateActivity(ctx context.Context, p Principal, ns, activityID, runID string, mutateFn storepkg.ActivityMutator) ([]byte, *storepkg.ActivityWakeup, error) {
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return nil, nil, err
	}
	return sh.MutateActivity(ctx, ns, activityID, runID, mutateFn)
}

func (f files) reapExpiredActivities(ctx context.Context, p Principal, ns, taskQueue string, limit int, reapFn storepkg.ActivityReapMutator) ([]storepkg.ActivityReapedEvent, error) {
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return nil, err
	}
	return sh.ReapExpiredActivities(ctx, ns, taskQueue, limit, reapFn)
}

func (f files) reapExpiredActivitiesGlobal(ctx context.Context, limit int, reapFn storepkg.ActivityReapMutator) ([]storepkg.ActivityReapedEvent, error) {
	tenants, err := f.mgr.ListPrincipals(ctx)
	if err != nil {
		return nil, err
	}
	var all []storepkg.ActivityReapedEvent
	rem := limit
	if rem <= 0 {
		rem = 256
	}
	for _, p := range tenants {
		shards, err := f.mgr.ListShards(ctx, p)
		if err != nil {
			return all, err
		}
		for _, sh := range shards {
			if rem <= 0 {
				return all, nil
			}
			ev, err := sh.ReapExpiredActivities(ctx, sh.Namespace(), "", rem, reapFn)
			if err != nil {
				return all, err
			}
			all = append(all, ev...)
			rem -= len(ev)
		}
	}
	return all, nil
}

func (f files) nextActivityDue(ctx context.Context, p Principal, ns, taskQueue string) (int64, int64, error) {
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return 0, 0, err
	}
	return sh.NextActivityDue(ctx, ns, taskQueue)
}

func (f files) readyTenants(ctx context.Context, ns, taskQueue string) ([]storepkg.ReadyTenant, int64, int64, error) {
	tenants, err := f.mgr.ListPrincipals(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	var out []storepkg.ReadyTenant
	var bestDue, lastNow int64
	for _, p := range tenants {
		sh, err := f.mgr.Get(ctx, p, ns)
		if err != nil {
			continue
		}
		rt, ok, dueNs, nowNs, err := sh.ReadyTenantSummary(ctx, ns, taskQueue)
		if err != nil {
			continue
		}
		lastNow = nowNs
		if ok {
			out = append(out, rt)
		} else if dueNs > 0 && (bestDue == 0 || dueNs < bestDue) {
			bestDue = dueNs
		}
	}
	if lastNow == 0 {
		lastNow = time.Now().UTC().UnixNano()
	}
	return out, bestDue, lastNow, nil
}

func (f files) hasPausedKey(ctx context.Context, p Principal, ns, k1, k2, k3 string) bool {
	sh, err := f.mgr.Get(ctx, p, ns)
	if err != nil {
		return false
	}
	return sh.HasPausedKey(k1, k2, k3)
}

func (f files) close() error { return f.mgr.Close() }

// shared is the backend of a database several replicas open at once.
type shared struct{ sh *storepkg.Shared }

func (d shared) put(ctx context.Context, p Principal, key string, value []byte) error {
	return d.sh.Put(ctx, p, key, value)
}

func (d shared) get(ctx context.Context, p Principal, key string) ([]byte, bool, error) {
	return d.sh.Get(ctx, p, key)
}

func (d shared) del(ctx context.Context, p Principal, key string) error {
	return d.sh.Del(ctx, p, key)
}

func (d shared) write(ctx context.Context, p Principal, puts []storepkg.Row, dels []string) error {
	return d.sh.Write(ctx, p, puts, dels)
}

func (d shared) list(ctx context.Context, p Principal, prefix string, fn func(key string, body []byte) error) error {
	return d.sh.List(ctx, p, prefix, fn)
}

func (d shared) scan(ctx context.Context, p Principal, prefix, after string, limit int, fn func(key string, body []byte) error) error {
	return d.sh.Scan(ctx, p, prefix, after, limit, fn)
}

func (d shared) every(ctx context.Context, prefix string, fn func(p Principal, key string, body []byte) error) error {
	return d.sh.ScanAll(ctx, prefix, fn)
}

func (d shared) tenants(ctx context.Context) ([]Principal, error) { return d.sh.Principals(ctx) }

func (d shared) reclaim(context.Context, Principal, string, bool) error { return nil }

func (d shared) enqueueActivity(ctx context.Context, p Principal, ns, idemKey string, build func(now time.Time) (storepkg.ActivityQueueEntry, string, []byte, string, []byte, []byte, error)) (storepkg.ActivityEnqueueResult, error) {
	return d.sh.EnqueueActivity(ctx, p, idemKey, build)
}

func (d shared) claimActivity(ctx context.Context, p Principal, ns, taskQueue, identity string, maxReap int, reapFn storepkg.ActivityReapMutator, claimFn storepkg.ActivityClaimMutator) (storepkg.ActivityClaimResult, error) {
	return d.sh.ClaimActivity(ctx, p, ns, taskQueue, identity, maxReap, reapFn, claimFn)
}

func (d shared) mutateActivity(ctx context.Context, p Principal, ns, activityID, runID string, mutateFn storepkg.ActivityMutator) ([]byte, *storepkg.ActivityWakeup, error) {
	return d.sh.MutateActivity(ctx, p, ns, activityID, runID, mutateFn)
}

func (d shared) reapExpiredActivities(ctx context.Context, p Principal, ns, taskQueue string, limit int, reapFn storepkg.ActivityReapMutator) ([]storepkg.ActivityReapedEvent, error) {
	return d.sh.ReapExpiredActivities(ctx, p, ns, taskQueue, limit, reapFn)
}

func (d shared) reapExpiredActivitiesGlobal(ctx context.Context, limit int, reapFn storepkg.ActivityReapMutator) ([]storepkg.ActivityReapedEvent, error) {
	return d.sh.ReapExpiredActivitiesGlobal(ctx, limit, reapFn)
}

func (d shared) nextActivityDue(ctx context.Context, p Principal, ns, taskQueue string) (int64, int64, error) {
	return d.sh.NextActivityDue(ctx, p, ns, taskQueue)
}

func (d shared) readyTenants(ctx context.Context, ns, taskQueue string) ([]storepkg.ReadyTenant, int64, int64, error) {
	return d.sh.ReadyTenants(ctx, ns, taskQueue)
}

func (d shared) hasPausedKey(ctx context.Context, p Principal, _ string, k1, k2, k3 string) bool {
	return d.sh.HasPausedKey(ctx, p, k1, k2, k3)
}

func (d shared) close() error { return d.sh.Close() }

// listInto loads every record under prefix into a typed slice.
func listInto[T any](s *store, prefix string) ([]T, error) {
	out := []T{}
	if err := s.list(prefix, func(_ string, body []byte) error {
		var v T
		if err := json.Unmarshal(body, &v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }
