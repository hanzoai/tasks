// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// VisitActivityRuns reads this tenant's executions of one standalone activity
// in run ID order. It returns the first reader or visitor error. The scan is
// paged, not a snapshot. A concurrent start still needs an idempotency key.
func (v View) VisitActivityRuns(ctx context.Context, ns, id string, visit func(*StandaloneActivity) error) error {
	if id == "" || strings.ContainsAny(ns, "/\x00") || strings.ContainsRune(id, '\x00') || visit == nil {
		return errors.New("invalid activity lookup")
	}
	ns = normalizeNamespace(ns)
	prefix := actKey(ns, id, "")
	const pageSize = 16
	var after string
	s := v.en.store
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var page []StandaloneActivity
		n := 0
		err := s.be.scan(ctx, s.principal, prefix, after, pageSize, func(key string, body []byte) error {
			if key <= after || !strings.HasPrefix(key, prefix) {
				return errors.New("invalid activity key order")
			}
			after = key
			n++
			_, name, run, ok := storepkg.ParseActKey(key)
			if !ok {
				return errors.New("invalid activity key")
			}
			// The storage key also covers longer names such as id + "/child".
			if name != id {
				return nil
			}
			var row StandaloneActivity
			if err := json.Unmarshal(body, &row); err != nil {
				return err
			}
			if row.Execution.WorkflowId != id || row.Execution.RunId != run {
				return errors.New("stored activity does not match its key")
			}
			page = append(page, row)
			return nil
		})
		if err != nil {
			return err
		}
		// A visitor can perform another read, including on a single-connection
		// shard. Release the database cursor before handing it the row.
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(&page[i]); err != nil {
				return err
			}
		}
		if n < pageSize {
			return ctx.Err()
		}
	}
}
