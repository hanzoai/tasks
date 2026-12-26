// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"bytes"
	"errors"
	"testing"

	"lux.network/zap"
)

func TestWireBinary_WorkflowAndActivityDeliveries(t *testing.T) {
	t.Parallel()

	rawHist := []byte{0x00, 0x01, 0xFE, 0xFF, '{', '"', 'k', '"', ':', '1', '}'}
	wfIn := &WorkflowTask{
		TaskToken:        []byte("wf|tok|abc"),
		WorkflowID:       "wf-bin-1",
		RunID:            "run-bin-1",
		WorkflowTypeName: "OrderWorkflow",
		History:          rawHist,
		NextPageToken:    []byte{0xAA, 0xBB},
	}
	wfFrame := EncodeWorkflowTaskDelivery(wfIn)
	if !IsFramedZAP(wfFrame) {
		t.Fatalf("workflow delivery must start with ZAP magic")
	}
	wfMsg, err := zap.Parse(wfFrame)
	if err != nil {
		t.Fatalf("zap.Parse workflow delivery: %v", err)
	}
	if !IsNativeBinary(wfMsg) {
		t.Fatalf("workflow delivery missing FlagNativeBinary")
	}
	if wfMsg.Flags()>>8 != OpcodeDeliverWorkflowTask {
		t.Fatalf("opcode = 0x%04x, want 0x%04x", wfMsg.Flags()>>8, OpcodeDeliverWorkflowTask)
	}
	wfOut, err := DecodeWorkflowTaskDelivery(wfFrame)
	if err != nil {
		t.Fatalf("DecodeWorkflowTaskDelivery: %v", err)
	}
	if !bytes.Equal(wfOut.TaskToken, wfIn.TaskToken) ||
		wfOut.WorkflowID != wfIn.WorkflowID ||
		wfOut.RunID != wfIn.RunID ||
		wfOut.WorkflowTypeName != wfIn.WorkflowTypeName ||
		!bytes.Equal(wfOut.History, rawHist) ||
		!bytes.Equal(wfOut.NextPageToken, wfIn.NextPageToken) {
		t.Fatalf("workflow delivery mismatch: got %+v want %+v", wfOut, wfIn)
	}

	rawInput := []byte{0x00, 0xFF, 0x10, 0x20, '"', 'x', '"'}
	actIn := &ActivityTask{
		TaskToken:             []byte("act|tok|xyz"),
		WorkflowID:            "wf-bin-1",
		RunID:                 "run-bin-1",
		ActivityID:            "act-0",
		ActivityTypeName:      "ChargeCard",
		Input:                 rawInput,
		ScheduledTimeMs:       1735200000123,
		StartToCloseTimeoutMs: 60_000,
		HeartbeatTimeoutMs:    5_000,
	}
	actFrame := EncodeActivityTaskDelivery(actIn)
	if !IsFramedZAP(actFrame) {
		t.Fatalf("activity delivery must start with ZAP magic")
	}
	actOut, err := DecodeActivityTaskDelivery(actFrame)
	if err != nil {
		t.Fatalf("DecodeActivityTaskDelivery: %v", err)
	}
	if !bytes.Equal(actOut.TaskToken, actIn.TaskToken) ||
		actOut.ActivityID != actIn.ActivityID ||
		actOut.ActivityTypeName != actIn.ActivityTypeName ||
		!bytes.Equal(actOut.Input, rawInput) ||
		actOut.ScheduledTimeMs != actIn.ScheduledTimeMs ||
		actOut.StartToCloseTimeoutMs != actIn.StartToCloseTimeoutMs ||
		actOut.HeartbeatTimeoutMs != actIn.HeartbeatTimeoutMs ||
		actOut.WorkflowID != actIn.WorkflowID ||
		actOut.RunID != actIn.RunID {
		t.Fatalf("activity delivery mismatch: got %+v want %+v", actOut, actIn)
	}
}

func TestWireBinary_CancelQuerySubscribeAndCommands(t *testing.T) {
	t.Parallel()

	// CancelRequestDelivery
	cIn := CancelRequestDelivery{
		Namespace:  "acme",
		WorkflowID: "wf-c",
		RunID:      "run-c",
		Reason:     "user cancel",
		Identity:   "u@hanzo.ai",
	}
	cOut, err := DecodeCancelRequestDelivery(EncodeCancelRequestDelivery(0x00B3, cIn))
	if err != nil || cOut != cIn {
		t.Fatalf("cancel roundtrip: got=%+v err=%v want=%+v", cOut, err, cIn)
	}

	// QueryDelivery (raw binary args, zero base64)
	qIn := QueryDelivery{
		Token:      "qtok-1",
		Namespace:  "acme",
		WorkflowID: "wf-q",
		RunID:      "run-q",
		QueryType:  "state",
		Args:       []byte{0x00, 0x01, 0xFE, 0xFF},
	}
	qOut, err := DecodeQueryDelivery(EncodeQueryDelivery(0x00B4, qIn))
	if err != nil || qOut.Token != qIn.Token || qOut.QueryType != qIn.QueryType || !bytes.Equal(qOut.Args, qIn.Args) {
		t.Fatalf("query roundtrip: got=%+v err=%v", qOut, err)
	}

	// RespondQuery
	rqIn := RespondQueryWire{
		Token:     "qtok-1",
		Result:    []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x00},
		Error:     "",
		AuthToken: "jwt-tok",
	}
	rqMsg, err := zap.Parse(EncodeRespondQueryRequest(0x00C4, rqIn))
	if err != nil {
		t.Fatalf("parse respond-query: %v", err)
	}
	rqOut, err := DecodeRespondQueryRequest(rqMsg)
	if err != nil || rqOut.Token != rqIn.Token || !bytes.Equal(rqOut.Result, rqIn.Result) || rqOut.AuthToken != rqIn.AuthToken {
		t.Fatalf("respond-query roundtrip: got=%+v err=%v", rqOut, err)
	}

	// Subscribe + AttachBinaryAuthToken + Response
	subFrame := EncodeSubscribeTasksRequest(OpcodeSubscribeWorkflowTasks, SubscribeTasksWire{
		Namespace:     "acme",
		TaskQueue:     "gpu",
		TaskQueueKind: 1,
		Identity:      "worker-1",
		WorkerBuildID: "v1.53",
	})
	subFrameAuthed, err := AttachBinaryAuthToken(OpcodeSubscribeWorkflowTasks, subFrame, "Bearer secret-jwt")
	if err != nil {
		t.Fatalf("AttachBinaryAuthToken: %v", err)
	}
	subMsg, err := zap.Parse(subFrameAuthed)
	if err != nil {
		t.Fatalf("parse subscribe: %v", err)
	}
	subOut, err := DecodeSubscribeTasksRequest(subMsg)
	if err != nil {
		t.Fatalf("DecodeSubscribeTasksRequest: %v", err)
	}
	if subOut.Namespace != "acme" || subOut.TaskQueue != "gpu" || subOut.TaskQueueKind != 1 ||
		subOut.Identity != "worker-1" || subOut.AuthToken != "Bearer secret-jwt" {
		t.Fatalf("subscribe mismatch: %+v", subOut)
	}
	subRespMsg, err := EncodeSubscribeTasksResponse("sub-42", 200, "")
	if err != nil {
		t.Fatalf("EncodeSubscribeTasksResponse: %v", err)
	}
	gotSubID, err := DecodeSubscribeTasksResponse(subRespMsg.Bytes())
	if err != nil || gotSubID != "sub-42" {
		t.Fatalf("DecodeSubscribeTasksResponse: subID=%q err=%v", gotSubID, err)
	}

	// CommandsEnvelope binary ZAP codec
	cmdsIn := []WorkflowCommand{
		{
			Kind:           2,
			Seq:            7,
			ActivityType:   "RunModel",
			Input:          []byte{0x00, 0x01, 0x02, 0xFF},
			TaskQueue:      "gpu-lane",
			StartToCloseMs: 45_000,
			HeartbeatMs:    5_000,
			RetryPolicy: &RetryPolicyJSON{
				InitialIntervalMs:      1000,
				BackoffCoefficient:     2.5,
				MaximumIntervalMs:      60_000,
				MaximumAttempts:        5,
				NonRetryableErrorTypes: []string{"InvalidArg", "Fatal"},
			},
		},
		{
			Kind:   0,
			Result: []byte{0x00, '"', 'o', 'k', '"', 0xFF},
		},
	}
	cmdBytes := EncodeCommandsBinary(cmdsIn)
	if !IsFramedZAP(cmdBytes) {
		t.Fatalf("CommandsEnvelope must be framed ZAP")
	}
	cmdsOut, err := DecodeCommandsBinary(cmdBytes)
	if err != nil {
		t.Fatalf("DecodeCommandsBinary: %v", err)
	}
	if len(cmdsOut) != 2 || cmdsOut[0].Seq != 7 || cmdsOut[0].ActivityType != "RunModel" ||
		!bytes.Equal(cmdsOut[0].Input, cmdsIn[0].Input) ||
		cmdsOut[0].RetryPolicy == nil || cmdsOut[0].RetryPolicy.BackoffCoefficient != 2.5 ||
		len(cmdsOut[0].RetryPolicy.NonRetryableErrorTypes) != 2 ||
		!bytes.Equal(cmdsOut[1].Result, cmdsIn[1].Result) {
		t.Fatalf("commands roundtrip mismatch: got=%+v", cmdsOut)
	}

	// EnvelopeWithAuth
	envFrame, err := EncodeEnvelopeWithAuth(opHealth, []byte(`{}`), "my-jwt")
	if err != nil {
		t.Fatalf("EncodeEnvelopeWithAuth: %v", err)
	}
	envMsg, err := zap.Parse(envFrame)
	if err != nil {
		t.Fatalf("parse envelope: %v", err)
	}
	if got := DecodeEnvelopeAuthToken(envMsg); got != "my-jwt" {
		t.Fatalf("DecodeEnvelopeAuthToken = %q, want my-jwt", got)
	}
}

func TestParseZAPAddress_SchemesAndFailClosed(t *testing.T) {
	addr, reqPQ, err := ParseZAPAddress("zap+pq://tasks.hanzo.svc:9999", false)
	if err != nil || addr != "tasks.hanzo.svc:9999" || !reqPQ {
		t.Fatalf("zap+pq:// got (%q, %v, %v)", addr, reqPQ, err)
	}
	addr, reqPQ, err = ParseZAPAddress("zap+purepq://127.0.0.1:9999", false)
	if err != nil || addr != "127.0.0.1:9999" || !reqPQ {
		t.Fatalf("zap+purepq:// got (%q, %v, %v)", addr, reqPQ, err)
	}
	if _, _, err := ParseZAPAddress("zap://127.0.0.1:9999", true); !errors.Is(err, ErrPlainZAPForbidden) {
		t.Fatalf("plain zap:// with requirePQ=true must fail closed with ErrPlainZAPForbidden, got %v", err)
	}
	addr, reqPQ, err = ParseZAPAddress("/run/tasks.sock", true)
	if err != nil || addr != "/run/tasks.sock" || !reqPQ {
		t.Fatalf("unix socket got (%q, %v, %v)", addr, reqPQ, err)
	}
	// Unix socket always resolves nil TLS even when requirePQ=true.
	if cfg, err := ResolveClientPQTLS(nil, "/run/tasks.sock", true); err != nil || cfg != nil {
		t.Fatalf("unix socket TLS must be (nil, nil), got (%v, %v)", cfg, err)
	}
}
