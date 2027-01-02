// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"testing"

	"lux.network/zap"
)

func BenchmarkWireWorkflowTaskDelivery(b *testing.B) {
	task := &WorkflowTask{
		TaskToken:        []byte("wf|wf-order-0001|run-abcdef0123456789|deadbeefdeadbeefdeadbeefdeadbeef"),
		WorkflowID:       "wf-order-0001",
		RunID:            "run-abcdef0123456789",
		WorkflowTypeName: "OrderProcessingWorkflow",
		History:          []byte(`[{"eventId":1,"eventType":"WORKFLOW_EXECUTION_STARTED","attributes":{"input":{"orderId":"12345"}}}]`),
		NextPageToken:    nil,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		frame := EncodeWorkflowTaskDelivery(task)
		out, err := DecodeWorkflowTaskDelivery(frame)
		if err != nil || out.WorkflowID != task.WorkflowID {
			b.Fatalf("roundtrip failed: %v", err)
		}
	}
}

func BenchmarkWireActivityTaskDelivery(b *testing.B) {
	task := &ActivityTask{
		TaskToken:             []byte("act|run-abcdef-act-0|deadbeefdeadbeefdeadbeefdeadbeef"),
		WorkflowID:            "wf-order-0001",
		RunID:                 "run-abcdef0123456789",
		ActivityID:            "run-abcdef-act-0",
		ActivityTypeName:      "ChargePaymentActivity",
		Input:                 []byte(`{"amount":4999,"currency":"USD"}`),
		ScheduledTimeMs:       1735200000123,
		StartToCloseTimeoutMs: 60_000,
		HeartbeatTimeoutMs:    5_000,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		frame := EncodeActivityTaskDelivery(task)
		out, err := DecodeActivityTaskDelivery(frame)
		if err != nil || out.ActivityID != task.ActivityID {
			b.Fatalf("roundtrip failed: %v", err)
		}
	}
}

func BenchmarkWireSubscribeTasks(b *testing.B) {
	req := SubscribeTasksWire{
		Namespace:     "default",
		TaskQueue:     "gpu:gpu-node-1",
		TaskQueueKind: 1,
		Identity:      "worker-gpu-01",
		WorkerBuildID: "v1.53.23",
		AuthToken:     "eyJhbGciOiJFZERTQSJ9.payload.signature",
		SDKName:       "hanzo-go-sdk",
		SDKVersion:    "1.53.23",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		frame := EncodeSubscribeTasksRequest(OpcodeSubscribeActivityTasks, req)
		msg, err := zap.Parse(frame)
		if err != nil {
			b.Fatal(err)
		}
		out, err := DecodeSubscribeTasksRequest(msg)
		if err != nil || out.TaskQueue != req.TaskQueue {
			b.Fatalf("roundtrip failed: %v", err)
		}
	}
}

func BenchmarkWireCommandsBinary(b *testing.B) {
	cmds := make([]WorkflowCommand, 8)
	for i := range cmds {
		cmds[i] = WorkflowCommand{
			Kind:            1,
			Seq:             i + 1,
			ActivityType:    "ProcessChunkActivity",
			TaskQueue:       "gpu:gpu-node-1",
			Input:           []byte(`{"chunk":1,"size":4096}`),
			StartToCloseMs:  60_000,
			HeartbeatMs:     10_000,
			RetryPolicy: &RetryPolicyJSON{
				InitialIntervalMs:      1000,
				BackoffCoefficient:     2.0,
				MaximumIntervalMs:      60_000,
				MaximumAttempts:        5,
				NonRetryableErrorTypes: []string{"InvalidInput", "PermissionDenied"},
			},
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		frame := EncodeCommandsBinary(cmds)
		out, err := DecodeCommandsBinary(frame)
		if err != nil || len(out) != len(cmds) {
			b.Fatalf("roundtrip failed: %v", err)
		}
	}
}
