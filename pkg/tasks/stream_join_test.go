// Copyright © 2026 Hanzo AI. MIT License.
package tasks

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type streamJoinProbe struct {
	*httptest.ResponseRecorder
	flushed func()
}

func (p *streamJoinProbe) Flush() {
	p.ResponseRecorder.Flush()
	p.flushed()
}

// A consumer takes a snapshot as soon as the stream is acknowledged. If the
// broker joins any later, an intervening completion has no observer.
func TestStreamCompletionAtFirstFlush(t *testing.T) {
	b := newBroker()
	e := &Embedded{engine: &engine{broker: b}}
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	req := httptest.NewRequest("GET", "/events?namespace=gpu-jobs&workflow_id=j&run_id=r&view=signals", nil).WithContext(ctx)
	n := 0
	w := &streamJoinProbe{ResponseRecorder: httptest.NewRecorder(), flushed: func() {
		n++
		if n == 1 {
			b.publish(Event{Kind: "activity.completed", Namespace: "gpu-jobs", WorkflowID: "j", RunID: "r"})
		} else {
			stop()
		}
	}}
	e.sseHandler().ServeHTTP(w, req)
	if count := strings.Count(w.Body.String(), "event: activity.completed\n"); count != 1 || len(b.subs) != 0 {
		t.Fatalf("completed frames %d, flushes %d, subscriptions left %d", count, n, len(b.subs))
	}
}
