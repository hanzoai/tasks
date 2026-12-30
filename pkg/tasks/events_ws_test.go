// Copyright © 2026 Hanzo AI. MIT License.

package tasks_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"hanzo.ai/tasks/pkg/auth"
	"hanzo.ai/tasks/pkg/sdk/client"
	"hanzo.ai/tasks/pkg/tasks"
	"lux.network/zap"
)

func TestEventsHandler_BinaryWebSocketWireAndRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	emb, err := tasks.Embed(ctx, tasks.EmbedConfig{
		Address: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
	})
	if err != nil {
		t.Fatalf("tasks.Embed: %v", err)
	}
	defer emb.Stop(context.Background())

	mux := http.NewServeMux()
	mux.Handle("/v1/tasks/events", emb.EventsHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Raw WebSocket wire check: MUST send BinaryMessage carrying a native
	// binary ZAP frame (ZAP\x00 + FlagNativeBinary + OpcodeDeliverEvent) with
	// zero UTF-8 SSE framing ("data: " / "event: ").
	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://") + "/v1/tasks/events"
	dialer := &websocket.Dialer{
		Subprotocols: []string{client.EventWSSubprotocol},
	}
	conn, resp, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if got := conn.Subprotocol(); got != client.EventWSSubprotocol {
		t.Fatalf("subprotocol = %q, want %q", got, client.EventWSSubprotocol)
	}

	// 2. SDK client subscriptions: both http:// (auto-upgraded to binary WS)
	// and explicit ws://.
	httpCh, err := client.SubscribeEvents(ctx, srv.URL)
	if err != nil {
		t.Fatalf("client.SubscribeEvents(http://): %v", err)
	}
	wsCh, err := client.SubscribeEvents(ctx, "ws://"+strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("client.SubscribeEvents(ws://): %v", err)
	}

	want := tasks.Event{
		Kind:       "workflow.started",
		Namespace:  "prod",
		WorkflowID: "wf-ws-bin-1",
		RunID:      "run-ws-1",
		ScheduleID: "sched-1",
		BatchID:    "batch-1",
		At:         "2026-12-30T20:00:00Z",
		Data:       map[string]any{"queue": "gpu-h100"},
	}
	emb.Hear(want)

	// Verify raw WebSocket frame is strictly binary ZAP (no SSE text framing).
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	msgType, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ws ReadMessage: %v", err)
	}
	if msgType != websocket.BinaryMessage {
		t.Fatalf("ws msgType = %d, want BinaryMessage (%d)", msgType, websocket.BinaryMessage)
	}
	if !client.IsFramedZAP(raw) {
		t.Fatalf("ws binary payload must start with ZAP\\x00 magic, got %q", raw)
	}
	if bytes.Contains(raw, []byte("data: ")) || bytes.Contains(raw, []byte("event: ")) {
		t.Fatalf("ws binary frame leaked SSE framing: %q", raw)
	}
	zmsg, err := zap.Parse(raw)
	if err != nil {
		t.Fatalf("zap.Parse ws frame: %v", err)
	}
	if !client.IsNativeBinary(zmsg) {
		t.Fatalf("ws ZAP frame missing FlagNativeBinary (flags=0x%04x)", zmsg.Flags())
	}
	if op := zmsg.Flags() >> 8; op != client.OpcodeDeliverEvent {
		t.Fatalf("ws ZAP opcode = 0x%04x, want 0x%04x", op, client.OpcodeDeliverEvent)
	}
	decoded, err := client.DecodeEventBinary(raw)
	if err != nil {
		t.Fatalf("DecodeEventBinary: %v", err)
	}
	if decoded.Kind != want.Kind || decoded.Namespace != want.Namespace ||
		decoded.WorkflowID != want.WorkflowID || decoded.RunID != want.RunID ||
		decoded.ScheduleID != want.ScheduleID || decoded.BatchID != want.BatchID ||
		decoded.At != want.At {
		t.Fatalf("decoded binary event mismatch: got %+v, want %+v", decoded, want)
	}

	// Verify both SDK client channels decoded the binary WebSocket event.
	for name, ch := range map[string]<-chan client.Event{"http->ws": httpCh, "ws": wsCh} {
		select {
		case got := <-ch:
			if got.Kind != want.Kind || got.WorkflowID != want.WorkflowID || got.RunID != want.RunID || got.Namespace != want.Namespace {
				t.Fatalf("%s event mismatch: got %+v, want %+v", name, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s timed out waiting for binary WebSocket event", name)
		}
	}
}

func TestEventsHandler_BinaryWebSocketTenantIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	emb, err := tasks.Embed(ctx, tasks.EmbedConfig{
		Address: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
	})
	if err != nil {
		t.Fatalf("tasks.Embed: %v", err)
	}
	defer emb.Stop(context.Background())

	evHandler := emb.EventsHandler()
	mux := http.NewServeMux()
	mux.Handle("/v1/tasks/events", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(auth.WithIdentity(r.Context(), "org-alpha", "", "u1", "u1@alpha.test"))
		evHandler.ServeHTTP(w, r)
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ch, err := client.SubscribeEventsWS(ctx, srv.URL)
	if err != nil {
		t.Fatalf("SubscribeEventsWS: %v", err)
	}

	emb.Hear(tasks.Event{
		Kind:       "workflow.started",
		OrgID:      "org-beta",
		WorkflowID: "wf-other-tenant",
		At:         "2026-12-30T20:00:00Z",
	})
	emb.Hear(tasks.Event{
		Kind:       "workflow.started",
		OrgID:      "org-alpha",
		WorkflowID: "wf-alpha-only",
		At:         "2026-12-30T20:00:01Z",
	})

	select {
	case got := <-ch:
		if got.WorkflowID != "wf-alpha-only" {
			t.Fatalf("tenant leak: got workflow %q, want wf-alpha-only", got.WorkflowID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for org-alpha event")
	}
}

func TestEventsHandler_SSEBackwardsCompatible(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	emb, err := tasks.Embed(ctx, tasks.EmbedConfig{
		Address: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
	})
	if err != nil {
		t.Fatalf("tasks.Embed: %v", err)
	}
	defer emb.Stop(context.Background())

	mux := http.NewServeMux()
	mux.Handle("/v1/tasks/events", emb.EventsHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/tasks/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE GET: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), ": hanzo-tasks event stream") {
		t.Fatalf("expected SSE hello line, got %q (err=%v)", sc.Text(), sc.Err())
	}

	emb.Hear(tasks.Event{
		Kind:       "workflow.started",
		WorkflowID: "wf-sse-compat",
		At:         "2026-12-30T20:00:00Z",
	})

	found := false
	for sc.Scan() {
		if strings.Contains(sc.Text(), "wf-sse-compat") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("did not receive SSE event (err=%v)", sc.Err())
	}
}

func TestPurePQ_ResolveTLS_EnforcesNextProtosNil(t *testing.T) {
	pki := genTestMLDSA65PKI(t)

	srvCfg, err := client.ResolveServerPQTLS(&tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientCAs:    pki.caPool,
		NextProtos:   []string{"h2", "zap-stream/1"},
	}, "127.0.0.1:9999", true)
	if err != nil {
		t.Fatalf("ResolveServerPQTLS: %v", err)
	}
	if len(srvCfg.NextProtos) != 0 {
		t.Fatalf("server NextProtos = %v, want nil (Pure Native Binary PQ ZAP)", srvCfg.NextProtos)
	}
	if srvCfg.MinVersion != tls.VersionTLS13 || srvCfg.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("server TLS versions = (%x, %x), want TLS 1.3", srvCfg.MinVersion, srvCfg.MaxVersion)
	}
	if len(srvCfg.CurvePreferences) != 1 || srvCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("server CurvePreferences = %v, want [MLKEM1024]", srvCfg.CurvePreferences)
	}

	cliCfg, err := client.ResolveClientPQTLS(&tls.Config{
		Certificates: []tls.Certificate{pki.clientCert},
		RootCAs:      pki.caPool,
		ServerName:   "hanzo-pq-zap.internal",
		NextProtos:   []string{"h2", "zap-stream/1"},
	}, "127.0.0.1:9999", true)
	if err != nil {
		t.Fatalf("ResolveClientPQTLS: %v", err)
	}
	if len(cliCfg.NextProtos) != 0 {
		t.Fatalf("client NextProtos = %v, want nil (Pure Native Binary PQ ZAP)", cliCfg.NextProtos)
	}
	if cliCfg.MinVersion != tls.VersionTLS13 || cliCfg.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("client TLS versions = (%x, %x), want TLS 1.3", cliCfg.MinVersion, cliCfg.MaxVersion)
	}
	if len(cliCfg.CurvePreferences) != 1 || cliCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("client CurvePreferences = %v, want [MLKEM1024]", cliCfg.CurvePreferences)
	}
}
