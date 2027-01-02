// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// TestQueryWorkflowOpcode confirms 0x0067 is used on the outbound
// frame and the body carries the run and the query type.
func TestQueryWorkflowOpcode(t *testing.T) {
	t.Parallel()
	st := &stubTransport{
		dynamicReply: func(op uint16, _ []byte) (Message, uint32, string, error) {
			if op != opQueryWorkflow {
				return nil, 0, "", errors.New("wrong opcode")
			}
			result, _ := json.Marshal(map[string]any{"pending": 3})
			return &QueryResponse{Result: result}, 0, "", nil
		},
	}
	c, _ := Dial(Options{Namespace: "billing", Transport: st})
	defer c.Close()

	ev, err := c.QueryWorkflow(context.Background(), "wf-1", "run-1", "getBalance", 1)
	if err != nil {
		t.Fatalf("QueryWorkflow: %v", err)
	}
	if !ev.HasValue() {
		t.Fatal("expected HasValue=true")
	}
	var got struct {
		Pending int `json:"pending"`
	}
	if err := ev.Get(&got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Pending != 3 {
		t.Fatalf("decoded = %+v", got)
	}
	if st.gotOp != opQueryWorkflow {
		t.Fatalf("opcode = 0x%04x, want 0x%04x", st.gotOp, opQueryWorkflow)
	}

	var req WorkflowRequest
	if err := decodeStubRequestBody(st.gotBody, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.WorkflowID != "wf-1" || req.RunID != "run-1" || req.Name != "getBalance" || string(req.Input) != "[1]" {
		t.Fatalf("request = %+v", req)
	}
}

// TestQueryWorkflowEmptyResult returns an EncodedValue that reports
// HasValue=false when the server answers with no result payload.
func TestQueryWorkflowEmptyResult(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &QueryResponse{}}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()
	ev, err := c.QueryWorkflow(context.Background(), "wf", "", "q")
	if err != nil {
		t.Fatalf("QueryWorkflow: %v", err)
	}
	if ev.HasValue() {
		t.Fatal("empty payload must report HasValue=false")
	}
}

// TestQueryWorkflowRequiresWorkflowID rejects empty workflowID.
func TestQueryWorkflowRequiresWorkflowID(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &QueryResponse{}}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()
	if _, err := c.QueryWorkflow(context.Background(), "", "", "q"); err == nil {
		t.Fatal("expected error")
	}
	if _, err := c.QueryWorkflow(context.Background(), "wf", "", ""); err == nil {
		t.Fatal("expected error on empty queryType")
	}
}
