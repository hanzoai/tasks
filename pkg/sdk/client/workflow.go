package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"time"

	"hanzo.ai/tasks/pkg/sdk/converter"
)

// WorkflowRun is the handle returned by ExecuteWorkflow /
// SignalWithStartWorkflow / GetWorkflow. Get blocks until the workflow
// terminates and decodes the result into `valuePtr`.
type WorkflowRun interface {
	// Get blocks until the workflow terminates and decodes the
	// result into valuePtr. When the workflow continues-as-new the
	// default behaviour follows the chain to the final run.
	Get(ctx context.Context, valuePtr any) error

	// GetWithOptions is the option-parameterised form of Get. When
	// opts.DisableFollowingRuns is true, Get stops at the current
	// run rather than following a continue-as-new chain to the final
	// run.
	GetWithOptions(ctx context.Context, valuePtr any, opts WorkflowRunGetOptions) error

	GetID() string
	GetRunID() string
}

// WorkflowRunGetOptions tunes WorkflowRun.GetWithOptions. Mirrors the
// upstream shape so caller code compiles unchanged after the import
// swap.
type WorkflowRunGetOptions struct {
	// DisableFollowingRuns, when true, prevents Get from walking
	// the continue-as-new chain. It returns when the current run
	// terminates even if a successor run was started.
	DisableFollowingRuns bool
}

// WorkflowExecutionInfo mirrors schema/tasks.zap WorkflowExecutionInfo
// Exported so callers of DescribeWorkflow / ListWorkflows can inspect the
// result without pulling upstream types.
type WorkflowExecutionInfo struct {
	WorkflowID    string
	RunID         string
	WorkflowType  string
	StartTime     time.Time
	CloseTime     time.Time
	Status        WorkflowStatus
	HistoryLength int64
	TaskQueue     string
	Memo          map[string]any
}

// WorkflowStatus mirrors the `status` Int8 in schema/tasks.zap.
type WorkflowStatus int8

const (
	WorkflowStatusUnspecified    WorkflowStatus = 0
	WorkflowStatusRunning        WorkflowStatus = 1
	WorkflowStatusCompleted      WorkflowStatus = 2
	WorkflowStatusFailed         WorkflowStatus = 3
	WorkflowStatusCanceled       WorkflowStatus = 4
	WorkflowStatusTerminated     WorkflowStatus = 5
	WorkflowStatusContinuedAsNew WorkflowStatus = 6
	WorkflowStatusTimedOut       WorkflowStatus = 7
)

// ListWorkflowsResponse is returned by ListWorkflows.
type ListWorkflowsResponse struct {
	Executions    []WorkflowExecutionInfo
	NextPageToken []byte
}

// userData encodes a caller's value; no value is no bytes.
func userData(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("hanzo/tasks/client: encode argument: %w", err)
	}
	return b, nil
}

// startRequest builds the body shared by start and signal-with-start. The
// server has no retry policy, timeouts or cron for a start, so opts' are not
// sent.
func (c *clientImpl) startRequest(opts StartWorkflowOptions, workflow any, args []any) (*StartWorkflowRequest, error) {
	if opts.TaskQueue == "" {
		return nil, errors.New("hanzo/tasks/client: StartWorkflowOptions.TaskQueue is required")
	}
	wfType, err := workflowTypeName(workflow)
	if err != nil {
		return nil, err
	}
	req := &StartWorkflowRequest{
		Namespace:    c.namespace,
		WorkflowID:   opts.ID,
		WorkflowType: wfType,
		TaskQueue:    opts.TaskQueue,
	}
	if len(args) > 0 {
		if req.Input, err = userData(args); err != nil {
			return nil, err
		}
	}
	if len(opts.Memo) > 0 {
		if req.Memo, err = userData(opts.Memo); err != nil {
			return nil, err
		}
	}
	return req, nil
}

// ExecuteWorkflow implements Client.
func (c *clientImpl) ExecuteWorkflow(
	ctx context.Context,
	opts StartWorkflowOptions,
	workflow any,
	args ...any,
) (WorkflowRun, error) {
	req, err := c.startRequest(opts, workflow, args)
	if err != nil {
		return nil, err
	}

	var resp WorkflowResponse
	if err := c.roundTrip(ctx, opStartWorkflow, req, &resp); err != nil {
		return nil, err
	}
	id := opts.ID
	if id == "" {
		// Server generated the ID; we have no way to learn it from the
		// current response shape. The runId is authoritative either way.
		id = resp.RunID
	}
	return &workflowRunImpl{id: id, runID: resp.RunID, client: c}, nil
}

// SignalWorkflow implements Client.
func (c *clientImpl) SignalWorkflow(
	ctx context.Context,
	workflowID, runID, signalName string,
	arg any,
) error {
	if workflowID == "" {
		return errors.New("hanzo/tasks/client: workflowID is required")
	}
	if signalName == "" {
		return errors.New("hanzo/tasks/client: signalName is required")
	}
	input, err := userData(arg)
	if err != nil {
		return err
	}
	return c.roundTrip(ctx, opSignalWorkflow, &WorkflowRequest{
		Namespace:  c.namespace,
		WorkflowID: workflowID,
		RunID:      runID,
		Name:       signalName,
		Input:      input,
	}, nil)
}

// CancelWorkflow implements Client.
func (c *clientImpl) CancelWorkflow(ctx context.Context, workflowID, runID string) error {
	if workflowID == "" {
		return errors.New("hanzo/tasks/client: workflowID is required")
	}
	req := &WorkflowRequest{
		Namespace:  c.namespace,
		WorkflowID: workflowID,
		RunID:      runID,
	}
	return c.roundTrip(ctx, opCancelWorkflow, req, nil)
}

// TerminateWorkflow implements Client.
func (c *clientImpl) TerminateWorkflow(ctx context.Context, workflowID, runID, reason string) error {
	if workflowID == "" {
		return errors.New("hanzo/tasks/client: workflowID is required")
	}
	req := &WorkflowRequest{
		Namespace:  c.namespace,
		WorkflowID: workflowID,
		RunID:      runID,
		Reason:     reason,
	}
	return c.roundTrip(ctx, opTerminateWorkflow, req, nil)
}

// DescribeWorkflow implements Client.
func (c *clientImpl) DescribeWorkflow(ctx context.Context, workflowID, runID string) (*WorkflowExecutionInfo, error) {
	if workflowID == "" {
		return nil, errors.New("hanzo/tasks/client: workflowID is required")
	}
	req := &WorkflowRequest{
		Namespace:  c.namespace,
		WorkflowID: workflowID,
		RunID:      runID,
	}
	var out WorkflowExecutionInfo
	if err := c.roundTrip(ctx, opDescribeWorkflow, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListWorkflows implements Client.
func (c *clientImpl) ListWorkflows(ctx context.Context, query string, pageSize int32, nextPageToken []byte) (*ListWorkflowsResponse, error) {
	// The server returns every run: query and paging are not applied.
	req := &NamespaceRequest{Namespace: c.namespace}
	var resp ListWorkflowsResponse
	if err := c.roundTrip(ctx, opListWorkflows, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// workflowRunImpl is the handle returned by ExecuteWorkflow.
type workflowRunImpl struct {
	id     string
	runID  string
	client *clientImpl
}

// GetID returns the workflow ID.
func (r *workflowRunImpl) GetID() string { return r.id }

// GetRunID returns the run ID.
func (r *workflowRunImpl) GetRunID() string { return r.runID }

// Get is GetWithOptions(ctx, valuePtr, zero-options). It follows the
// continue-as-new chain to the final run.
func (r *workflowRunImpl) Get(ctx context.Context, valuePtr any) error {
	return r.GetWithOptions(ctx, valuePtr, WorkflowRunGetOptions{})
}

// GetWithOptions blocks until the workflow terminates and decodes the
// result into valuePtr. Poll cadence is exponential (250ms → 5s cap) so
// the v1 wire does not need a dedicated long-poll history-fetch RPC.
//
// NOTE (v1 gap, tracked in schema/tasks.zap): DescribeWorkflowResponse
// does not yet carry a `result` field, so a completed-workflow result
// decode surfaces ErrNotImplementedLocally. Callers that only need to
// block until termination pass valuePtr=nil.
//
// opts.DisableFollowingRuns, when true, stops at a ContinuedAsNew
// terminal and surfaces it as an error. When false (default), a
// ContinuedAsNew transition is followed: the handle's runID is
// replaced by the successor and polling resumes.
func (r *workflowRunImpl) GetWithOptions(ctx context.Context, valuePtr any, opts WorkflowRunGetOptions) error {
	backoff := 250 * time.Millisecond
	const maxBackoff = 5 * time.Second

	for {
		info, err := r.client.DescribeWorkflow(ctx, r.id, r.runID)
		if err != nil {
			return err
		}
		switch info.Status {
		case WorkflowStatusCompleted:
			if valuePtr == nil {
				return nil
			}
			// v1 schema: no result field on DescribeWorkflowResponse.
			// Surface the gap explicitly rather than silently returning
			// a zero value.
			return ErrNotImplementedLocally
		case WorkflowStatusFailed:
			return fmt.Errorf("workflow failed: %s", info.WorkflowID)
		case WorkflowStatusCanceled:
			return fmt.Errorf("workflow canceled: %s", info.WorkflowID)
		case WorkflowStatusTerminated:
			return fmt.Errorf("workflow terminated: %s", info.WorkflowID)
		case WorkflowStatusTimedOut:
			return fmt.Errorf("workflow timed out: %s", info.WorkflowID)
		case WorkflowStatusContinuedAsNew:
			if opts.DisableFollowingRuns {
				return fmt.Errorf("workflow continued as new: %s", info.WorkflowID)
			}
			// v1 DescribeWorkflow does not include the successor run
			// id; clear it and let the next DescribeWorkflow resolve
			// the current head. Server-side uses workflowID as the
			// stable lookup key for the latest run.
			r.runID = ""
			// fallthrough: loop, re-poll
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
			if backoff < maxBackoff {
				backoff *= 2
			}
		}
	}
}

// SignalWithStartWorkflow implements Client. Opcode 0x0066.
func (c *clientImpl) SignalWithStartWorkflow(
	ctx context.Context,
	workflowID, signalName string,
	signalArg any,
	opts StartWorkflowOptions,
	workflow any,
	workflowArgs ...any,
) (WorkflowRun, error) {
	if workflowID == "" {
		return nil, errors.New("hanzo/tasks/client: workflowID is required")
	}
	if signalName == "" {
		return nil, errors.New("hanzo/tasks/client: signalName is required")
	}
	req, err := c.startRequest(opts, workflow, workflowArgs)
	if err != nil {
		return nil, err
	}
	req.SignalName = signalName
	if req.SignalInput, err = userData(signalArg); err != nil {
		return nil, err
	}

	var resp WorkflowResponse
	if err := c.roundTrip(ctx, opSignalWithStartWorkflow, req, &resp); err != nil {
		return nil, err
	}
	return &workflowRunImpl{id: workflowID, runID: resp.RunID, client: c}, nil
}

// GetWorkflow implements Client. No RPC is issued; the returned handle
// polls DescribeWorkflow on Get / GetWithOptions.
func (c *clientImpl) GetWorkflow(ctx context.Context, workflowID, runID string) WorkflowRun {
	// ctx is accepted to match upstream — handle construction itself
	// is local and cannot fail. Subsequent RPCs from the handle honour
	// the ctx passed at that call site.
	_ = ctx
	return &workflowRunImpl{id: workflowID, runID: runID, client: c}
}

// QueryWorkflow implements Client. Opcode 0x0067. Returns a
// converter.EncodedValue the caller decodes via Get / HasValue.
func (c *clientImpl) QueryWorkflow(
	ctx context.Context,
	workflowID, runID, queryType string,
	args ...any,
) (converter.EncodedValue, error) {
	if workflowID == "" {
		return nil, errors.New("hanzo/tasks/client: workflowID is required")
	}
	if queryType == "" {
		return nil, errors.New("hanzo/tasks/client: queryType is required")
	}
	req := &WorkflowRequest{
		Namespace:  c.namespace,
		WorkflowID: workflowID,
		RunID:      runID,
		Name:       queryType,
	}
	if len(args) > 0 {
		var err error
		if req.Input, err = userData(args); err != nil {
			return nil, err
		}
	}
	var resp QueryResponse
	if err := c.roundTrip(ctx, opQueryWorkflow, req, &resp); err != nil {
		return nil, err
	}
	return converter.NewJSONValue(resp.Result), nil
}

// workflowTypeName returns the wire name for a workflow registered with
// ExecuteWorkflow. String arguments are used as-is; function arguments
// are reflected down to their qualified Go name (pkg.FuncName) and then
// trimmed to the final identifier, matching Temporal's historical
// default and what our server's registry indexes on.
func workflowTypeName(workflow any) (string, error) {
	if workflow == nil {
		return "", errors.New("hanzo/tasks/client: workflow is nil")
	}
	if name, ok := workflow.(string); ok {
		if name == "" {
			return "", errors.New("hanzo/tasks/client: empty workflow type")
		}
		return name, nil
	}
	v := reflect.ValueOf(workflow)
	if v.Kind() != reflect.Func {
		return "", fmt.Errorf("hanzo/tasks/client: workflow must be a string or func, got %T", workflow)
	}
	full := runtime.FuncForPC(v.Pointer()).Name()
	// Strip to short identifier: github.com/foo/pkg.Fn -> Fn.
	if idx := strings.LastIndex(full, "."); idx >= 0 {
		return full[idx+1:], nil
	}
	return full, nil
}
