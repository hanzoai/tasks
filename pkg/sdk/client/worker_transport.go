// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sync"

	"lux.network/zap"
)

// NewWorkerTransport returns a typed wrapper over the generic Transport
// that issues the worker subscribe / respond RPCs and routes server-pushed
// task deliveries to user-installed callbacks.
//
// The wire layout for Subscribe / Respond / Heartbeat / Schedule follows
// the constants declared in transport.go. Server-push deliveries
// (OpcodeDeliverWorkflowTask / ActivityTask / ActivityResult) carry
// JSON bodies matching the workflowTaskDeliveryJSON /
// activityTaskDeliveryJSON / activityResultDeliveryJSON shapes in
// pkg/tasks/dispatch.go — those are authoritative.
func NewWorkerTransport(t Transport) WorkerTransport {
	return &workerTransport{t: t}
}

// workerTransport is the default WorkerTransport implementation. It
// wraps a generic Transport, encodes worker calls, and demultiplexes
// server-pushed deliveries into per-kind callbacks.
type workerTransport struct {
	t Transport

	mu        sync.RWMutex
	onWFTask  func(*WorkflowTask)
	onActTask func(*ActivityTask)

	// installed tracks which delivery opcodes already have a Transport
	// Handle registered. We register lazily on the first On* call so a
	// Transport that does not need pushes (a Client doing user-facing
	// RPCs only) never installs handlers.
	installed map[uint16]bool
}

// Close releases the underlying transport.
func (w *workerTransport) Close() error {
	if w.t == nil {
		return nil
	}
	return w.t.Close()
}

// ── subscriptions ──────────────────────────────────────────────────────

// SubscribeWorkflowTasks registers this worker for workflow-task pushes
// using a native binary ZAP frame (zero JSON).
// The server returns a sub-id used to Unsubscribe on Stop.
func (w *workerTransport) SubscribeWorkflowTasks(ctx context.Context, req PollWorkflowTaskRequest) (string, error) {
	body := EncodeSubscribeTasksRequest(OpcodeSubscribeWorkflowTasks, SubscribeTasksWire{
		Namespace:     req.Namespace,
		TaskQueue:     req.TaskQueueName,
		TaskQueueKind: req.TaskQueueKind,
		Identity:      req.Identity,
		WorkerBuildID: req.WorkerBuildID,
	})
	respFrame, err := w.t.Call(ctx, OpcodeSubscribeWorkflowTasks, body)
	if err != nil {
		return "", fmt.Errorf("subscribe workflow tasks: %w", err)
	}
	return DecodeSubscribeTasksResponse(respFrame)
}

// SubscribeActivityTasks registers this worker for activity-task pushes
// using a native binary ZAP frame (zero JSON).
func (w *workerTransport) SubscribeActivityTasks(ctx context.Context, req PollActivityTaskRequest) (string, error) {
	body := EncodeSubscribeTasksRequest(OpcodeSubscribeActivityTasks, SubscribeTasksWire{
		Namespace:     req.Namespace,
		TaskQueue:     req.TaskQueueName,
		TaskQueueKind: req.TaskQueueKind,
		Identity:      req.Identity,
	})
	respFrame, err := w.t.Call(ctx, OpcodeSubscribeActivityTasks, body)
	if err != nil {
		return "", fmt.Errorf("subscribe activity tasks: %w", err)
	}
	return DecodeSubscribeTasksResponse(respFrame)
}

// Unsubscribe tears down a subscription using a native binary ZAP frame.
// Idempotent on the server side — an unknown sub-id is treated as already gone.
func (w *workerTransport) Unsubscribe(ctx context.Context, subID string) error {
	body := EncodeUnsubscribeTasksRequest(subID, "")
	if _, err := w.t.Call(ctx, OpcodeUnsubscribeTasks, body); err != nil {
		return fmt.Errorf("unsubscribe: %w", err)
	}
	return nil
}

// ── server-pushed delivery handlers ────────────────────────────────────

// OnWorkflowTask installs fn as the workflow-task delivery callback and
// (lazily) registers a Transport.Handle for OpcodeDeliverWorkflowTask.
func (w *workerTransport) OnWorkflowTask(fn func(*WorkflowTask)) {
	w.mu.Lock()
	w.onWFTask = fn
	already := w.installed[OpcodeDeliverWorkflowTask]
	if w.installed == nil {
		w.installed = make(map[uint16]bool)
	}
	w.installed[OpcodeDeliverWorkflowTask] = true
	w.mu.Unlock()
	if already || w.t == nil {
		return
	}
	w.t.Handle(OpcodeDeliverWorkflowTask, func(_ string, body []byte) {
		task := decodeWorkflowDelivery(body)
		if task == nil {
			return
		}
		w.mu.RLock()
		cb := w.onWFTask
		w.mu.RUnlock()
		if cb != nil {
			cb(task)
		}
	})
}

// OnActivityTask installs fn as the activity-task delivery callback.
func (w *workerTransport) OnActivityTask(fn func(*ActivityTask)) {
	w.mu.Lock()
	w.onActTask = fn
	already := w.installed[OpcodeDeliverActivityTask]
	if w.installed == nil {
		w.installed = make(map[uint16]bool)
	}
	w.installed[OpcodeDeliverActivityTask] = true
	w.mu.Unlock()
	if already || w.t == nil {
		return
	}
	w.t.Handle(OpcodeDeliverActivityTask, func(_ string, body []byte) {
		task := decodeActivityDelivery(body)
		if task == nil {
			return
		}
		w.mu.RLock()
		cb := w.onActTask
		w.mu.RUnlock()
		if cb != nil {
			cb(task)
		}
	})
}

// decodeWorkflowDelivery decodes a native binary ZAP WorkflowTask delivery
// (preferred, zero JSON) or falls back to legacy v1 JSON delivery bytes.
func decodeWorkflowDelivery(body []byte) *WorkflowTask {
	if isFramedZAP(body) {
		task, err := DecodeWorkflowTaskDelivery(body)
		if err != nil {
			return nil
		}
		return task
	}
	var msg struct {
		TaskToken        string `json:"task_token"`
		WorkflowID       string `json:"workflow_id"`
		RunID            string `json:"run_id"`
		WorkflowTypeName string `json:"workflow_type_name"`
		History          string `json:"history,omitempty"`
	}
	if err := json.Unmarshal(body, &msg); err != nil || msg.TaskToken == "" {
		return nil
	}
	return &WorkflowTask{
		TaskToken:        []byte(msg.TaskToken),
		WorkflowID:       msg.WorkflowID,
		RunID:            msg.RunID,
		WorkflowTypeName: msg.WorkflowTypeName,
		History:          []byte(msg.History),
	}
}

// decodeActivityDelivery decodes a native binary ZAP ActivityTask delivery
// (preferred, zero JSON) or falls back to legacy v1 JSON delivery bytes.
func decodeActivityDelivery(body []byte) *ActivityTask {
	if isFramedZAP(body) {
		task, err := DecodeActivityTaskDelivery(body)
		if err != nil {
			return nil
		}
		return task
	}
	var msg struct {
		TaskToken             string `json:"task_token"`
		WorkflowID            string `json:"workflow_id"`
		RunID                 string `json:"run_id"`
		ActivityID            string `json:"activity_id"`
		ActivityTypeName      string `json:"activity_type_name"`
		Input                 string `json:"input,omitempty"`
		ScheduledTimeMs       int64  `json:"scheduled_time_ms"`
		StartToCloseTimeoutMs int64  `json:"start_to_close_timeout_ms,omitempty"`
		HeartbeatTimeoutMs    int64  `json:"heartbeat_timeout_ms,omitempty"`
	}
	if err := json.Unmarshal(body, &msg); err != nil || msg.TaskToken == "" {
		return nil
	}
	return &ActivityTask{
		TaskToken:             []byte(msg.TaskToken),
		WorkflowID:            msg.WorkflowID,
		RunID:                 msg.RunID,
		ActivityID:            msg.ActivityID,
		ActivityTypeName:      msg.ActivityTypeName,
		Input:                 []byte(msg.Input),
		ScheduledTimeMs:       msg.ScheduledTimeMs,
		StartToCloseTimeoutMs: msg.StartToCloseTimeoutMs,
		HeartbeatTimeoutMs:    msg.HeartbeatTimeoutMs,
	}
}

// ── responses ──────────────────────────────────────────────────────────

// RespondWorkflowTaskCompleted uploads the commands list for a finished
// workflow task.
func (w *workerTransport) RespondWorkflowTaskCompleted(ctx context.Context, req RespondWorkflowTaskCompletedRequest) error {
	body := encodeRespondWorkflowCompleted(req)
	_, err := w.t.Call(ctx, OpcodeRespondWorkflowTaskCompleted, body)
	if err != nil {
		return fmt.Errorf("worker respond workflow completed: %w", err)
	}
	return nil
}

// RespondActivityTaskCompleted uploads the activity result.
func (w *workerTransport) RespondActivityTaskCompleted(ctx context.Context, req RespondActivityTaskCompletedRequest) error {
	body := encodeRespondActivityCompleted(req)
	_, err := w.t.Call(ctx, OpcodeRespondActivityTaskCompleted, body)
	if err != nil {
		return fmt.Errorf("worker respond activity completed: %w", err)
	}
	return nil
}

// RespondActivityTaskFailed uploads the activity failure.
func (w *workerTransport) RespondActivityTaskFailed(ctx context.Context, req RespondActivityTaskFailedRequest) error {
	body := encodeRespondActivityFailed(req)
	_, err := w.t.Call(ctx, OpcodeRespondActivityTaskFailed, body)
	if err != nil {
		return fmt.Errorf("worker respond activity failed: %w", err)
	}
	return nil
}

// RecordActivityTaskHeartbeat signals liveness and returns the
// server's cancel-requested flag.
func (w *workerTransport) RecordActivityTaskHeartbeat(ctx context.Context, req RecordActivityTaskHeartbeatRequest) (bool, error) {
	body := encodeHeartbeatReq(req)
	respBytes, err := w.t.Call(ctx, OpcodeRecordActivityTaskHeartbeat, body)
	if err != nil {
		return false, fmt.Errorf("worker heartbeat: %w", err)
	}
	return decodeHeartbeatResp(respBytes), nil
}

// StartChildWorkflow issues opcode 0x006D as a native binary ZAP frame.
func (w *workerTransport) StartChildWorkflow(ctx context.Context, req StartChildWorkflowRequest) (*StartChildWorkflowResponse, error) {
	body, err := EncodeStartChildWorkflowRequest(req, "")
	if err != nil {
		return nil, err
	}
	respFrame, err := w.t.Call(ctx, OpcodeStartChildWorkflow, body)
	if err != nil {
		return nil, fmt.Errorf("start child: %w", err)
	}
	return DecodeStartChildWorkflowResponse(respFrame)
}

// encodeRespondWorkflowCompleted serialises the commands blob.
func encodeRespondWorkflowCompleted(req RespondWorkflowTaskCompletedRequest) []byte {
	b := zap.NewBuilder(zap.HeaderSize + 32 + len(req.TaskToken) + len(req.Commands) + 16)
	obj := b.StartObject(32)
	obj.SetBytes(FieldTaskToken, req.TaskToken)
	obj.SetBytes(FieldCommandsBytes, req.Commands)
	obj.FinishAsRoot()
	return b.Finish()
}

// encodeRespondActivityCompleted serialises an activity success.
func encodeRespondActivityCompleted(req RespondActivityTaskCompletedRequest) []byte {
	b := zap.NewBuilder(zap.HeaderSize + 32 + len(req.TaskToken) + len(req.Result) + 16)
	obj := b.StartObject(32)
	obj.SetBytes(FieldTaskToken, req.TaskToken)
	obj.SetBytes(FieldResultBytes, req.Result)
	obj.FinishAsRoot()
	return b.Finish()
}

// encodeRespondActivityFailed serialises an activity failure.
func encodeRespondActivityFailed(req RespondActivityTaskFailedRequest) []byte {
	b := zap.NewBuilder(zap.HeaderSize + 32 + len(req.TaskToken) + len(req.Failure) + 16)
	obj := b.StartObject(32)
	obj.SetBytes(FieldTaskToken, req.TaskToken)
	obj.SetBytes(FieldFailureBytes, req.Failure)
	obj.FinishAsRoot()
	return b.Finish()
}

// encodeHeartbeatReq serialises a heartbeat request.
func encodeHeartbeatReq(req RecordActivityTaskHeartbeatRequest) []byte {
	b := zap.NewBuilder(zap.HeaderSize + 32 + len(req.TaskToken) + len(req.Details) + 16)
	obj := b.StartObject(32)
	obj.SetBytes(FieldTaskToken, req.TaskToken)
	obj.SetBytes(FieldDetailsBytes, req.Details)
	obj.FinishAsRoot()
	return b.Finish()
}

// decodeHeartbeatResp reads the cancelRequested flag from the
// heartbeat response.
func decodeHeartbeatResp(frame []byte) bool {
	msg, err := zap.Parse(frame)
	if err != nil {
		return false
	}
	root := msg.Root()
	return root.Bool(FieldRespCancelRequested)
}

// copyBytes returns an independent copy of b so the returned slice
// does not alias the transport's receive buffer.
func copyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// statusFromFrame extracts the uint32 status field from a response
// frame using binary.LittleEndian. Exposed for tests that need to
// assert on the raw status without parsing the whole envelope.
func statusFromFrame(frame []byte) uint32 {
	if len(frame) < zap.HeaderSize+4 {
		return 0
	}
	return binary.LittleEndian.Uint32(frame[zap.HeaderSize:])
}
