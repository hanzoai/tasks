// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
)

// eventStubTransport supports server-pushed OpcodeDeliverEvent frames
// alongside OpcodeSubscribeEvents / OpcodeUnsubscribeEvents RPCs.
type eventStubTransport struct {
	mu       sync.Mutex
	handlers map[uint16]func(from string, body []byte)
	calls    []uint16
	subID    string
	unsubCh  chan string
	closed   bool
}

func newEventStubTransport() *eventStubTransport {
	return &eventStubTransport{
		handlers: make(map[uint16]func(from string, body []byte)),
		subID:    "ev-sub-1",
		unsubCh:  make(chan string, 4),
	}
}

func (s *eventStubTransport) Call(ctx context.Context, op uint16, body []byte) ([]byte, error) {
	s.mu.Lock()
	s.calls = append(s.calls, op)
	subID := s.subID
	s.mu.Unlock()

	switch op {
	case OpcodeSubscribeEvents:
		payload, _ := json.Marshal(map[string]string{"subscription_id": subID})
		return encodeTestResponseFrame(op, 200, "", payload), nil
	case OpcodeUnsubscribeEvents:
		var req map[string]string
		_ = json.Unmarshal(body, &req)
		select {
		case s.unsubCh <- req["subscription_id"]:
		default:
		}
		payload, _ := json.Marshal(map[string]bool{"ok": true})
		return encodeTestResponseFrame(op, 200, "", payload), nil
	default:
		return encodeTestResponseFrame(op, 200, "", []byte(`{}`)), nil
	}
}

func (s *eventStubTransport) Handle(opcode uint16, fn func(from string, body []byte)) {
	s.mu.Lock()
	s.handlers[opcode] = fn
	s.mu.Unlock()
}

func (s *eventStubTransport) pushEvent(ev Event) {
	s.mu.Lock()
	fn := s.handlers[OpcodeDeliverEvent]
	s.mu.Unlock()
	if fn == nil {
		return
	}
	b, _ := json.Marshal(ev)
	fn("tasks-server", b)
}

func (s *eventStubTransport) pushBinaryEvent(ev EventWire) {
	s.mu.Lock()
	fn := s.handlers[OpcodeDeliverEvent]
	s.mu.Unlock()
	if fn == nil {
		return
	}
	fn("tasks-server", EncodeEventBinary(ev))
}

func (s *eventStubTransport) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func TestClientSubscribeEventsOverSharedZAP(t *testing.T) {
	t.Parallel()
	tr := newEventStubTransport()
	c, err := Dial(Options{Namespace: "prod", Transport: tr})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	ch1, err := c.SubscribeEvents(ctx)
	if err != nil {
		t.Fatalf("SubscribeEvents #1: %v", err)
	}
	ch2, err := c.SubscribeEvents(ctx)
	if err != nil {
		t.Fatalf("SubscribeEvents #2: %v", err)
	}

	want := Event{
		Kind:       "workflow.started",
		Namespace:  "prod",
		WorkflowID: "wf-123",
		RunID:      "run-1",
		At:         "2026-12-27T00:00:00Z",
	}
	tr.pushEvent(want)

	for i, ch := range []<-chan Event{ch1, ch2} {
		select {
		case got := <-ch:
			if got.Kind != want.Kind || got.WorkflowID != want.WorkflowID {
				t.Fatalf("subscriber %d got %+v, want %+v", i+1, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("subscriber %d timed out waiting for pushed ZAP event", i+1)
		}
	}

	cancel()

	// Both subscriptions should issue OpcodeUnsubscribeEvents and close their channels.
	for i := 0; i < 2; i++ {
		select {
		case gotID := <-tr.unsubCh:
			if gotID != "ev-sub-1" {
				t.Fatalf("unsubscribed id = %q, want ev-sub-1", gotID)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for unsubscribe #%d", i+1)
		}
	}
	for i, ch := range []<-chan Event{ch1, ch2} {
		select {
		case _, ok := <-ch:
			if ok {
				t.Fatalf("subscriber %d channel expected closed after cancel", i+1)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("subscriber %d channel not closed after cancel", i+1)
		}
	}
}

func TestSubscribeEventsDefaultsToPurePQZAP(t *testing.T) {
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "true")

	// Plain zap:// must fail closed when Pure-PQ is required.
	_, err := SubscribeEvents(context.Background(), "zap://127.0.0.1:9999")
	if err == nil || !strings.Contains(err.Error(), "plain zap:// is forbidden") {
		t.Fatalf("expected ErrPlainZAPForbidden for zap://, got %v", err)
	}

	// Empty addr rejected.
	if _, err := SubscribeEvents(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty addr")
	}
}

func TestSubscribeEventsHTTPFallbackStillWorks(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tasks/events" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, ": hello\n\n")
		fmt.Fprint(w, "event: workflow.started\ndata: {\"kind\":\"workflow.started\",\"workflow_id\":\"wf-http\",\"at\":\"2026-12-27T00:00:00Z\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ch, err := SubscribeEvents(ctx, srv.URL)
	if err != nil {
		t.Fatalf("SubscribeEvents HTTP fallback: %v", err)
	}
	select {
	case ev := <-ch:
		if ev.Kind != "workflow.started" || ev.WorkflowID != "wf-http" {
			t.Fatalf("got %+v, want workflow.started/wf-http", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HTTP SSE event")
	}
}

func TestClientSubscribeEventsOverSharedZAPBinaryFrame(t *testing.T) {
	t.Parallel()
	tr := newEventStubTransport()
	c, err := Dial(Options{Namespace: "prod", Transport: tr})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.SubscribeEvents(ctx)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}

	tr.pushBinaryEvent(EventWire{
		Kind:       "workflow.completed",
		Namespace:  "prod",
		WorkflowID: "wf-bin-zap",
		RunID:      "run-9",
		At:         "2026-12-30T20:00:00Z",
		Data:       []byte(`{"ok":true}`),
	})

	select {
	case got := <-ch:
		if got.Kind != "workflow.completed" || got.WorkflowID != "wf-bin-zap" || got.RunID != "run-9" {
			t.Fatalf("got %+v, want workflow.completed/wf-bin-zap/run-9", got)
		}
		m, ok := got.Data.(map[string]any)
		if !ok || m["ok"] != true {
			t.Fatalf("decoded Data = %#v, want map[ok:true]", got.Data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for binary ZAP event")
	}
}

func TestSubscribeEventsBinaryWebSocketRoundTrip(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{
		Subprotocols: []string{EventWSSubprotocol},
		CheckOrigin:  func(*http.Request) bool { return true },
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tasks/events" {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Decoy text/SSE frame MUST be ignored by binary WS reader.
		_ = conn.WriteMessage(websocket.TextMessage, []byte("data: {\"kind\":\"sse.ignored\"}\n\n"))
		frame := EncodeEventBinary(EventWire{
			Kind:       "workflow.started",
			Namespace:  "default",
			WorkflowID: "wf-ws-native",
			RunID:      "run-ws",
			At:         "2026-12-30T20:00:00Z",
			Data:       []byte(`{"mode":"binary"}`),
		})
		_ = conn.WriteMessage(websocket.BinaryMessage, frame)
		// Keep socket open until peer closes.
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	// Both http:// (defaults to WS binary when supported) and explicit ws://.
	for _, addr := range []string{srv.URL, "ws://" + strings.TrimPrefix(srv.URL, "http://")} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ch, err := SubscribeEvents(ctx, addr)
		if err != nil {
			cancel()
			t.Fatalf("SubscribeEvents(%q): %v", addr, err)
		}
		select {
		case ev := <-ch:
			if ev.Kind != "workflow.started" || ev.WorkflowID != "wf-ws-native" || ev.RunID != "run-ws" {
				cancel()
				t.Fatalf("addr %q got %+v, want workflow.started/wf-ws-native/run-ws", addr, ev)
			}
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatalf("addr %q timed out waiting for binary WebSocket event", addr)
		}
		cancel()
	}
}

func TestNormalizeEventsWSURL(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"http://127.0.0.1:7243":                 "ws://127.0.0.1:7243/v1/tasks/events",
		"http://127.0.0.1:7243/":                "ws://127.0.0.1:7243/v1/tasks/events",
		"https://tasks.hanzo.ai":                "wss://tasks.hanzo.ai/v1/tasks/events",
		"http://127.0.0.1:7243/v1/tasks/events": "ws://127.0.0.1:7243/v1/tasks/events",
		"ws://127.0.0.1:7243":                   "ws://127.0.0.1:7243/v1/tasks/events",
		"wss://tasks.hanzo.ai/v1/tasks/events":  "wss://tasks.hanzo.ai/v1/tasks/events",
		"https://api.hanzo.ai/edge/":            "wss://api.hanzo.ai/edge/v1/tasks/events",
	}
	for in, want := range cases {
		got, err := normalizeEventsWSURL(in)
		if err != nil || got != want {
			t.Fatalf("normalizeEventsWSURL(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
}
