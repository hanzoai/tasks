// Copyright © 2026 Hanzo AI. MIT License.
package tasks

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStreamSubscribeBeforeHello(t *testing.T) {
	b := newBroker()
	e := &Embedded{engine: &engine{broker: b}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var body bytes.Buffer
	flushes := 0
	scope := scopeFrom("mine", url.Values{"namespace": {"jobs"}, "workflow_id": {"j"}, "run_id": {"one"}, "org": {"other"}, "view": {"signals"}})
	e.feed(ctx, scope, &body, func() error {
		flushes++
		if flushes == 1 {
			ev := Event{OrgID: "mine", Kind: "activity.scheduled", Namespace: "jobs", WorkflowID: "j", RunID: "one", Data: &StandaloneActivity{TaskQueue: "queue:box", NotBefore: "2030-01-01T00:00:00Z", Input: "secret", LeaseToken: "secret", Result: "secret"}}
			b.publish(ev)
			for i := 0; i < 300; i++ {
				foreign := ev
				foreign.OrgID = "other"
				b.publish(foreign)
				other := ev
				other.RunID = "two"
				b.publish(other)
			}
		} else {
			cancel()
		}
		return nil
	})
	if flushes != 2 || len(b.subs) != 0 || !strings.Contains(body.String(), "queue:box") || !strings.Contains(body.String(), "2030-01-01") || strings.Contains(body.String(), "secret") || strings.Contains(body.String(), "other") {
		t.Fatalf("unexpected stream %d %s", flushes, body.String())
	}
}

func TestStreamIdleKeepaliveAndDisconnect(t *testing.T) {
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	var body bytes.Buffer
	flushes := 0
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	writeFeed(ctx, eventSub{}, &body, func() error {
		flushes++
		if flushes == 2 {
			return io.ErrClosedPipe
		}
		return nil
	}, ticks)
	if flushes != 2 || body.String() != ": hanzo-tasks event stream\n\n: keep-alive\n\n" || ctx.Err() != nil {
		t.Fatalf("idle stream %q", body.String())
	}
}

func TestStreamOverflowForcesReconciliation(t *testing.T) {
	b := newBroker()
	b.bufSize = 1
	id, sub := b.listen(streamScope{org: "x"}, true)
	defer b.unsubscribe(id)
	for i := 0; i < 500; i++ {
		b.publish(Event{Kind: "activity.scheduled", OrgID: "x"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	writeFeed(ctx, sub, io.Discard, func() error { return nil }, nil)
	if ctx.Err() != nil {
		t.Fatal("missed event did not close stream")
	}
}

func TestStreamReconnectClaimIncludesFutureDeadline(t *testing.T) {
	en, h := httpFixture(t)
	_, err := en.StartActivityWithOptions("default", StartActivityOptions{
		ActivityID: "scheduled", Type: TypeRef{Name: "work"}, TaskQueue: "assigned", NotBefore: time.Now().Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"unrelated", "assigned"} {
		res := httptest.NewRecorder()
		h.ServeHTTP(res, httptest.NewRequest("POST", "/v1/tasks/namespaces/default/activities/claim",
			strings.NewReader(`{"taskQueue":"`+q+`","identity":"worker","waitSeconds":0}`)))
		if res.Code != http.StatusNoContent {
			t.Fatal(res.Code, res.Body.String())
		}
		v := res.Header().Get(nextReadyHeader)
		if q == "unrelated" {
			if v != "" {
				t.Fatal("leaked a different queue's deadline")
			}
		} else if ms, err := strconv.ParseInt(v, 10, 64); err != nil || ms < 30000 || ms > 125000 {
			t.Fatalf("bad deadline %q, err=%v", v, err)
		}
	}
}

func TestStreamSignalRelay(t *testing.T) {
	for _, data := range []any{&StandaloneActivity{TaskQueue: "q", NotBefore: "t"}, map[string]any{"taskQueue": "q", "notBefore": "t", "credentials": "hidden"}, &activitySignal{TaskQueue: "q", NotBefore: "t"}} {
		v := signalFor(data)
		if v == nil || v.TaskQueue != "q" || v.NotBefore != "t" {
			t.Fatal("missing relay hints")
		}
	}
}
