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

// Check the wire used by the Science CLI. The completion signal is enough to
// fetch one canonical receipt. Private task content stays out of the wake-up.
func TestStreamScopedCompletionWire(t *testing.T) {
	frame := func(scoped bool) string {
		t.Helper()
		b := newBroker()
		e := &Embedded{engine: &engine{broker: b}}
		ctx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		target := "/events?namespace=gpu-jobs"
		if scoped {
			target += "&workflow_id=%E6%B8%AC%E8%A9%A6&run_id=one&view=signals"
		}
		req := httptest.NewRequest("GET", target, nil).WithContext(ctx)
		event := Event{Kind: "activity.completed", Namespace: "gpu-jobs", WorkflowID: "測試", RunID: "one",
			At: "2026-01-01T00:00:00Z", Data: &StandaloneActivity{
				TaskQueue: "research", Input: "synthetic-input", LeaseToken: "synthetic-lease",
				Result: strings.Repeat("Q", 65536), DeferCount: 2,
			}}
		first := true
		w := &streamJoinProbe{ResponseRecorder: httptest.NewRecorder(), flushed: func() {
			if !first {
				stop()
				return
			}
			first = false
			if scoped {
				other := event
				other.RunID = "different"
				b.publish(other)
			}
			b.publish(event)
		}}
		e.sseHandler().ServeHTTP(w, req)
		s := w.Body.String()
		if strings.Count(s, "event: activity.completed\n") != 1 || strings.Contains(s, "different") || len(b.subs) != 0 {
			t.Fatal("expected one frame for the requested run and a clean disconnect")
		}
		return s
	}
	full, signal := frame(false), frame(true)
	for _, s := range []string{"synthetic-input", "synthetic-lease", strings.Repeat("Q", 128),
		"\"leaseToken\"", "\"result\"", "\"input\""} {
		if !strings.Contains(full, s) || strings.Contains(signal, s) {
			t.Fatal("incomplete full fixture or private signal")
		}
	}
	if !strings.Contains(signal, "\"deferCount\":2") || !strings.Contains(signal, "\"taskQueue\":\"research\"") {
		t.Fatal("missing scheduling hint")
	}
	t.Logf("full=%d scoped=%d wire=%q", len(full), len(signal), signal)
}
