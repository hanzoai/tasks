// Copyright © 2026 Hanzo AI. MIT License.

// Realtime event stream — native binary WebSocket + Pure-PQ ZAP push + SSE fallback.
//
// Every state-changing engine method emits an Event to the broker; HTTP
// clients subscribe via GET /v1/tasks/events:
//   - WebSocket upgrades stream compact native binary ZAP frames
//     (websocket.BinaryMessage, zero UTF-8 SSE serialization overhead).
//   - Plain HTTP GET requests retain text/event-stream SSE for existing
//     browser EventSource callers until switched.
//   - Native Go/service callers subscribe over Pure-PQ ZAP (OpcodeSubscribeEvents
//     0x0091 / OpcodeDeliverEvent 0x00B5 / OpcodeUnsubscribeEvents 0x0092).

package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/fasthttp/websocket"
	"github.com/valyala/fasthttp"
	"hanzo.ai/tasks/pkg/auth"
	"hanzo.ai/tasks/pkg/sdk/client"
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

// broker is a tiny fan-out: subscribers receive every event published.
// Bounded buffers per subscriber drop the oldest event under back-pressure
// rather than blocking the publisher. Designed for single-process tasks;
// Among replicas of one engine each replica has its own broker, and relays what it
// publishes through tap (EmbedConfig.Relay) to the others, which deliver it to their
// subscribers without relaying it again.
type broker struct {
	mu       sync.RWMutex
	nextID   atomic.Uint64
	subCount atomic.Int64
	subs     map[uint64]chan Event
	bufSize  int
	tap      func(Event)
}

func newBroker() *broker {
	return &broker{subs: map[uint64]chan Event{}, bufSize: 256}
}

func (b *broker) hasListeners() bool {
	return b.subCount.Load() > 0 || b.tap != nil
}

func (b *broker) subscribe() (uint64, <-chan Event) {
	id := b.nextID.Add(1)
	ch := make(chan Event, b.bufSize)
	b.mu.Lock()
	b.subs[id] = ch
	b.subCount.Add(1)
	b.mu.Unlock()
	return id, ch
}

func (b *broker) unsubscribe(id uint64) {
	b.mu.Lock()
	if ch, ok := b.subs[id]; ok {
		close(ch)
		delete(b.subs, id)
		b.subCount.Add(-1)
	}
	b.mu.Unlock()
}

func (b *broker) publish(e Event) {
	if b.subCount.Load() == 0 && b.tap == nil {
		return
	}
	if e.At == "" {
		e.At = nowRFC3339()
	}
	if b.subCount.Load() > 0 {
		b.deliver(e)
	}
	if b.tap != nil {
		b.tap(e)
	}
}

// deliver hands e to this replica's subscribers.
func (b *broker) deliver(e Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, ch := range b.subs {
		select {
		case ch <- e:
		default:
			// Drop the oldest then enqueue. Keeps the latest events
			// flowing to slow clients without backing up the engine.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- e:
			default:
			}
		}
	}
}

// encodeEventBinary serializes ev into a compact native binary ZAP frame
// (ZAP\x00 magic, FlagNativeBinary, OpcodeDeliverEvent) with zero UTF-8 SSE
// framing overhead. Shared by binary WebSocket streaming and ZAP event push.
func encodeEventBinary(ev Event) []byte {
	var data []byte
	if ev.Data != nil {
		if b, err := json.Marshal(ev.Data); err == nil {
			data = b
		}
	}
	return client.EncodeEventBinary(client.EventWire{
		Kind:       ev.Kind,
		OrgID:      ev.OrgID,
		Namespace:  ev.Namespace,
		WorkflowID: ev.WorkflowID,
		RunID:      ev.RunID,
		ScheduleID: ev.ScheduleID,
		BatchID:    ev.BatchID,
		At:         ev.At,
		Data:       data,
	})
}

var eventsWSUpgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 4096,
	Subprotocols:    []string{client.EventWSSubprotocol},
	CheckOrigin:     func(*http.Request) bool { return true },
}

var eventsFastWSUpgrader = websocket.FastHTTPUpgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 4096,
	Subprotocols:    []string{client.EventWSSubprotocol},
	CheckOrigin:     func(*fasthttp.RequestCtx) bool { return true },
}

// eventHeaders are the four an SSE event stream carries, in the order the
// browser reads them. Both transports set exactly these before the first frame.
var eventHeaders = [][2]string{
	{"Content-Type", "text/event-stream"},
	{"Cache-Control", "no-cache"},
	{"Connection", "keep-alive"},
	{"X-Accel-Buffering", "no"},
}

// eventsHandler serves GET /v1/tasks/events. WebSocket upgrade requests stream
// compact native binary ZAP frames (BinaryMessage, zero UTF-8 SSE framing);
// non-WS HTTP callers remain backwards-safe on text/event-stream SSE.
func (e *Embedded) eventsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		org := auth.OrgID(r.Context())
		if websocket.IsWebSocketUpgrade(r) {
			// Subscribe before writing 101 Switching Protocols so events emitted
			// immediately after the client handshake completes are never missed.
			id, ch := e.engine.broker.subscribe()
			conn, err := eventsWSUpgrader.Upgrade(w, r, nil)
			if err != nil {
				e.engine.broker.unsubscribe(id)
				return
			}
			e.feedWS(r.Context(), org, conn, id, ch)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			plain(http.StatusInternalServerError, "streaming unsupported").write(w)
			return
		}
		for _, h := range eventHeaders {
			w.Header().Set(h[0], h[1])
		}
		e.feed(r.Context(), org, w, func() error { flusher.Flush(); return nil })
	})
}

// feedWS streams Events over an upgraded WebSocket connection as compact native
// binary ZAP frames (websocket.BinaryMessage). Owns unsubscribing id and closing
// conn when ctx ends or the peer disconnects.
func (e *Embedded) feedWS(ctx context.Context, org string, conn *websocket.Conn, id uint64, ch <-chan Event) {
	defer e.engine.broker.unsubscribe(id)
	defer conn.Close()

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Drain client control frames (close/ping/pong) so peer disconnects cancel
	// streamCtx immediately without waiting for the next broker publish.
	go func() {
		defer cancel()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	// Close the underlying net.Conn when streamCtx ends to unblock ReadMessage.
	go func() {
		<-streamCtx.Done()
		_ = conn.Close()
	}()

	for {
		select {
		case <-streamCtx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if org != "" && ev.OrgID != org {
				continue
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, encodeEventBinary(ev)); err != nil {
				return
			}
		}
	}
}

// feed writes the engine's event stream to w until ctx ends, the subscription
// closes, or the client stops reading. org "" sees the full unscoped firehose
// (embedded/dev); otherwise only events tagged with that tenant. flush pushes
// each frame and reports a connection that can no longer take one.
func (e *Embedded) feed(ctx context.Context, org string, w io.Writer, flush func() error) {
	id, ch := e.engine.broker.subscribe()
	defer e.engine.broker.unsubscribe(id)

	// The hello frame says the stream is live, so it is sent once it is: a client that
	// has read it misses no event after it.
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
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if org != "" && ev.OrgID != org {
				continue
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
