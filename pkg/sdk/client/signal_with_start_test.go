// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/sdk/temporal"
)

// TestSignalWithStartWorkflowOpcode verifies the client stamps the
// correct opcode (0x0066) and wire shape on the outbound frame.
func TestSignalWithStartWorkflowOpcode(t *testing.T) {
	t.Parallel()
	const wantRunID = "sws-run-1"
	st := &stubTransport{
		dynamicReply: func(op uint16, _ []byte) (Message, uint32, string, error) {
			if op != opSignalWithStartWorkflow {
				return nil, 0, "", errors.New("wrong opcode")
			}
			return &WorkflowResponse{RunID: wantRunID}, 0, "", nil
		},
	}
	c, err := Dial(Options{Namespace: "billing", Transport: st})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	run, err := c.SignalWithStartWorkflow(
		context.Background(),
		"subscription-42", "ExtendTrial",
		map[string]any{"days": 7},
		StartWorkflowOptions{
			TaskQueue:                "billing-q",
			WorkflowExecutionTimeout: 5 * time.Minute,
			RetryPolicy: &temporal.RetryPolicy{
				MaximumAttempts: 3,
			},
		},
		"SubscriptionWorkflow",
		map[string]any{"org": "acme"},
	)
	if err != nil {
		t.Fatalf("SignalWithStartWorkflow: %v", err)
	}
	if st.gotOp != opSignalWithStartWorkflow {
		t.Fatalf("opcode = 0x%04x, want 0x%04x", st.gotOp, opSignalWithStartWorkflow)
	}
	if run.GetID() != "subscription-42" {
		t.Fatalf("GetID = %q", run.GetID())
	}
	if run.GetRunID() != wantRunID {
		t.Fatalf("GetRunID = %q", run.GetRunID())
	}
}

// TestSignalWithStartWorkflowEncodesFields verifies the wire
// shape carries both Start + Signal fields per schema/tasks.zap.
func TestSignalWithStartWorkflowEncodesFields(t *testing.T) {
	t.Parallel()
	st := &stubTransport{resp: &WorkflowResponse{RunID: "r"}}
	c, _ := Dial(Options{Namespace: "billing", Transport: st})
	defer c.Close()
	_, err := c.SignalWithStartWorkflow(
		context.Background(),
		"wf-1", "Go",
		"signal-arg",
		StartWorkflowOptions{TaskQueue: "q"},
		"WF",
		"arg0",
	)
	if err != nil {
		t.Fatalf("SignalWithStartWorkflow: %v", err)
	}
	var req StartWorkflowRequest
	if err := decodeStubRequestBody(st.gotBody, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.WorkflowID != "wf-1" || req.SignalName != "Go" || req.TaskQueue != "q" || req.WorkflowType != "WF" {
		t.Fatalf("request = %+v", req)
	}
	if string(req.SignalInput) != `"signal-arg"` || string(req.Input) != `["arg0"]` {
		t.Fatalf("signal input = %s, input = %s", req.SignalInput, req.Input)
	}
}

// TestSignalWithStartRequiresWorkflowID rejects empty workflowID.
func TestSignalWithStartRequiresWorkflowID(t *testing.T) {
	t.Parallel()
	st := &stubTransport{}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()
	_, err := c.SignalWithStartWorkflow(context.Background(), "", "sig", nil,
		StartWorkflowOptions{TaskQueue: "q"}, "WF")
	if err == nil {
		t.Fatal("expected error on empty workflowID")
	}
}

// TestSignalWithStartRequiresSignalName rejects empty signalName.
func TestSignalWithStartRequiresSignalName(t *testing.T) {
	t.Parallel()
	st := &stubTransport{}
	c, _ := Dial(Options{Transport: st})
	defer c.Close()
	_, err := c.SignalWithStartWorkflow(context.Background(), "wf", "", nil,
		StartWorkflowOptions{TaskQueue: "q"}, "WF")
	if err == nil {
		t.Fatal("expected error on empty signalName")
	}
}
