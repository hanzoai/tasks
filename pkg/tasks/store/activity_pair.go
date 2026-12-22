// Copyright © 2026 Hanzo AI. MIT License.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ErrActivityInPeer means that the same activity ID is already in the
// alternate namespace. The caller must reconcile that run before retrying.
var ErrActivityInPeer = errors.New("activity already exists in the other namespace")

type activityCheck func(*sql.Tx, ActivityQueueEntry) error

func pairKey(entry ActivityQueueEntry, other string) (string, error) {
	if other == "" || entry.Namespace == "" || entry.Namespace == other ||
		entry.ActivityID == "" || entry.ActivityID != entry.RunID ||
		strings.ContainsAny(other+entry.Namespace+entry.ActivityID, "/\x00") {
		return "", errors.New("invalid activity namespace pair or execution ID")
	}
	return "act/" + other + "/" + entry.ActivityID + "/" + entry.RunID, nil
}

func conflicting(row *sql.Row) error {
	var found int
	err := row.Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return ErrActivityInPeer
}

// EnqueueActivityInPair serializes participating writers for one principal,
// namespace pair and ID before reading the opposite execution. No extra
// history, lease, task or persistent lock is written.
func (s *Shared) EnqueueActivityInPair(ctx context.Context, p Principal, idemKey, other string, build ActivityBuilder) (ActivityEnqueueResult, error) {
	return s.enqueueActivity(ctx, p, idemKey, build, func(tx *sql.Tx, entry ActivityQueueEntry) error {
		key, err := pairKey(entry, other)
		if err != nil {
			return err
		}
		if s.pg {
			// The statement after waiting must see the preceding commit.
			// A repeatable snapshot could still report an absent activity.
			var isolation string
			if err := tx.QueryRowContext(ctx, "SHOW transaction_isolation").Scan(&isolation); err != nil {
				return err
			}
			if isolation != "read committed" {
				return fmt.Errorf("paired activity start requires read committed, got %q", isolation)
			}
			a, b := entry.Namespace, other
			if a > b {
				a, b = b, a
			}
			lock := fmt.Sprintf("tasks:activity:%q:%q:%q:%q", p.String(), a, b, entry.ActivityID)
			if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lock); err != nil {
				return err
			}
		} else {
			// Reserve the SQLite writer before checking the other key.
			if _, err := tx.ExecContext(ctx, "UPDATE tasks_kv SET upd=upd WHERE 0"); err != nil {
				return err
			}
		}
		return conflicting(tx.QueryRowContext(ctx,
			"SELECT 1 FROM tasks_kv WHERE kind='act' AND principal=$1 AND key=$2", p.String(), key))
	})
}

// EnqueueActivityInPair uses the same SQLite writer in both directions.
// Only the target receives a row. Shards are locked in namespace order.
func (s *Shard) EnqueueActivityInPair(ctx context.Context, peer *Shard, idemKey string, build ActivityBuilder) (ActivityEnqueueResult, error) {
	if peer == nil || s.ns == peer.ns || s.principal != peer.principal || s.path == peer.path {
		return ActivityEnqueueResult{}, errors.New("invalid activity shard pair")
	}
	reserve := func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE kv SET upd=upd WHERE 0")
		return err
	}
	const query = "SELECT 1 FROM kv WHERE key=?"
	if s.ns < peer.ns {
		return s.enqueueActivity(ctx, idemKey, build, func(tx *sql.Tx, entry ActivityQueueEntry) error {
			key, err := pairKey(entry, peer.ns)
			if err != nil {
				return err
			}
			if err := reserve(tx); err != nil {
				return err
			}
			return conflicting(peer.db.QueryRowContext(ctx, query, key))
		})
	}
	var out ActivityEnqueueResult
	err := peer.runWriteTx(ctx, func(first *sql.Tx) error {
		if err := reserve(first); err != nil {
			return err
		}
		var err error
		out, err = s.enqueueActivity(ctx, idemKey, build, func(_ *sql.Tx, entry ActivityQueueEntry) error {
			key, err := pairKey(entry, peer.ns)
			if err != nil {
				return err
			}
			return conflicting(first.QueryRowContext(ctx, query, key))
		})
		return err
	})
	return out, err
}
