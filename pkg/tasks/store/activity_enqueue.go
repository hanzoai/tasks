// Copyright © 2026 Hanzo AI. MIT License.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ActivityBuilder encodes a scheduled activity, its first event and its
// optional idempotency record at the transaction's timestamp.
type ActivityBuilder = func(now time.Time) (entry ActivityQueueEntry, actKey string, actJSON []byte, histKey string, histJSON []byte, idemJSON []byte, err error)

// EnqueueActivity atomically checks idempotency (when idemKey != ""), writes
// act/ + ahist/ + aidem/ rows to tasks_kv, indexes the activity in
// tasks_activity_queue, and emits a transactional Postgres NOTIFY.
func (s *Shared) EnqueueActivity(
	ctx context.Context,
	p Principal,
	idemKey string,
	build ActivityBuilder,
) (ActivityEnqueueResult, error) {
	return s.enqueueActivity(ctx, p, idemKey, build, nil)
}

func (s *Shared) enqueueActivity(
	ctx context.Context,
	p Principal,
	idemKey string,
	build ActivityBuilder,
	check activityCheck,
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
		if check != nil {
			if err := check(tx, entry); err != nil {
				return err
			}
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

// EnqueueActivity atomically creates (or idempotently returns) an activity on a Shard.
func (s *Shard) EnqueueActivity(
	ctx context.Context,
	idemKey string,
	build ActivityBuilder,
) (ActivityEnqueueResult, error) {
	return s.enqueueActivity(ctx, idemKey, build, nil)
}

func (s *Shard) enqueueActivity(
	ctx context.Context,
	idemKey string,
	build ActivityBuilder,
	check activityCheck,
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
		if check != nil {
			if err := check(tx, entry); err != nil {
				return err
			}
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
