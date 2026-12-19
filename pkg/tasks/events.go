// Copyright © 2026 Hanzo AI. MIT License.

// Realtime event stream — Server-Sent Events for the Web UI.
//
// Every state-changing engine method emits an Event to the broker; HTTP
// clients subscribe via GET /v1/tasks/events (text/event-stream) and
// receive a live tail. The same event stream is reachable over the
// canonical ZAP wire as opcode 0x00B1 once a streaming opcode is
// added — until then SSE is the browser's only need.

package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/tasks/pkg/auth"
)

type Event struct {
	Kind       string `json:"kind"`             // workflow.started|workflow.canceled|workflow.terminated|workflow.signaled|schedule.created|schedule.paused|schedule.resumed|schedule.deleted|namespace.registered|batch.started
	OrgID      string `json:"org_id,omitempty"` // tenant scope; "" = unscoped (embedded/dev)
	Namespace  string `json:"namespace,omitempty"`
	WorkflowID string `json:"workflow_id,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	ScheduleID string `json:"schedule_id,omitempty"`
	BatchID    string `json:"batch_id,omitempty"`
	At         string `json:"at"`
	Data       any    `json:"data,omitempty"`
}

// Only identifiers and readiness hints are needed by a worker waiting to
// claim. Do not fan out task inputs, results or lease tokens in this mode.
type activitySignal struct {
	TaskQueue  string `json:"taskQueue,omitempty"`
	NotBefore  string `json:"notBefore,omitempty"`
	DeferCount int    `json:"deferCount,omitempty"`
}

func signalFor(data any) *activitySignal {
	switch a := data.(type) {
	case *StandaloneActivity:
		if a != nil {
			return &activitySignal{TaskQueue: a.TaskQueue, NotBefore: a.NotBefore, DeferCount: a.DeferCount}
		}
	case *activitySignal:
		return a
	case map[string]any:
		q, _ := a["taskQueue"].(string)
		nb, _ := a["notBefore"].(string)
		if q != "" || nb != "" {
			return &activitySignal{TaskQueue: q, NotBefore: nb}
		}
	}
	return nil
}

type streamScope struct {
	org, namespace, workflow, run string
	signals                       bool
}

// Only the authenticated context supplies org. Query fields can narrow a
// subscription further, but cannot change its principal.
func scopeFrom(org string, q url.Values) streamScope {
	return streamScope{org: org, namespace: q.Get("namespace"), workflow: q.Get("workflow_id"),
		run: q.Get("run_id"), signals: q.Get("view") == "signals"}
}

func (s streamScope) accepts(e Event) bool {
	return (s.org == "" || s.org == e.OrgID) && (s.namespace == "" || s.namespace == e.Namespace) &&
		(s.workflow == "" || s.workflow == e.WorkflowID) && (s.run == "" || s.run == e.RunID)
}

type eventSub struct {
	scope streamScope
	ch    chan Event
	gap   chan struct{}
}

// The broker never blocks a publisher. On overflow an SSE client must
// reconnect and reconcile. In-process subscribers keep the latest events.
// Among replicas of one engine each replica has its own broker, and relays what it
// publishes through tap (EmbedConfig.Relay) to the others, which deliver it to their
// subscribers without relaying it again.
type broker struct {
	mu      sync.RWMutex
	nextID  atomic.Uint64
	subs    map[uint64]eventSub
	bufSize int
	tap     func(Event)
}

func newBroker() *broker {
	return &broker{subs: map[uint64]eventSub{}, bufSize: 256}
}

func (b *broker) subscribe() (uint64, <-chan Event) {
	id, sub := b.listen(streamScope{}, false)
	return id, sub.ch
}

func (b *broker) listen(scope streamScope, stream bool) (uint64, eventSub) {
	id := b.nextID.Add(1)
	sub := eventSub{scope: scope, ch: make(chan Event, b.bufSize)}
	if stream {
		sub.gap = make(chan struct{}, 1)
	}
	b.mu.Lock()
	b.subs[id] = sub
	b.mu.Unlock()
	return id, sub
}

func (b *broker) unsubscribe(id uint64) {
	b.mu.Lock()
	if sub, ok := b.subs[id]; ok {
		close(sub.ch)
		delete(b.subs, id)
	}
	b.mu.Unlock()
}

func (b *broker) publish(e Event) {
	if e.At == "" {
		e.At = nowRFC3339()
	}
	b.deliver(e)
	if b.tap != nil {
		b.tap(e)
	}
}

// deliver hands e to this replica's subscribers.
func (b *broker) deliver(e Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, sub := range b.subs {
		if !sub.scope.accepts(e) {
			continue
		}
		ch := sub.ch
		msg := e
		if sub.scope.signals {
			msg.Data = nil
			if d := signalFor(e.Data); d != nil {
				msg.Data = d
			}
		}
		select {
		case ch <- msg:
		default:
			if sub.gap != nil {
				select {
				case sub.gap <- struct{}{}:
				default:
				}
				continue
			}
			// Drop the oldest then enqueue. Keeps the latest events
			// flowing to slow clients without backing up the engine.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- msg:
			default:
			}
		}
	}
}

// eventHeaders are the four an event stream carries, in the order the browser
// reads them. Both transports set exactly these before the first frame.
var eventHeaders = [][2]string{
	{"Content-Type", "text/event-stream"},
	{"Cache-Control", "no-cache"},
	{"Connection", "keep-alive"},
	{"X-Accel-Buffering", "no"},
}

// sseHandler streams Events as text/event-stream. Disconnects unsubscribe.
func (e *Embedded) sseHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			plain(http.StatusInternalServerError, "streaming unsupported").write(w)
			return
		}
		for _, h := range eventHeaders {
			w.Header().Set(h[0], h[1])
		}
		e.feed(r.Context(), scopeFrom(auth.OrgID(r.Context()), r.URL.Query()), w, func() error { flusher.Flush(); return nil })
	})
}

// feed writes the engine's event stream to w until ctx ends, the subscription
// closes, or the client stops reading. org "" sees the full unscoped firehose
// (embedded/dev); otherwise only events tagged with that tenant. flush pushes
// each frame and reports a connection that can no longer take one.
func (e *Embedded) feed(ctx context.Context, scope streamScope, w io.Writer, flush func() error) {
	// Subscribe before the first flush. A client can safely read its initial
	// snapshot as soon as it sees the headers.
	id, sub := e.engine.broker.listen(scope, true)
	defer e.engine.broker.unsubscribe(id)
	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	writeFeed(ctx, sub, w, flush, keepalive.C)
}

// Heartbeats are transport comments only. There is no state read or event.
func writeFeed(ctx context.Context, sub eventSub, w io.Writer, flush func() error, heartbeat <-chan time.Time) {
	if _, err := io.WriteString(w, ": hanzo-tasks event stream\n\n"); err != nil {
		return
	}
	if flush() != nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.gap:
			return
		case <-heartbeat:
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil || flush() != nil {
				return
			}
		case ev, ok := <-sub.ch:
			if !ok {
				return
			}
			body, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Kind, body); err != nil {
				return
			}
			if flush() != nil {
				return
			}
		}
	}
}
