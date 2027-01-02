package client

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// stubTransport is a test double that captures the opcode and JSON
// request body the client emits, and replays a canned response as a
// full ZAP envelope frame. Mirrors the fake-server pattern used by
// pkg/tasks/client_test.go (httptest server) — swapped for an
// in-process Transport because the v1 wire is ZAP, not HTTP.
type stubTransport struct {
	resp         Message
	respStatus   uint32
	respDetail   string
	callErr      error
	gotOp        uint16
	gotBody      []byte
	callCount    int
	dynamicReply func(op uint16, body []byte) (Message, uint32, string, error)
	closed       bool
}

func (s *stubTransport) Call(ctx context.Context, op uint16, body []byte) ([]byte, error) {
	s.callCount++
	s.gotOp = op
	s.gotBody = append([]byte(nil), body...)
	if s.callErr != nil {
		return nil, s.callErr
	}

	reply := s.resp
	status := s.respStatus
	detail := s.respDetail
	if s.dynamicReply != nil {
		rb, st, dt, err := s.dynamicReply(op, body)
		if err != nil {
			return nil, err
		}
		reply = rb
		status = st
		detail = dt
	}

	var payload []byte
	if reply != nil {
		var err error
		if payload, err = Encode(reply); err != nil {
			return nil, err
		}
	}
	return encodeTestResponseFrame(op, status, detail, payload), nil
}

func (s *stubTransport) Close() error { s.closed = true; return nil }

// Handle satisfies client.Transport. The stub does not deliver server-
// pushed messages — tests that exercise push paths use a different
// transport.
func (s *stubTransport) Handle(opcode uint16, fn func(from string, body []byte)) {
	_ = opcode
	_ = fn
}

// Dial needs an address. It does not need a PORT: a filesystem path is a
// valid address and dials a unix socket.
func TestDialRequiresAddress(t *testing.T) {
	t.Parallel()
	if _, err := Dial(Options{}); err == nil {
		t.Fatal("expected Dial to reject Options with no address")
	}
	// A socket path is refused for being absent, never for being portless.
	_, err := Dial(Options{Address: filepath.Join(t.TempDir(), "absent.sock")})
	if err == nil {
		t.Fatal("expected Dial to fail against a socket nothing is serving")
	}
	if strings.Contains(err.Error(), "missing port") {
		t.Fatalf("a socket path must not be parsed as host:port: %v", err)
	}
}

func TestDialAndCloseWithInjectedTransport(t *testing.T) {
	t.Parallel()
	st := &stubTransport{}
	c, err := Dial(Options{
		Namespace: "scoped",
		Identity:  "tester",
		Transport: st,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	c.Close()
	if !st.closed {
		t.Fatal("expected transport to be closed by Client.Close")
	}

	// Subsequent calls on a closed client must surface ErrClosed.
	if err := c.CancelWorkflow(context.Background(), "wf", ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed, got %v", err)
	}
}

func TestDialDefaultNamespace(t *testing.T) {
	t.Parallel()
	st := &stubTransport{}
	c, err := Dial(Options{Transport: st})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	if err := c.CancelWorkflow(context.Background(), "wf-1", ""); err != nil {
		t.Fatalf("CancelWorkflow: %v", err)
	}
	var req StartWorkflowRequest
	if err := decodeStubRequestBody(st.gotBody, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.Namespace != wantNS || req.WorkflowID != "wf-1" || req.WorkflowType != "settlement.run" || req.TaskQueue != "ats" {
		t.Fatalf("request = %+v", req)
	}
	if got, want := string(req.Input), `[{"org_id":"o1"}]`; got != want {
		t.Fatalf("input = %s, want %s", got, want)
	}
}

func TestServerErrorSurfaces(t *testing.T) {
	t.Parallel()
	st := &stubTransport{callErr: errors.New("server status 500: boom")}
	c, err := Dial(Options{Transport: st})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	if err := c.CancelWorkflow(context.Background(), "wf", ""); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestSignalWorkflowValidatesInput(t *testing.T) {
	t.Parallel()
	st := &stubTransport{}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()
	if err := c.SignalWorkflow(context.Background(), "", "", "sig", nil); err == nil {
		t.Fatal("expected error on empty workflowID")
	}
	if err := c.SignalWorkflow(context.Background(), "wf", "", "", nil); err == nil {
		t.Fatal("expected error on empty signalName")
	}
}

func TestExecuteWorkflowRequiresTaskQueue(t *testing.T) {
	t.Parallel()
	st := &stubTransport{}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()
	if _, err := c.ExecuteWorkflow(context.Background(), StartWorkflowOptions{ID: "wf"}, "t"); err == nil {
		t.Fatal("expected error on missing task queue")
	}
}
