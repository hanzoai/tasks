// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"lux.network/zap"
)

// Low-byte ZAP header flags. lux.network/zap routes handlers exclusively on
// the high byte (`msg.Flags() >> 8`), leaving the low byte for wire-format
// signaling without changing any opcode.
const (
	// FlagNativeBinary marks a direct native binary ZAP struct frame (no JSON
	// envelope wrapper). Used across all internal worker/dispatch/subscribe/
	// delivery/query/cancel/command RPCs.
	FlagNativeBinary uint16 = 0x0001

	// FlagEnvelopeAuth marks an envelope frame carrying a native binary auth
	// token at EnvelopeAuthToken (offset 20, object size 32) instead of
	// JSON-mutating the body map.
	FlagEnvelopeAuth uint16 = 0x0002
)

// Envelope field offsets shared by client and server.
// Bytes fields occupy 8 bytes each (relOffset u32 + len u32).
const (
	EnvelopeBody       = 0  // Bytes  [0..7]
	EnvelopeStatus     = 8  // Uint32 [8..11]
	EnvelopeError      = 12 // Bytes  [12..19]
	EnvelopeAuthToken  = 20 // Bytes  [20..27] (valid when FlagEnvelopeAuth set)
	EnvelopeObjectSize = 32
)

// Binary field offsets for worker subscribe / unsubscribe / delivery / query
// / child-workflow RPCs. All byte/text fields are 8-byte aligned slots.
const (
	// SubscribeTasksRequest (objectSize = 64)
	// FieldNamespace=0, FieldTaskQueueName=8, FieldTaskQueueKind=16,
	// FieldIdentity=24, FieldWorkerBuildID=32 come from transport.go.
	FieldSubscribeAuthToken  = 40
	FieldSubscribeSDKName    = 48
	FieldSubscribeSDKVersion = 56
	SubscribeReqObjectSize   = 64

	// SubscribeTasksResponse (objectSize = 32; shares EnvelopeStatus/Error offsets)
	FieldRespSubID          = 20
	SubscribeRespObjectSize = 32

	// UnsubscribeTasksRequest (objectSize = 16)
	FieldUnsubID        = 0
	FieldUnsubAuthToken = 8
	UnsubReqObjectSize  = 16

	// WorkflowTaskDelivery (objectSize = 48; offsets from transport.go)
	WorkflowTaskObjectSize = 48

	// ActivityTaskDelivery (objectSize = 72; offsets from transport.go)
	ActivityTaskObjectSize = 72

	// CancelRequestDelivery (objectSize = 40)
	FieldCancelNamespace  = 0
	FieldCancelWorkflowID = 8
	FieldCancelRunID      = 16
	FieldCancelReason     = 24
	FieldCancelIdentity   = 32
	CancelReqObjectSize   = 40

	// QueryDelivery (objectSize = 48)
	FieldQueryToken      = 0
	FieldQueryNamespace  = 8
	FieldQueryWorkflowID = 16
	FieldQueryRunID      = 24
	FieldQueryType       = 32
	FieldQueryArgs       = 40
	QueryDelivObjectSize = 48

	// RespondQueryRequest (objectSize = 32)
	FieldRespondQueryToken     = 0
	FieldRespondQueryResult    = 8
	FieldRespondQueryError     = 16
	FieldRespondQueryAuthToken = 24
	RespondQueryObjectSize     = 32

	// StartChildWorkflowRequest (objectSize = 88)
	FieldChildNamespace   = 0
	FieldChildParentID    = 8
	FieldChildParentRunID = 16
	FieldChildWorkflowID  = 24
	FieldChildType        = 32
	FieldChildTaskQueue   = 40
	FieldChildInput       = 48
	FieldChildRetryPolicy = 56
	FieldChildTimeouts    = 64
	FieldChildAuthToken   = 72
	StartChildObjectSize  = 80

	// StartChildWorkflowResponse (objectSize = 32; shares EnvelopeStatus/Error)
	FieldRespChildRunID      = 20
	StartChildRespObjectSize = 32

	// CommandsEnvelope binary ZAP object (objectSize = 16)
	FieldCommandsVersion    = 0 // Uint8 (2 = native binary ZAP)
	FieldCommandsPayload    = 8 // Bytes (binary-encoded command stream)
	CommandsEnvelopeObjSize = 16
	CommandsVersionBinary   = 2
)

// IsFramedZAP reports whether body starts with the ZAP frame magic ("ZAP\x00").
func IsFramedZAP(body []byte) bool {
	return isFramedZAP(body)
}

// IsNativeBinary reports whether msg carries FlagNativeBinary in its ZAP flags.
func IsNativeBinary(msg *zap.Message) bool {
	return msg != nil && (msg.Flags()&FlagNativeBinary) != 0
}

// DecodeEnvelopeAuthToken extracts the binary auth token from an envelope frame
// when FlagEnvelopeAuth is set, returning "" otherwise.
func DecodeEnvelopeAuthToken(msg *zap.Message) string {
	if msg == nil || (msg.Flags()&FlagEnvelopeAuth) == 0 {
		return ""
	}
	root := msg.Root()
	if root.IsNull() {
		return ""
	}
	return string(root.Bytes(EnvelopeAuthToken))
}

// EncodeEnvelopeWithAuth wraps body in the ZAP envelope with an optional
// binary auth token stored at EnvelopeAuthToken (no JSON mutation).
func EncodeEnvelopeWithAuth(opcode uint16, body []byte, authToken string) ([]byte, error) {
	b := zap.NewBuilder(len(body) + len(authToken) + EnvelopeObjectSize + 32)
	obj := b.StartObject(EnvelopeObjectSize)
	obj.SetBytes(EnvelopeBody, body)
	flags := opcode << 8
	if authToken != "" {
		obj.SetBytes(EnvelopeAuthToken, []byte(authToken))
		flags |= FlagEnvelopeAuth
	}
	obj.FinishAsRoot()
	return b.FinishWithFlags(flags), nil
}

// ── Subscribe / Unsubscribe ────────────────────────────────────────────

// SubscribeTasksWire is the binary ZAP wire shape for 0x00A0 / 0x00A1.
type SubscribeTasksWire struct {
	Namespace     string
	TaskQueue     string
	TaskQueueKind int8
	Identity      string
	WorkerBuildID string
	AuthToken     string
	SDKName       string
	SDKVersion    string
}

// EncodeSubscribeTasksRequest encodes a native binary ZAP subscribe frame.
func EncodeSubscribeTasksRequest(opcode uint16, req SubscribeTasksWire) []byte {
	sz := SubscribeReqObjectSize + len(req.Namespace) + len(req.TaskQueue) +
		len(req.Identity) + len(req.WorkerBuildID) + len(req.AuthToken) +
		len(req.SDKName) + len(req.SDKVersion) + 64
	b := zap.NewBuilder(sz)
	obj := b.StartObject(SubscribeReqObjectSize)
	obj.SetBytes(FieldNamespace, []byte(req.Namespace))
	obj.SetBytes(FieldTaskQueueName, []byte(req.TaskQueue))
	obj.SetInt8(FieldTaskQueueKind, req.TaskQueueKind)
	obj.SetBytes(FieldIdentity, []byte(req.Identity))
	obj.SetBytes(FieldWorkerBuildID, []byte(req.WorkerBuildID))
	obj.SetBytes(FieldSubscribeAuthToken, []byte(req.AuthToken))
	obj.SetBytes(FieldSubscribeSDKName, []byte(req.SDKName))
	obj.SetBytes(FieldSubscribeSDKVersion, []byte(req.SDKVersion))
	obj.FinishAsRoot()
	return b.FinishWithFlags((opcode << 8) | FlagNativeBinary)
}

// DecodeSubscribeTasksRequest decodes a native binary ZAP subscribe frame.
func DecodeSubscribeTasksRequest(msg *zap.Message) (SubscribeTasksWire, error) {
	if msg == nil || msg.Root().IsNull() {
		return SubscribeTasksWire{}, errors.New("tasks wire: empty subscribe frame")
	}
	root := msg.Root()
	return SubscribeTasksWire{
		Namespace:     string(root.Bytes(FieldNamespace)),
		TaskQueue:     string(root.Bytes(FieldTaskQueueName)),
		TaskQueueKind: root.Int8(FieldTaskQueueKind),
		Identity:      string(root.Bytes(FieldIdentity)),
		WorkerBuildID: string(root.Bytes(FieldWorkerBuildID)),
		AuthToken:     string(root.Bytes(FieldSubscribeAuthToken)),
		SDKName:       string(root.Bytes(FieldSubscribeSDKName)),
		SDKVersion:    string(root.Bytes(FieldSubscribeSDKVersion)),
	}, nil
}

// EncodeSubscribeTasksResponse builds a native binary ZAP subscribe response.
func EncodeSubscribeTasksResponse(subID string, status uint32, errMsg string) (*zap.Message, error) {
	b := zap.NewBuilder(SubscribeRespObjectSize + len(subID) + len(errMsg) + 32)
	obj := b.StartObject(SubscribeRespObjectSize)
	obj.SetUint32(EnvelopeStatus, status)
	if errMsg != "" {
		obj.SetBytes(EnvelopeError, []byte(errMsg))
	}
	if subID != "" {
		obj.SetBytes(FieldRespSubID, []byte(subID))
	}
	obj.FinishAsRoot()
	return zap.Parse(b.FinishWithFlags(FlagNativeBinary))
}

// DecodeSubscribeTasksResponse decodes a binary or legacy JSON subscribe response.
func DecodeSubscribeTasksResponse(frame []byte) (string, error) {
	msg, err := zap.Parse(frame)
	if err != nil {
		return "", fmt.Errorf("subscribe decode: %w", err)
	}
	root := msg.Root()
	status := root.Uint32(EnvelopeStatus)
	detail := string(root.Bytes(EnvelopeError))
	if status != 0 && status != 200 {
		return "", fmt.Errorf("subscribe: status %d: %s", status, detail)
	}
	if IsNativeBinary(msg) {
		return string(root.Bytes(FieldRespSubID)), nil
	}
	payload := root.Bytes(EnvelopeBody)
	if len(payload) == 0 {
		return "", nil
	}
	var resp struct {
		SubID string `json:"subscription_id"`
	}
	if err := json.Unmarshal(payload, &resp); err != nil {
		return "", fmt.Errorf("subscribe body: %w", err)
	}
	return resp.SubID, nil
}

// EncodeUnsubscribeTasksRequest encodes a native binary ZAP unsubscribe frame.
func EncodeUnsubscribeTasksRequest(subID, authToken string) []byte {
	b := zap.NewBuilder(UnsubReqObjectSize + len(subID) + len(authToken) + 32)
	obj := b.StartObject(UnsubReqObjectSize)
	obj.SetBytes(FieldUnsubID, []byte(subID))
	obj.SetBytes(FieldUnsubAuthToken, []byte(authToken))
	obj.FinishAsRoot()
	return b.FinishWithFlags((OpcodeUnsubscribeTasks << 8) | FlagNativeBinary)
}

// DecodeUnsubscribeTasksRequest decodes a native binary ZAP unsubscribe frame.
func DecodeUnsubscribeTasksRequest(msg *zap.Message) (subID, authToken string, err error) {
	if msg == nil || msg.Root().IsNull() {
		return "", "", errors.New("tasks wire: empty unsubscribe frame")
	}
	root := msg.Root()
	return string(root.Bytes(FieldUnsubID)), string(root.Bytes(FieldUnsubAuthToken)), nil
}

// ── Server → Worker Delivery Codecs ────────────────────────────────────

// EncodeWorkflowTaskDelivery encodes a WorkflowTask as a native binary ZAP
// frame (zero JSON, raw history bytes without string escaping).
func EncodeWorkflowTaskDelivery(t *WorkflowTask) []byte {
	sz := WorkflowTaskObjectSize + len(t.TaskToken) + len(t.WorkflowID) +
		len(t.RunID) + len(t.WorkflowTypeName) + len(t.History) + len(t.NextPageToken) + 64
	b := zap.NewBuilder(sz)
	obj := b.StartObject(WorkflowTaskObjectSize)
	obj.SetBytes(FieldTaskToken, t.TaskToken)
	obj.SetBytes(FieldWorkflowID, []byte(t.WorkflowID))
	obj.SetBytes(FieldRunID, []byte(t.RunID))
	obj.SetBytes(FieldWorkflowTypeName, []byte(t.WorkflowTypeName))
	obj.SetBytes(FieldHistoryBytes, t.History)
	obj.SetBytes(FieldNextPageToken, t.NextPageToken)
	obj.FinishAsRoot()
	return b.FinishWithFlags((OpcodeDeliverWorkflowTask << 8) | FlagNativeBinary)
}

// DecodeWorkflowTaskDelivery decodes a native binary ZAP WorkflowTask frame.
func DecodeWorkflowTaskDelivery(frame []byte) (*WorkflowTask, error) {
	msg, err := zap.Parse(frame)
	if err != nil {
		return nil, err
	}
	root := msg.Root()
	if root.IsNull() {
		return nil, errors.New("tasks wire: null workflow delivery")
	}
	tok := copyBytes(root.Bytes(FieldTaskToken))
	if len(tok) == 0 {
		return nil, errors.New("tasks wire: empty workflow task token")
	}
	return &WorkflowTask{
		TaskToken:        tok,
		WorkflowID:       string(root.Bytes(FieldWorkflowID)),
		RunID:            string(root.Bytes(FieldRunID)),
		WorkflowTypeName: string(root.Bytes(FieldWorkflowTypeName)),
		History:          copyBytes(root.Bytes(FieldHistoryBytes)),
		NextPageToken:    copyBytes(root.Bytes(FieldNextPageToken)),
	}, nil
}

// EncodeActivityTaskDelivery encodes an ActivityTask as a native binary ZAP
// frame (zero JSON, raw input bytes without string escaping).
func EncodeActivityTaskDelivery(t *ActivityTask) []byte {
	sz := ActivityTaskObjectSize + len(t.TaskToken) + len(t.ActivityID) +
		len(t.ActivityTypeName) + len(t.Input) + len(t.WorkflowID) + len(t.RunID) + 64
	b := zap.NewBuilder(sz)
	obj := b.StartObject(ActivityTaskObjectSize)
	obj.SetBytes(FieldTaskToken, t.TaskToken)
	obj.SetBytes(FieldActivityID, []byte(t.ActivityID))
	obj.SetBytes(FieldActivityTypeName, []byte(t.ActivityTypeName))
	obj.SetBytes(FieldInputBytes, t.Input)
	obj.SetInt64(FieldScheduledTimeMs, t.ScheduledTimeMs)
	obj.SetInt64(FieldStartToCloseTimeoutMs, t.StartToCloseTimeoutMs)
	obj.SetInt64(FieldHeartbeatTimeoutMs, t.HeartbeatTimeoutMs)
	obj.SetBytes(FieldActivityWorkflowID, []byte(t.WorkflowID))
	obj.SetBytes(FieldActivityRunID, []byte(t.RunID))
	obj.FinishAsRoot()
	return b.FinishWithFlags((OpcodeDeliverActivityTask << 8) | FlagNativeBinary)
}

// DecodeActivityTaskDelivery decodes a native binary ZAP ActivityTask frame.
func DecodeActivityTaskDelivery(frame []byte) (*ActivityTask, error) {
	msg, err := zap.Parse(frame)
	if err != nil {
		return nil, err
	}
	root := msg.Root()
	if root.IsNull() {
		return nil, errors.New("tasks wire: null activity delivery")
	}
	tok := copyBytes(root.Bytes(FieldTaskToken))
	if len(tok) == 0 {
		return nil, errors.New("tasks wire: empty activity task token")
	}
	return &ActivityTask{
		TaskToken:             tok,
		ActivityID:            string(root.Bytes(FieldActivityID)),
		ActivityTypeName:      string(root.Bytes(FieldActivityTypeName)),
		Input:                 copyBytes(root.Bytes(FieldInputBytes)),
		ScheduledTimeMs:       root.Int64(FieldScheduledTimeMs),
		StartToCloseTimeoutMs: root.Int64(FieldStartToCloseTimeoutMs),
		HeartbeatTimeoutMs:    root.Int64(FieldHeartbeatTimeoutMs),
		WorkflowID:            string(root.Bytes(FieldActivityWorkflowID)),
		RunID:                 string(root.Bytes(FieldActivityRunID)),
	}, nil
}

// CancelRequestDelivery is the wire payload for OpcodeDeliverCancelRequest (0x00B3).
type CancelRequestDelivery struct {
	Namespace  string
	WorkflowID string
	RunID      string
	Reason     string
	Identity   string
}

// EncodeCancelRequestDelivery encodes a cancel request push as native binary ZAP.
func EncodeCancelRequestDelivery(opcode uint16, c CancelRequestDelivery) []byte {
	sz := CancelReqObjectSize + len(c.Namespace) + len(c.WorkflowID) +
		len(c.RunID) + len(c.Reason) + len(c.Identity) + 64
	b := zap.NewBuilder(sz)
	obj := b.StartObject(CancelReqObjectSize)
	obj.SetBytes(FieldCancelNamespace, []byte(c.Namespace))
	obj.SetBytes(FieldCancelWorkflowID, []byte(c.WorkflowID))
	obj.SetBytes(FieldCancelRunID, []byte(c.RunID))
	obj.SetBytes(FieldCancelReason, []byte(c.Reason))
	obj.SetBytes(FieldCancelIdentity, []byte(c.Identity))
	obj.FinishAsRoot()
	return b.FinishWithFlags((opcode << 8) | FlagNativeBinary)
}

// DecodeCancelRequestDelivery decodes a native binary ZAP cancel request push.
func DecodeCancelRequestDelivery(frame []byte) (CancelRequestDelivery, error) {
	msg, err := zap.Parse(frame)
	if err != nil {
		return CancelRequestDelivery{}, err
	}
	root := msg.Root()
	if root.IsNull() {
		return CancelRequestDelivery{}, errors.New("tasks wire: null cancel delivery")
	}
	return CancelRequestDelivery{
		Namespace:  string(root.Bytes(FieldCancelNamespace)),
		WorkflowID: string(root.Bytes(FieldCancelWorkflowID)),
		RunID:      string(root.Bytes(FieldCancelRunID)),
		Reason:     string(root.Bytes(FieldCancelReason)),
		Identity:   string(root.Bytes(FieldCancelIdentity)),
	}, nil
}

// QueryDelivery is the wire payload for OpcodeDeliverQuery (0x00B4).
type QueryDelivery struct {
	Token      string
	Namespace  string
	WorkflowID string
	RunID      string
	QueryType  string
	Args       []byte
}

// EncodeQueryDelivery encodes a query push as native binary ZAP (raw Args bytes).
func EncodeQueryDelivery(opcode uint16, q QueryDelivery) []byte {
	sz := QueryDelivObjectSize + len(q.Token) + len(q.Namespace) +
		len(q.WorkflowID) + len(q.RunID) + len(q.QueryType) + len(q.Args) + 64
	b := zap.NewBuilder(sz)
	obj := b.StartObject(QueryDelivObjectSize)
	obj.SetBytes(FieldQueryToken, []byte(q.Token))
	obj.SetBytes(FieldQueryNamespace, []byte(q.Namespace))
	obj.SetBytes(FieldQueryWorkflowID, []byte(q.WorkflowID))
	obj.SetBytes(FieldQueryRunID, []byte(q.RunID))
	obj.SetBytes(FieldQueryType, []byte(q.QueryType))
	obj.SetBytes(FieldQueryArgs, q.Args)
	obj.FinishAsRoot()
	return b.FinishWithFlags((opcode << 8) | FlagNativeBinary)
}

// DecodeQueryDelivery decodes a native binary ZAP query push.
func DecodeQueryDelivery(frame []byte) (QueryDelivery, error) {
	msg, err := zap.Parse(frame)
	if err != nil {
		return QueryDelivery{}, err
	}
	root := msg.Root()
	if root.IsNull() {
		return QueryDelivery{}, errors.New("tasks wire: null query delivery")
	}
	return QueryDelivery{
		Token:      string(root.Bytes(FieldQueryToken)),
		Namespace:  string(root.Bytes(FieldQueryNamespace)),
		WorkflowID: string(root.Bytes(FieldQueryWorkflowID)),
		RunID:      string(root.Bytes(FieldQueryRunID)),
		QueryType:  string(root.Bytes(FieldQueryType)),
		Args:       copyBytes(root.Bytes(FieldQueryArgs)),
	}, nil
}

// RespondQueryWire is the binary ZAP wire shape for OpcodeRespondQuery (0x00C4).
type RespondQueryWire struct {
	Token     string
	Result    []byte
	Error     string
	AuthToken string
}

// EncodeRespondQueryRequest encodes a worker query response as native binary ZAP.
func EncodeRespondQueryRequest(opcode uint16, r RespondQueryWire) []byte {
	sz := RespondQueryObjectSize + len(r.Token) + len(r.Result) + len(r.Error) + len(r.AuthToken) + 64
	b := zap.NewBuilder(sz)
	obj := b.StartObject(RespondQueryObjectSize)
	obj.SetBytes(FieldRespondQueryToken, []byte(r.Token))
	obj.SetBytes(FieldRespondQueryResult, r.Result)
	obj.SetBytes(FieldRespondQueryError, []byte(r.Error))
	obj.SetBytes(FieldRespondQueryAuthToken, []byte(r.AuthToken))
	obj.FinishAsRoot()
	return b.FinishWithFlags((opcode << 8) | FlagNativeBinary)
}

// DecodeRespondQueryRequest decodes a native binary ZAP worker query response.
func DecodeRespondQueryRequest(msg *zap.Message) (RespondQueryWire, error) {
	if msg == nil || msg.Root().IsNull() {
		return RespondQueryWire{}, errors.New("tasks wire: empty respond-query frame")
	}
	root := msg.Root()
	return RespondQueryWire{
		Token:     string(root.Bytes(FieldRespondQueryToken)),
		Result:    copyBytes(root.Bytes(FieldRespondQueryResult)),
		Error:     string(root.Bytes(FieldRespondQueryError)),
		AuthToken: string(root.Bytes(FieldRespondQueryAuthToken)),
	}, nil
}

// ── StartChildWorkflow (0x006D) ────────────────────────────────────────

// EncodeStartChildWorkflowRequest encodes StartChildWorkflowRequest as native binary ZAP.
func EncodeStartChildWorkflowRequest(req StartChildWorkflowRequest, authToken string) ([]byte, error) {
	var inputBytes []byte
	if len(req.Input) > 0 {
		var err error
		if inputBytes, err = json.Marshal(req.Input); err != nil {
			return nil, fmt.Errorf("start child: marshal input: %w", err)
		}
	}
	var rpBytes []byte
	if req.RetryPolicy != nil {
		rpBytes = appendRetryPolicyBinary(nil, req.RetryPolicy)
	}
	var toBytes [24]byte
	binary.LittleEndian.PutUint64(toBytes[0:8], uint64(req.TimeoutsMs.WorkflowExecutionMs))
	binary.LittleEndian.PutUint64(toBytes[8:16], uint64(req.TimeoutsMs.WorkflowRunMs))
	binary.LittleEndian.PutUint64(toBytes[16:24], uint64(req.TimeoutsMs.WorkflowTaskMs))

	sz := StartChildObjectSize + len(req.Namespace) + len(req.ParentID) + len(req.ParentRunID) +
		len(req.WorkflowID) + len(req.WorkflowType) + len(req.TaskQueue) +
		len(inputBytes) + len(rpBytes) + len(toBytes) + len(authToken) + 64
	b := zap.NewBuilder(sz)
	obj := b.StartObject(StartChildObjectSize)
	obj.SetBytes(FieldChildNamespace, []byte(req.Namespace))
	obj.SetBytes(FieldChildParentID, []byte(req.ParentID))
	obj.SetBytes(FieldChildParentRunID, []byte(req.ParentRunID))
	obj.SetBytes(FieldChildWorkflowID, []byte(req.WorkflowID))
	obj.SetBytes(FieldChildType, []byte(req.WorkflowType))
	obj.SetBytes(FieldChildTaskQueue, []byte(req.TaskQueue))
	obj.SetBytes(FieldChildInput, inputBytes)
	obj.SetBytes(FieldChildRetryPolicy, rpBytes)
	obj.SetBytes(FieldChildTimeouts, toBytes[:])
	obj.SetBytes(FieldChildAuthToken, []byte(authToken))
	obj.FinishAsRoot()
	return b.FinishWithFlags((OpcodeStartChildWorkflow << 8) | FlagNativeBinary), nil
}

// DecodeStartChildWorkflowResponse decodes a binary or legacy JSON StartChildWorkflow response.
func DecodeStartChildWorkflowResponse(frame []byte) (*StartChildWorkflowResponse, error) {
	msg, err := zap.Parse(frame)
	if err != nil {
		return nil, fmt.Errorf("start child decode: %w", err)
	}
	root := msg.Root()
	status := root.Uint32(EnvelopeStatus)
	detail := string(root.Bytes(EnvelopeError))
	if status != 0 && status != 200 {
		return nil, fmt.Errorf("start child: status %d: %s", status, detail)
	}
	if IsNativeBinary(msg) {
		return &StartChildWorkflowResponse{RunID: string(root.Bytes(FieldRespChildRunID))}, nil
	}
	payload := root.Bytes(EnvelopeBody)
	var resp struct {
		RunID string `json:"run_id"`
	}
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &resp); err != nil {
			return nil, fmt.Errorf("start child body: %w", err)
		}
	}
	return &StartChildWorkflowResponse{RunID: resp.RunID}, nil
}

// AttachBinaryAuthToken injects authToken into a pre-framed native binary ZAP
// request (Subscribe / Unsubscribe / RespondQuery / StartChildWorkflow) without
// touching JSON. Non-auth binary frames (e.g. task_token-gated Respond*) are
// returned unchanged.
func AttachBinaryAuthToken(opcode uint16, frame []byte, authToken string) ([]byte, error) {
	if authToken == "" || !isFramedZAP(frame) {
		return frame, nil
	}
	msg, err := zap.Parse(frame)
	if err != nil || !IsNativeBinary(msg) {
		return frame, nil
	}
	switch opcode {
	case OpcodeSubscribeWorkflowTasks, OpcodeSubscribeActivityTasks:
		req, err := DecodeSubscribeTasksRequest(msg)
		if err != nil {
			return nil, err
		}
		req.AuthToken = authToken
		return EncodeSubscribeTasksRequest(opcode, req), nil
	case OpcodeUnsubscribeTasks:
		subID, _, err := DecodeUnsubscribeTasksRequest(msg)
		if err != nil {
			return nil, err
		}
		return EncodeUnsubscribeTasksRequest(subID, authToken), nil
	case OpcodeStartChildWorkflow:
		root := msg.Root()
		if root.IsNull() {
			return frame, nil
		}
		// Re-encode preserving all fields with authToken populated.
		ns := root.Bytes(FieldChildNamespace)
		pid := root.Bytes(FieldChildParentID)
		prid := root.Bytes(FieldChildParentRunID)
		wfid := root.Bytes(FieldChildWorkflowID)
		wft := root.Bytes(FieldChildType)
		tq := root.Bytes(FieldChildTaskQueue)
		in := root.Bytes(FieldChildInput)
		rp := root.Bytes(FieldChildRetryPolicy)
		to := root.Bytes(FieldChildTimeouts)
		sz := StartChildObjectSize + len(ns) + len(pid) + len(prid) + len(wfid) +
			len(wft) + len(tq) + len(in) + len(rp) + len(to) + len(authToken) + 64
		b := zap.NewBuilder(sz)
		obj := b.StartObject(StartChildObjectSize)
		obj.SetBytes(FieldChildNamespace, ns)
		obj.SetBytes(FieldChildParentID, pid)
		obj.SetBytes(FieldChildParentRunID, prid)
		obj.SetBytes(FieldChildWorkflowID, wfid)
		obj.SetBytes(FieldChildType, wft)
		obj.SetBytes(FieldChildTaskQueue, tq)
		obj.SetBytes(FieldChildInput, in)
		obj.SetBytes(FieldChildRetryPolicy, rp)
		obj.SetBytes(FieldChildTimeouts, to)
		obj.SetBytes(FieldChildAuthToken, []byte(authToken))
		obj.FinishAsRoot()
		return b.FinishWithFlags((opcode << 8) | FlagNativeBinary), nil
	default:
		// Binary worker respond/heartbeat frames are HMAC task_token-gated.
		return frame, nil
	}
}

// ── Workflow CommandsEnvelope Binary ZAP Codec ─────────────────────────

// WorkflowCommand mirrors schema/tasks.zap `Command` for native binary ZAP
// serialization inside RespondWorkflowTaskCompletedRequest.Commands.
type WorkflowCommand struct {
	Kind            int8
	Result          []byte
	Failure         []byte
	Seq             int
	ActivityType    string
	WorkflowType    string
	ChildWorkflowID string
	Input           []byte
	TaskQueue       string
	SearchAttrs     map[string]any
	StartToCloseMs  int64
	HeartbeatMs     int64
	RetryPolicy     *RetryPolicyJSON
}

// EncodeCommandsBinary encodes a workflow command batch into a native binary
// ZAP frame (version 2) — zero JSON, zero base64 for Result/Failure/Input.
func EncodeCommandsBinary(cmds []WorkflowCommand) []byte {
	payload := make([]byte, 0, 64+len(cmds)*64)
	payload = binary.LittleEndian.AppendUint32(payload, uint32(len(cmds)))
	for _, c := range cmds {
		payload = append(payload, byte(c.Kind))
		payload = binary.LittleEndian.AppendUint32(payload, uint32(int32(c.Seq)))
		payload = binary.LittleEndian.AppendUint64(payload, uint64(c.StartToCloseMs))
		payload = binary.LittleEndian.AppendUint64(payload, uint64(c.HeartbeatMs))
		payload = appendBytesU32(payload, c.Result)
		payload = appendBytesU32(payload, c.Failure)
		payload = appendStringU32(payload, c.ActivityType)
		payload = appendStringU32(payload, c.WorkflowType)
		payload = appendStringU32(payload, c.ChildWorkflowID)
		payload = appendBytesU32(payload, c.Input)
		payload = appendStringU32(payload, c.TaskQueue)
		if len(c.SearchAttrs) > 0 {
			sa, _ := json.Marshal(c.SearchAttrs)
			payload = appendBytesU32(payload, sa)
		} else {
			payload = appendBytesU32(payload, nil)
		}
		if c.RetryPolicy != nil {
			payload = append(payload, 1)
			payload = appendRetryPolicyBinary(payload, c.RetryPolicy)
		} else {
			payload = append(payload, 0)
		}
	}

	b := zap.NewBuilder(CommandsEnvelopeObjSize + len(payload) + 32)
	obj := b.StartObject(CommandsEnvelopeObjSize)
	obj.SetUint8(FieldCommandsVersion, CommandsVersionBinary)
	obj.SetBytes(FieldCommandsPayload, payload)
	obj.FinishAsRoot()
	return b.FinishWithFlags(FlagNativeBinary)
}

// DecodeCommandsBinary decodes a native binary ZAP CommandsEnvelope frame.
func DecodeCommandsBinary(data []byte) ([]WorkflowCommand, error) {
	msg, err := zap.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("commands binary parse: %w", err)
	}
	root := msg.Root()
	if root.IsNull() {
		return nil, errors.New("commands binary: null root")
	}
	if ver := root.Uint8(FieldCommandsVersion); ver != CommandsVersionBinary {
		return nil, fmt.Errorf("commands binary: unsupported version %d", ver)
	}
	buf := root.Bytes(FieldCommandsPayload)
	if len(buf) < 4 {
		return nil, errors.New("commands binary: truncated count")
	}
	count := int(binary.LittleEndian.Uint32(buf[:4]))
	buf = buf[4:]
	cmds := make([]WorkflowCommand, 0, count)
	for i := 0; i < count; i++ {
		if len(buf) < 1+4+8+8 {
			return nil, fmt.Errorf("commands binary: truncated header at command %d", i)
		}
		var c WorkflowCommand
		c.Kind = int8(buf[0])
		c.Seq = int(int32(binary.LittleEndian.Uint32(buf[1:5])))
		c.StartToCloseMs = int64(binary.LittleEndian.Uint64(buf[5:13]))
		c.HeartbeatMs = int64(binary.LittleEndian.Uint64(buf[13:21]))
		buf = buf[21:]

		var saBytes []byte
		if c.Result, buf, err = readBytesU32(buf); err != nil {
			return nil, err
		}
		if c.Failure, buf, err = readBytesU32(buf); err != nil {
			return nil, err
		}
		if c.ActivityType, buf, err = readStringU32(buf); err != nil {
			return nil, err
		}
		if c.WorkflowType, buf, err = readStringU32(buf); err != nil {
			return nil, err
		}
		if c.ChildWorkflowID, buf, err = readStringU32(buf); err != nil {
			return nil, err
		}
		if c.Input, buf, err = readBytesU32(buf); err != nil {
			return nil, err
		}
		if c.TaskQueue, buf, err = readStringU32(buf); err != nil {
			return nil, err
		}
		if saBytes, buf, err = readBytesU32(buf); err != nil {
			return nil, err
		}
		if len(saBytes) > 0 {
			_ = json.Unmarshal(saBytes, &c.SearchAttrs)
		}
		if len(buf) < 1 {
			return nil, errors.New("commands binary: truncated retry policy flag")
		}
		hasRP := buf[0]
		buf = buf[1:]
		if hasRP != 0 {
			var rp *RetryPolicyJSON
			rp, buf, err = readRetryPolicyBinary(buf)
			if err != nil {
				return nil, err
			}
			c.RetryPolicy = rp
		}
		cmds = append(cmds, c)
	}
	return cmds, nil
}

func appendBytesU32(dst, b []byte) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(b)))
	return append(dst, b...)
}

func appendStringU32(dst []byte, s string) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func readBytesU32(buf []byte) ([]byte, []byte, error) {
	if len(buf) < 4 {
		return nil, nil, errors.New("tasks binary: truncated length")
	}
	n := int(binary.LittleEndian.Uint32(buf[:4]))
	buf = buf[4:]
	if len(buf) < n {
		return nil, nil, errors.New("tasks binary: truncated payload")
	}
	if n == 0 {
		return nil, buf, nil
	}
	out := make([]byte, n)
	copy(out, buf[:n])
	return out, buf[n:], nil
}

func readStringU32(buf []byte) (string, []byte, error) {
	b, rest, err := readBytesU32(buf)
	if err != nil {
		return "", nil, err
	}
	return string(b), rest, nil
}

func appendRetryPolicyBinary(dst []byte, rp *RetryPolicyJSON) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, uint64(rp.InitialIntervalMs))
	dst = binary.LittleEndian.AppendUint64(dst, math.Float64bits(rp.BackoffCoefficient))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(rp.MaximumIntervalMs))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(rp.MaximumAttempts))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(rp.NonRetryableErrorTypes)))
	for _, s := range rp.NonRetryableErrorTypes {
		dst = appendStringU32(dst, s)
	}
	return dst
}

func readRetryPolicyBinary(buf []byte) (*RetryPolicyJSON, []byte, error) {
	if len(buf) < 8+8+8+4+4 {
		return nil, nil, errors.New("tasks binary: truncated retry policy")
	}
	rp := &RetryPolicyJSON{
		InitialIntervalMs:  int64(binary.LittleEndian.Uint64(buf[0:8])),
		BackoffCoefficient: math.Float64frombits(binary.LittleEndian.Uint64(buf[8:16])),
		MaximumIntervalMs:  int64(binary.LittleEndian.Uint64(buf[16:24])),
		MaximumAttempts:    int32(binary.LittleEndian.Uint32(buf[24:28])),
	}
	n := int(binary.LittleEndian.Uint32(buf[28:32]))
	buf = buf[32:]
	if n > 0 {
		rp.NonRetryableErrorTypes = make([]string, 0, n)
		for i := 0; i < n; i++ {
			var s string
			var err error
			s, buf, err = readStringU32(buf)
			if err != nil {
				return nil, nil, err
			}
			rp.NonRetryableErrorTypes = append(rp.NonRetryableErrorTypes, s)
		}
	}
	return rp, buf, nil
}
