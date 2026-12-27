// Copyright © 2026 Hanzo AI. MIT License.

package store

import (
	"context"
	"database/sql"
	"time"
)

// ActivityRef names one run of one activity. The zero value names none.
type ActivityRef struct {
	ActivityID string
	RunID      string
}

// ReadyActivity is an activity a claim could take now.
type ReadyActivity struct {
	ActivityRef
	Value []byte
}

// ReadyActivities answers the activities of (p, ns, taskQueue) a claim could take now,
// in the order claims take them, at most limit of them. It takes none and locks
// nothing: another claim may have one of them by the time the caller asks for it. It
// also answers when the next one is due, and the store's clock.
func (s *Shared) ReadyActivities(ctx context.Context, p Principal, ns, taskQueue string, limit int) (ready []ReadyActivity, nextDueNs, nowNs int64, err error) {
	if s.closed.Load() {
		return nil, 0, 0, ErrClosed
	}
	s.actQueries.Add(1)
	err = s.runTx(ctx, func(tx *sql.Tx) error {
		ready = nil
		var err error
		if nowNs, err = s.nowNsTx(ctx, tx); err != nil {
			return err
		}
		if nextDueNs, err = s.nextDueTx(ctx, tx, p.String(), ns, taskQueue, nowNs); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT q.activity_id, q.run_id, kv.value
			FROM tasks_activity_queue q
			JOIN tasks_kv kv ON kv.kind = 'act' AND kv.principal = q.principal
			  AND kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
			WHERE q.principal = $1
			  AND q.namespace = $2
			  AND ($3 = '' OR q.task_queue = $3)
			  AND q.status = '`+ActivityStatusScheduled+`'
			  AND q.run_at_ns <= $4
			ORDER BY q.priority DESC, q.run_at_ns ASC, q.scheduled_at_ns ASC, q.activity_id ASC, q.run_id ASC
			LIMIT $5`, p.String(), ns, taskQueue, nowNs, limit)
		if err != nil {
			return err
		}
		ready, err = scanReady(rows)
		return err
	})
	return ready, nextDueNs, nowNs, err
}

// ReadyActivities is Shared.ReadyActivities on this Shard.
func (s *Shard) ReadyActivities(ctx context.Context, ns, taskQueue string, limit int) (ready []ReadyActivity, nextDueNs, nowNs int64, err error) {
	err = s.runWriteTx(ctx, func(tx *sql.Tx) error {
		ready, nowNs = nil, time.Now().UTC().UnixNano()
		var err error
		if nextDueNs, err = shardNextDueTx(ctx, tx, ns, taskQueue, nowNs); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT q.activity_id, q.run_id, kv.value
			FROM tasks_activity_queue q
			JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
			WHERE q.namespace = ?
			  AND (? = '' OR q.task_queue = ?)
			  AND q.status = '`+ActivityStatusScheduled+`'
			  AND q.run_at_ns <= ?
			ORDER BY q.priority DESC, q.run_at_ns ASC, q.scheduled_at_ns ASC, q.activity_id ASC, q.run_id ASC
			LIMIT ?`, ns, taskQueue, taskQueue, nowNs, limit)
		if err != nil {
			return err
		}
		ready, err = scanReady(rows)
		return err
	})
	return ready, nextDueNs, nowNs, err
}

func scanReady(rows *sql.Rows) ([]ReadyActivity, error) {
	defer rows.Close()
	var out []ReadyActivity
	for rows.Next() {
		var r ReadyActivity
		if err := rows.Scan(&r.ActivityID, &r.RunID, &r.Value); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
