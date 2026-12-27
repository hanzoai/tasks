// Copyright © 2026 Hanzo AI. MIT License.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
)

const (
	sqlSharedGetKV = `SELECT value FROM tasks_kv WHERE kind = $1 AND principal = $2 AND key = $3`
	sqlSharedPutKV = `INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (kind, principal, key) DO UPDATE SET value = excluded.value, upd = excluded.upd`
	sqlSharedPutIdem = `INSERT INTO tasks_kv (kind, principal, key, value, upd) VALUES ('aidem', $1, $2, $3, $4)
		ON CONFLICT (kind, principal, key) DO NOTHING`
	sqlSharedUpdActKV = `UPDATE tasks_kv SET value = $1, upd = $2 WHERE kind = 'act' AND principal = $3 AND key = $4`
	sqlSharedUpsertQ  = `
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
			updated_at_ns    = excluded.updated_at_ns`
	sqlSharedDelQ       = `DELETE FROM tasks_activity_queue WHERE principal = $1 AND namespace = $2 AND activity_id = $3 AND run_id = $4`
	sqlSharedUpdClaimed = `
		UPDATE tasks_activity_queue
		SET status = $1,
		    identity = $2,
		    run_at_ns = 0,
		    lease_expires_ns = $3,
		    lease_epoch = $4,
		    lease_token = $5,
		    heartbeat_ns = $6,
		    updated_at_ns = $7
		WHERE principal = $8 AND namespace = $9 AND activity_id = $10 AND run_id = $11`
	sqlSharedCheckPause = `SELECT value FROM tasks_kv WHERE kind = 'tqpause' AND principal = $1 AND key IN ($2, $3, $4)`

	sqlSharedNextDueQ = `SELECT
		(SELECT MIN(run_at_ns) FROM tasks_activity_queue
		 WHERE principal = $1 AND namespace = $2 AND task_queue = $3
		   AND status = '` + ActivityStatusScheduled + `' AND run_at_ns > $4),
		(SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
		 WHERE principal = $1 AND namespace = $2 AND task_queue = $3
		   AND status = '` + ActivityStatusStarted + `' AND lease_expires_ns > 0)`
	sqlSharedNextDueAny = `SELECT
		(SELECT MIN(run_at_ns) FROM tasks_activity_queue
		 WHERE principal = $1 AND namespace = $2
		   AND status = '` + ActivityStatusScheduled + `' AND run_at_ns > $3),
		(SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
		 WHERE principal = $1 AND namespace = $2
		   AND status = '` + ActivityStatusStarted + `' AND lease_expires_ns > 0)`

	sqlSharedClaimQSQLite = `SELECT q.activity_id, q.run_id, q.task_queue, q.lease_epoch, kv.value
		FROM tasks_activity_queue q
		LEFT JOIN tasks_kv kv
		  ON kv.kind = 'act' AND kv.principal = q.principal
		 AND kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
		WHERE q.principal = $1
		  AND q.namespace = $2
		  AND q.task_queue = $3
		  AND q.status = '` + ActivityStatusScheduled + `'
		  AND q.run_at_ns <= $4
		ORDER BY q.priority DESC, q.run_at_ns ASC, q.scheduled_at_ns ASC, q.activity_id ASC, q.run_id ASC
		LIMIT 1`
	sqlSharedClaimAnySQLite = `SELECT q.activity_id, q.run_id, q.task_queue, q.lease_epoch, kv.value
		FROM tasks_activity_queue q
		LEFT JOIN tasks_kv kv
		  ON kv.kind = 'act' AND kv.principal = q.principal
		 AND kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
		WHERE q.principal = $1
		  AND q.namespace = $2
		  AND q.status = '` + ActivityStatusScheduled + `'
		  AND q.run_at_ns <= $3
		ORDER BY q.priority DESC, q.run_at_ns ASC, q.scheduled_at_ns ASC, q.activity_id ASC, q.run_id ASC
		LIMIT 1`

	sqlSharedSelActAndQSQLite = `SELECT kv.value,
		q.task_queue, q.status, q.priority, q.scheduled_at_ns, q.run_at_ns, q.lease_expires_ns,
		q.lease_epoch, q.lease_token, q.identity, q.attempt, q.max_attempts, q.heartbeat_ns, q.updated_at_ns
		FROM tasks_kv kv
		LEFT JOIN tasks_activity_queue q
		  ON q.principal = kv.principal AND q.namespace = $1 AND q.activity_id = $2 AND q.run_id = $3
		WHERE kv.kind = 'act' AND kv.principal = $4 AND kv.key = $5`
)

type sharedStmts struct {
	getKV        *sql.Stmt
	putKV        *sql.Stmt
	putIdem      *sql.Stmt
	updActKV     *sql.Stmt
	upsertQ      *sql.Stmt
	delQ         *sql.Stmt
	updClaimedQ  *sql.Stmt
	checkPause   *sql.Stmt
	reapQ        *sql.Stmt
	reapAny      *sql.Stmt
	claimQ       *sql.Stmt
	claimAny     *sql.Stmt
	nextDueQ     *sql.Stmt
	nextDueAny   *sql.Stmt
	selActForUpd *sql.Stmt
	selQForUpd   *sql.Stmt
	selActAndQ   *sql.Stmt
}

func (s *Shared) prepareStmts(ctx context.Context) *sharedStmts {
	prep := func(q string) *sql.Stmt {
		st, err := s.db.PrepareContext(ctx, q)
		if err != nil {
			return nil
		}
		return st
	}
	reapQSQL := `SELECT activity_id, run_id, task_queue
		FROM tasks_activity_queue
		WHERE principal = $1 AND namespace = $2 AND task_queue = $3
		  AND status = '` + ActivityStatusStarted + `'
		  AND lease_expires_ns > 0 AND lease_expires_ns < $4
		ORDER BY lease_expires_ns ASC LIMIT $5`
	reapAnySQL := `SELECT activity_id, run_id, task_queue
		FROM tasks_activity_queue
		WHERE principal = $1 AND namespace = $2
		  AND status = '` + ActivityStatusStarted + `'
		  AND lease_expires_ns > 0 AND lease_expires_ns < $3
		ORDER BY lease_expires_ns ASC LIMIT $4`
	claimQSQL := sqlSharedClaimQSQLite
	claimAnySQL := sqlSharedClaimAnySQLite
	selActSQL := `SELECT value FROM tasks_kv WHERE kind = 'act' AND principal = $1 AND key = $2`
	selQSQL := `SELECT task_queue, status, priority, scheduled_at_ns, run_at_ns, lease_expires_ns,
		lease_epoch, lease_token, identity, attempt, max_attempts, heartbeat_ns, updated_at_ns
		FROM tasks_activity_queue
		WHERE principal = $1 AND namespace = $2 AND activity_id = $3 AND run_id = $4`
	if s.pg {
		reapQSQL += ` FOR UPDATE SKIP LOCKED`
		reapAnySQL += ` FOR UPDATE SKIP LOCKED`
		claimQSQL = `SELECT activity_id, run_id, task_queue, lease_epoch
			FROM tasks_activity_queue
			WHERE principal = $1 AND namespace = $2 AND task_queue = $3
			  AND status = '` + ActivityStatusScheduled + `' AND run_at_ns <= $4
			ORDER BY priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC
			LIMIT 1 FOR UPDATE SKIP LOCKED`
		claimAnySQL = `SELECT activity_id, run_id, task_queue, lease_epoch
			FROM tasks_activity_queue
			WHERE principal = $1 AND namespace = $2
			  AND status = '` + ActivityStatusScheduled + `' AND run_at_ns <= $3
			ORDER BY priority DESC, run_at_ns ASC, scheduled_at_ns ASC, activity_id ASC, run_id ASC
			LIMIT 1 FOR UPDATE SKIP LOCKED`
		selActSQL += ` FOR UPDATE`
		selQSQL += ` FOR UPDATE`
	}
	st := &sharedStmts{
		getKV:        prep(sqlSharedGetKV),
		putKV:        prep(sqlSharedPutKV),
		putIdem:      prep(sqlSharedPutIdem),
		updActKV:     prep(sqlSharedUpdActKV),
		upsertQ:      prep(sqlSharedUpsertQ),
		delQ:         prep(sqlSharedDelQ),
		updClaimedQ:  prep(sqlSharedUpdClaimed),
		checkPause:   prep(sqlSharedCheckPause),
		reapQ:        prep(reapQSQL),
		reapAny:      prep(reapAnySQL),
		claimQ:       prep(claimQSQL),
		claimAny:     prep(claimAnySQL),
		nextDueQ:     prep(sqlSharedNextDueQ),
		nextDueAny:   prep(sqlSharedNextDueAny),
		selActForUpd: prep(selActSQL),
		selQForUpd:   prep(selQSQL),
	}
	if !s.pg {
		st.selActAndQ = prep(sqlSharedSelActAndQSQLite)
	}
	return st
}

func (st *sharedStmts) close() {
	if st == nil {
		return
	}
	for _, s := range []*sql.Stmt{
		st.getKV, st.putKV, st.putIdem, st.updActKV, st.upsertQ, st.delQ,
		st.updClaimedQ, st.checkPause, st.reapQ, st.reapAny, st.claimQ,
		st.claimAny, st.nextDueQ, st.nextDueAny, st.selActForUpd,
		st.selQForUpd, st.selActAndQ,
	} {
		if s != nil {
			_ = s.Close()
		}
	}
}

func execTxStmt(ctx context.Context, tx *sql.Tx, stmt *sql.Stmt, q string, args ...any) (sql.Result, error) {
	if stmt != nil {
		return tx.StmtContext(ctx, stmt).ExecContext(ctx, args...)
	}
	return tx.ExecContext(ctx, q, args...)
}

func queryRowTxStmt(ctx context.Context, tx *sql.Tx, stmt *sql.Stmt, q string, args ...any) *sql.Row {
	if stmt != nil {
		return tx.StmtContext(ctx, stmt).QueryRowContext(ctx, args...)
	}
	return tx.QueryRowContext(ctx, q, args...)
}

func queryTxStmt(ctx context.Context, tx *sql.Tx, stmt *sql.Stmt, q string, args ...any) (*sql.Rows, error) {
	if stmt != nil {
		return tx.StmtContext(ctx, stmt).QueryContext(ctx, args...)
	}
	return tx.QueryContext(ctx, q, args...)
}

// HasPausedKey checks up to three tqpause keys in a single indexed prepared
// query (returning immediately on zero rows without JSON unmarshaling).
func (s *Shared) HasPausedKey(ctx context.Context, p Principal, k1, k2, k3 string) bool {
	if s.closed.Load() {
		return false
	}
	pStr := p.String()
	var (
		rows *sql.Rows
		err  error
	)
	if s.stmts != nil && s.stmts.checkPause != nil {
		rows, err = s.stmts.checkPause.QueryContext(ctx, pStr, k1, k2, k3)
	} else {
		rows, err = s.db.QueryContext(ctx, sqlSharedCheckPause, pStr, k1, k2, k3)
	}
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if rows.Scan(&raw) != nil {
			continue
		}
		var st struct {
			Paused bool `json:"paused"`
		}
		if json.Unmarshal(raw, &st) == nil && st.Paused {
			return true
		}
	}
	return false
}

// ── Shard prepared statements ───────────────────────────────────────────────

const (
	sqlShardGetKV = `SELECT value FROM kv WHERE key=?`
	sqlShardPutKV = `INSERT INTO kv(key, value, upd) VALUES(?, ?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, upd=excluded.upd`
	sqlShardDelKV = `DELETE FROM kv WHERE key=?`
	sqlShardUpdKV = `UPDATE kv SET value = ?, upd = ? WHERE key = ?`

	sqlShardUpsertQ = `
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
			updated_at_ns    = excluded.updated_at_ns`
	sqlShardDelQ       = `DELETE FROM tasks_activity_queue WHERE namespace = ? AND activity_id = ? AND run_id = ?`
	sqlShardUpdClaimed = `
		UPDATE tasks_activity_queue
		SET status = ?,
		    identity = ?,
		    run_at_ns = 0,
		    lease_expires_ns = ?,
		    lease_epoch = ?,
		    lease_token = ?,
		    heartbeat_ns = ?,
		    updated_at_ns = ?
		WHERE namespace = ? AND activity_id = ? AND run_id = ?`

	sqlShardReapQ = `SELECT q.activity_id, q.run_id, q.task_queue, kv.value
		FROM tasks_activity_queue q
		JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
		WHERE q.namespace = ? AND q.task_queue = ?
		  AND q.status = '` + ActivityStatusStarted + `'
		  AND q.lease_expires_ns > 0 AND q.lease_expires_ns < ?
		ORDER BY q.lease_expires_ns ASC LIMIT ?`
	sqlShardReapAny = `SELECT q.activity_id, q.run_id, q.task_queue, kv.value
		FROM tasks_activity_queue q
		JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
		WHERE q.namespace = ?
		  AND q.status = '` + ActivityStatusStarted + `'
		  AND q.lease_expires_ns > 0 AND q.lease_expires_ns < ?
		ORDER BY q.lease_expires_ns ASC LIMIT ?`

	sqlShardClaimQ = `SELECT q.activity_id, q.run_id, q.task_queue, q.lease_epoch, kv.value
		FROM tasks_activity_queue q
		JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
		WHERE q.namespace = ? AND q.task_queue = ?
		  AND q.status = '` + ActivityStatusScheduled + `' AND q.run_at_ns <= ?
		ORDER BY q.priority DESC, q.run_at_ns ASC, q.scheduled_at_ns ASC, q.activity_id ASC, q.run_id ASC
		LIMIT 1`
	sqlShardClaimAny = `SELECT q.activity_id, q.run_id, q.task_queue, q.lease_epoch, kv.value
		FROM tasks_activity_queue q
		JOIN kv ON kv.key = 'act/' || q.namespace || '/' || q.activity_id || '/' || q.run_id
		WHERE q.namespace = ?
		  AND q.status = '` + ActivityStatusScheduled + `' AND q.run_at_ns <= ?
		ORDER BY q.priority DESC, q.run_at_ns ASC, q.scheduled_at_ns ASC, q.activity_id ASC, q.run_id ASC
		LIMIT 1`

	sqlShardNextDueQ = `SELECT
		(SELECT MIN(run_at_ns) FROM tasks_activity_queue
		 WHERE namespace = ? AND task_queue = ? AND status = '` + ActivityStatusScheduled + `' AND run_at_ns > ?),
		(SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
		 WHERE namespace = ? AND task_queue = ? AND status = '` + ActivityStatusStarted + `' AND lease_expires_ns > 0)`
	sqlShardNextDueAny = `SELECT
		(SELECT MIN(run_at_ns) FROM tasks_activity_queue
		 WHERE namespace = ? AND status = '` + ActivityStatusScheduled + `' AND run_at_ns > ?),
		(SELECT MIN(lease_expires_ns) FROM tasks_activity_queue
		 WHERE namespace = ? AND status = '` + ActivityStatusStarted + `' AND lease_expires_ns > 0)`

	sqlShardSelActAndQ = `SELECT kv.value,
		q.task_queue, q.status, q.priority, q.scheduled_at_ns, q.run_at_ns, q.lease_expires_ns,
		q.lease_epoch, q.lease_token, q.identity, q.attempt, q.max_attempts, q.heartbeat_ns, q.updated_at_ns
		FROM kv
		LEFT JOIN tasks_activity_queue q
		  ON q.namespace = ? AND q.activity_id = ? AND q.run_id = ?
		WHERE kv.key = ?`
)

type shardStmts struct {
	getKV       *sql.Stmt
	putKV       *sql.Stmt
	delKV       *sql.Stmt
	updKV       *sql.Stmt
	upsertQ     *sql.Stmt
	delQ        *sql.Stmt
	updClaimedQ *sql.Stmt
	reapQ       *sql.Stmt
	reapAny     *sql.Stmt
	claimQ      *sql.Stmt
	claimAny    *sql.Stmt
	nextDueQ    *sql.Stmt
	nextDueAny  *sql.Stmt
	selActAndQ  *sql.Stmt
}

func (s *Shard) prepareShardStmts() *shardStmts {
	prep := func(q string) *sql.Stmt {
		st, err := s.db.Prepare(q)
		if err != nil {
			return nil
		}
		return st
	}
	return &shardStmts{
		getKV:       prep(sqlShardGetKV),
		putKV:       prep(sqlShardPutKV),
		delKV:       prep(sqlShardDelKV),
		updKV:       prep(sqlShardUpdKV),
		upsertQ:     prep(sqlShardUpsertQ),
		delQ:        prep(sqlShardDelQ),
		updClaimedQ: prep(sqlShardUpdClaimed),
		reapQ:       prep(sqlShardReapQ),
		reapAny:     prep(sqlShardReapAny),
		claimQ:      prep(sqlShardClaimQ),
		claimAny:    prep(sqlShardClaimAny),
		nextDueQ:    prep(sqlShardNextDueQ),
		nextDueAny:  prep(sqlShardNextDueAny),
		selActAndQ:  prep(sqlShardSelActAndQ),
	}
}

func (st *shardStmts) close() {
	if st == nil {
		return
	}
	for _, s := range []*sql.Stmt{
		st.getKV, st.putKV, st.delKV, st.updKV, st.upsertQ, st.delQ,
		st.updClaimedQ, st.reapQ, st.reapAny, st.claimQ, st.claimAny,
		st.nextDueQ, st.nextDueAny, st.selActAndQ,
	} {
		if s != nil {
			_ = s.Close()
		}
	}
}
