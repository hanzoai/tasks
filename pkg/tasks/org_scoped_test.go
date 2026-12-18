// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/tasks/pkg/auth"
	"zap-proto.io/zip"
)

func orgHTTPDo(t *testing.T, h http.Handler, org, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if org != "" {
		req = req.WithContext(auth.WithIdentity(req.Context(), org, "", "user-"+org, "user@"+org+".test"))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec.Code, out
}

func orgZipDo(t *testing.T, app *zip.App, org, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if org != "" {
		req.Header.Set("X-Test-Org", org)
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test(%s %s): %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

// TestFlatOrgScopedHTTP_Isolation proves that the primary flat org-scoped routes
// (/v1/tasks/workflows, /v1/tasks/schedules, /v1/tasks/activities, /v1/tasks/task-queues,
// /v1/tasks/workers, etc.) work identically on both HTTPHandler and Surface without any
// /namespaces/{ns}/ segment, and strictly isolate org A from org B.
func TestFlatOrgScopedHTTP_Isolation(t *testing.T) {
	run := func(t *testing.T, mode string) {
		emb, err := Embed(context.Background(), EmbedConfig{DataDir: t.TempDir()})
		if err != nil {
			t.Fatalf("Embed: %v", err)
		}
		t.Cleanup(func() { _ = emb.Stop(context.Background()) })

		var do func(org, method, path string, body any) (int, map[string]any)
		switch mode {
		case "http":
			h := emb.HTTPHandler()
			do = func(org, method, path string, body any) (int, map[string]any) {
				return orgHTTPDo(t, h, org, method, path, body)
			}
		case "surface":
			app := zip.New(zip.Config{DisableStartupMessage: true})
			app.Use(zip.Handler(func(c *zip.Ctx) error {
				if org := c.Header("X-Test-Org"); org != "" {
					c.SetContext(auth.WithIdentity(c.Context(), org, "", "user-"+org, "user@"+org+".test"))
				}
				return c.Next()
			}))
			app.Use(emb.Surface())
			do = func(org, method, path string, body any) (int, map[string]any) {
				return orgZipDo(t, app, org, method, path, body)
			}
		}

		// ── workflows ──────────────────────────────────────────────
		code, _ := do("acme", http.MethodPost, "/v1/tasks/workflows", map[string]any{
			"workflowId":   "wf-acme",
			"workflowType": map[string]string{"name": "OrderFlow"},
			"taskQueue":    map[string]string{"name": "acme-q"},
		})
		if code != 200 {
			t.Fatalf("[%s] acme start workflow: code=%d", mode, code)
		}
		code, _ = do("globex", http.MethodPost, "/v1/tasks/workflows", map[string]any{
			"workflowId":   "wf-globex",
			"workflowType": map[string]string{"name": "BillingFlow"},
			"taskQueue":    map[string]string{"name": "globex-q"},
		})
		if code != 200 {
			t.Fatalf("[%s] globex start workflow: code=%d", mode, code)
		}

		code, body := do("acme", http.MethodGet, "/v1/tasks/workflows", nil)
		if code != 200 {
			t.Fatalf("[%s] acme list workflows: code=%d", mode, code)
		}
		execs, _ := body["executions"].([]any)
		if len(execs) != 1 || execs[0].(map[string]any)["execution"].(map[string]any)["workflowId"] != "wf-acme" {
			t.Fatalf("[%s] acme workflows = %+v, want only wf-acme", mode, execs)
		}

		// Cross-org describe must 404.
		code, _ = do("globex", http.MethodGet, "/v1/tasks/workflows/wf-acme", nil)
		if code != 404 {
			t.Fatalf("[%s] globex describe acme workflow: code=%d, want 404", mode, code)
		}
		// Same-org signal & cancel.
		code, _ = do("acme", http.MethodPost, "/v1/tasks/workflows/wf-acme/signal", map[string]any{"name": "ping", "payload": "hi"})
		if code != 200 {
			t.Fatalf("[%s] acme signal workflow: code=%d", mode, code)
		}
		code, _ = do("acme", http.MethodPost, "/v1/tasks/workflows/wf-acme/cancel", map[string]any{"reason": "done"})
		if code != 200 {
			t.Fatalf("[%s] acme cancel workflow: code=%d", mode, code)
		}

		// ── schedules ──────────────────────────────────────────────
		code, _ = do("acme", http.MethodPost, "/v1/tasks/schedules", map[string]any{
			"scheduleId": "nightly",
			"spec":       map[string]any{"cronString": []string{"0 3 * * *"}},
			"action": map[string]any{
				"workflowType": map[string]string{"name": "Backup"},
				"taskQueue":    "acme-q",
			},
		})
		if code != 200 {
			t.Fatalf("[%s] acme create schedule: code=%d", mode, code)
		}

		code, body = do("acme", http.MethodGet, "/v1/tasks/schedules", nil)
		if code != 200 {
			t.Fatalf("[%s] acme list schedules: code=%d", mode, code)
		}
		if scheds, _ := body["schedules"].([]any); len(scheds) != 1 {
			t.Fatalf("[%s] acme schedules = %+v, want 1", mode, scheds)
		}

		// Globex must not see acme's schedule.
		code, body = do("globex", http.MethodGet, "/v1/tasks/schedules", nil)
		if code != 200 {
			t.Fatalf("[%s] globex list schedules: code=%d", mode, code)
		}
		if scheds, _ := body["schedules"].([]any); len(scheds) != 0 {
			t.Fatalf("[%s] globex leaked acme schedules: %+v", mode, scheds)
		}
		code, _ = do("globex", http.MethodGet, "/v1/tasks/schedules/nightly", nil)
		if code != 404 {
			t.Fatalf("[%s] globex describe acme schedule: code=%d, want 404", mode, code)
		}
		code, _ = do("acme", http.MethodPost, "/v1/tasks/schedules/nightly/pause", map[string]any{"note": "maint"})
		if code != 200 {
			t.Fatalf("[%s] acme pause schedule: code=%d", mode, code)
		}
		code, _ = do("acme", http.MethodPost, "/v1/tasks/schedules/nightly/unpause", nil)
		if code != 200 {
			t.Fatalf("[%s] acme unpause schedule: code=%d", mode, code)
		}

		// ── activities ─────────────────────────────────────────────
		code, actResp := do("acme", http.MethodPost, "/v1/tasks/activities", map[string]any{
			"activityId":   "job-1",
			"activityType": map[string]string{"name": "Render"},
			"taskQueue":    "gpu",
			"input":        map[string]any{"frames": 10},
		})
		if code != 200 {
			t.Fatalf("[%s] acme start activity: code=%d body=%+v", mode, code, actResp)
		}
		runID := actResp["execution"].(map[string]any)["runId"].(string)

		// Globex sees no activities and gets 204 on claim.
		code, body = do("globex", http.MethodGet, "/v1/tasks/activities", nil)
		if code != 200 {
			t.Fatalf("[%s] globex list activities: code=%d", mode, code)
		}
		if acts, _ := body["activities"].([]any); len(acts) != 0 {
			t.Fatalf("[%s] globex leaked acme activities: %+v", mode, acts)
		}
		code, _ = do("globex", http.MethodPost, "/v1/tasks/activities/claim", map[string]any{
			"taskQueue": "gpu", "identity": "globex-worker",
		})
		if code != http.StatusNoContent {
			t.Fatalf("[%s] globex claim acme activity: code=%d, want 204", mode, code)
		}

		// Acme claims and completes its own activity.
		code, claimed := do("acme", http.MethodPost, "/v1/tasks/activities/claim", map[string]any{
			"taskQueue": "gpu", "identity": "acme-worker", "leaseSeconds": 30,
		})
		if code != 200 || claimed["execution"].(map[string]any)["workflowId"] != "job-1" {
			t.Fatalf("[%s] acme claim: code=%d body=%+v", mode, code, claimed)
		}
		code, _ = do("acme", http.MethodPost, "/v1/tasks/activities/job-1/"+runID+"/complete", map[string]any{
			"result": "ok", "identity": "acme-worker",
		})
		if code != 200 {
			t.Fatalf("[%s] acme complete activity: code=%d", mode, code)
		}

		// ── task-queues ────────────────────────────────────────────
		code, body = do("acme", http.MethodGet, "/v1/tasks/task-queues", nil)
		if code != 200 {
			t.Fatalf("[%s] acme task-queues: code=%d", mode, code)
		}
		tqs, _ := body["taskQueues"].([]any)
		if len(tqs) != 1 || tqs[0].(map[string]any)["name"] != "acme-q" {
			t.Fatalf("[%s] acme task-queues = %+v, want only acme-q", mode, tqs)
		}

		code, body = do("globex", http.MethodGet, "/v1/tasks/task-queues", nil)
		if code != 200 {
			t.Fatalf("[%s] globex task-queues: code=%d", mode, code)
		}
		tqs, _ = body["taskQueues"].([]any)
		if len(tqs) != 1 || tqs[0].(map[string]any)["name"] != "globex-q" {
			t.Fatalf("[%s] globex task-queues = %+v, want only globex-q", mode, tqs)
		}

		// ── workers ────────────────────────────────────────────────
		emb.View(Org("acme")).RegisterWorker(Worker{Identity: "w-acme-1", TaskQueue: "acme-q", SDKName: "go"})
		emb.View(Org("globex")).RegisterWorker(Worker{Identity: "w-globex-1", TaskQueue: "globex-q", SDKName: "go"})

		code, body = do("acme", http.MethodGet, "/v1/tasks/workers", nil)
		if code != 200 {
			t.Fatalf("[%s] acme workers: code=%d", mode, code)
		}
		wks, _ := body["workers"].([]any)
		if len(wks) != 1 || wks[0].(map[string]any)["identity"] != "w-acme-1" {
			t.Fatalf("[%s] acme workers = %+v, want only w-acme-1", mode, wks)
		}
		code, _ = do("globex", http.MethodGet, "/v1/tasks/workers/w-acme-1", nil)
		if code != 404 {
			t.Fatalf("[%s] globex describe acme worker: code=%d, want 404", mode, code)
		}
		code, body = do("acme", http.MethodGet, "/v1/tasks/task-queues/acme-q/workers", nil)
		if code != 200 {
			t.Fatalf("[%s] acme queue workers: code=%d", mode, code)
		}
		if qws, _ := body["workers"].([]any); len(qws) != 1 {
			t.Fatalf("[%s] acme queue workers = %+v, want 1", mode, qws)
		}

		// ── additional flat resources ──────────────────────────────
		for _, check := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPost, "/v1/tasks/batches", map[string]any{"operation": "BATCH_OPERATION_TYPE_TERMINATE", "reason": "test"}},
			{http.MethodGet, "/v1/tasks/batches", nil},
			{http.MethodPost, "/v1/tasks/deployments", map[string]any{"name": "svc-1"}},
			{http.MethodGet, "/v1/tasks/deployments", nil},
			{http.MethodPost, "/v1/tasks/nexus", map[string]any{"name": "ep-1", "target": "ns://x/y"}},
			{http.MethodGet, "/v1/tasks/nexus", nil},
			{http.MethodPost, "/v1/tasks/identities", map[string]any{"email": "ops@acme.test", "role": "admin"}},
			{http.MethodGet, "/v1/tasks/identities", nil},
			{http.MethodPost, "/v1/tasks/search-attributes", map[string]any{"name": "TenantTier", "type": "Keyword"}},
			{http.MethodGet, "/v1/tasks/search-attributes", nil},
			{http.MethodPost, "/v1/tasks/metadata", map[string]any{"description": "acme metadata"}},
			{http.MethodGet, "/v1/tasks/archival", nil},
		} {
			code, resp := do("acme", check.method, check.path, check.body)
			if code != 200 {
				t.Fatalf("[%s] %s %s: code=%d body=%+v", mode, check.method, check.path, code, resp)
			}
		}
	}

	t.Run("HTTPHandler", func(t *testing.T) { run(t, "http") })
	t.Run("Surface", func(t *testing.T) { run(t, "surface") })
}

// TestLegacyNamespaceRoutes_CompatAlias verifies that /v1/tasks/namespaces/default/...
// continues to operate as a passive backward-compatibility alias backed by the exact
// same org-scoped storage as the primary flat /v1/tasks/... routes.
func TestLegacyNamespaceRoutes_CompatAlias(t *testing.T) {
	emb, err := Embed(context.Background(), EmbedConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	defer emb.Stop(context.Background())

	h := emb.HTTPHandler()

	// Create via flat org-scoped route; read back via legacy /namespaces/default/... alias.
	code, _ := orgHTTPDo(t, h, "acme", http.MethodPost, "/v1/tasks/workflows", map[string]any{
		"workflowId":   "wf-flat",
		"workflowType": map[string]string{"name": "Demo"},
		"taskQueue":    map[string]string{"name": "q"},
	})
	if code != 200 {
		t.Fatalf("flat start: code=%d", code)
	}
	code, body := orgHTTPDo(t, h, "acme", http.MethodGet, "/v1/tasks/namespaces/default/workflows/wf-flat", nil)
	if code != 200 || body["workflowExecutionInfo"] == nil {
		t.Fatalf("legacy describe of flat workflow: code=%d body=%+v", code, body)
	}

	// Create via legacy alias; read back via flat org-scoped route.
	code, _ = orgHTTPDo(t, h, "acme", http.MethodPost, "/v1/tasks/namespaces/default/schedules", map[string]any{
		"scheduleId": "sc-legacy",
		"spec":       map[string]any{"cronString": []string{"@every 1h"}},
		"action":     map[string]any{"workflowType": map[string]string{"name": "Demo"}, "taskQueue": "q"},
	})
	if code != 200 {
		t.Fatalf("legacy create schedule: code=%d", code)
	}
	code, body = orgHTTPDo(t, h, "acme", http.MethodGet, "/v1/tasks/schedules/sc-legacy", nil)
	if code != 200 || body["scheduleId"] != "sc-legacy" {
		t.Fatalf("flat describe of legacy schedule: code=%d body=%+v", code, body)
	}

	// Legacy route remains strictly isolated per org.
	code, _ = orgHTTPDo(t, h, "other", http.MethodGet, "/v1/tasks/namespaces/default/workflows/wf-flat", nil)
	if code != 404 {
		t.Fatalf("cross-org legacy describe leaked: code=%d", code)
	}

	// Flat ClusterHandler /v1/tasks/migrate works alongside legacy /namespaces/{ns}/migrate.
	code, _ = orgHTTPDo(t, emb.ClusterHandler(), "acme", http.MethodPost, "/v1/tasks/migrate", map[string]any{"toNode": "n2"})
	if code != 200 {
		t.Fatalf("flat cluster migrate: code=%d", code)
	}
}

// TestEmbeddedView_OrgScopedLifecycle proves that Embedded.View(Org(...)) exposes the
// complete workflow + schedule control plane with empty ns defaulting to "default" and
// strict per-org isolation.
func TestEmbeddedView_OrgScopedLifecycle(t *testing.T) {
	emb, err := Embed(context.Background(), EmbedConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	defer emb.Stop(context.Background())

	acme := emb.View(Org("acme"))
	globex := emb.View(Org("globex"))

	// Start, describe, signal, cancel, and terminate workflows without passing a namespace.
	wf1, err := acme.StartWorkflow("", "wf-1", "", TypeRef{Name: "Flow"}, "q", map[string]any{"k": "v"})
	if err != nil {
		t.Fatalf("acme.StartWorkflow: %v", err)
	}
	if got, ok, err := acme.DescribeWorkflow("", "wf-1", wf1.Execution.RunId); err != nil || !ok || got.Status != "WORKFLOW_EXECUTION_STATUS_RUNNING" {
		t.Fatalf("acme.DescribeWorkflow = (%+v, %v, %v)", got, ok, err)
	}
	if _, ok, _ := globex.DescribeWorkflow("", "wf-1", ""); ok {
		t.Fatal("globex saw acme's workflow")
	}
	if err := acme.SignalWorkflow("", "wf-1", wf1.Execution.RunId, "go", map[string]any{"n": 1}); err != nil {
		t.Fatalf("acme.SignalWorkflow: %v", err)
	}
	if err := globex.SignalWorkflow("", "wf-1", wf1.Execution.RunId, "go", nil); err == nil {
		t.Fatal("globex signaled acme's workflow")
	}
	canceled, err := acme.CancelWorkflow("", "wf-1", wf1.Execution.RunId)
	if err != nil || canceled.Status != "WORKFLOW_EXECUTION_STATUS_CANCELED" {
		t.Fatalf("acme.CancelWorkflow = (%+v, %v)", canceled, err)
	}

	wf2, err := acme.StartWorkflow("", "wf-2", "", TypeRef{Name: "Flow"}, "q", nil)
	if err != nil {
		t.Fatalf("acme.StartWorkflow wf-2: %v", err)
	}
	term, err := acme.TerminateWorkflow("", "wf-2", wf2.Execution.RunId)
	if err != nil || term.Status != "WORKFLOW_EXECUTION_STATUS_TERMINATED" {
		t.Fatalf("acme.TerminateWorkflow = (%+v, %v)", term, err)
	}

	if rows, err := globex.ListWorkflows(""); err != nil || len(rows) != 0 {
		t.Fatalf("globex.ListWorkflows = (%d, %v), want 0", len(rows), err)
	}

	// Create, list, update, pause, unpause, and delete schedules without passing a namespace.
	if err := acme.CreateSchedule(Schedule{
		ScheduleId: "daily",
		Spec:       ScheduleSpec{CronString: []string{"0 4 * * *"}},
		Action:     ScheduleAction{WorkflowType: TypeRef{Name: "Digest"}, TaskQueue: "q"},
	}); err != nil {
		t.Fatalf("acme.CreateSchedule: %v", err)
	}
	scheds, err := acme.ListSchedules("")
	if err != nil || len(scheds) != 1 || scheds[0].Namespace != "default" {
		t.Fatalf("acme.ListSchedules = (%+v, %v)", scheds, err)
	}
	if gScheds, err := globex.ListSchedules(""); err != nil || len(gScheds) != 0 {
		t.Fatalf("globex.ListSchedules = (%+v, %v), want empty", gScheds, err)
	}

	updated, err := acme.UpdateSchedule("", "daily", Schedule{
		Spec:   ScheduleSpec{CronString: []string{"0 5 * * *"}},
		Action: ScheduleAction{WorkflowType: TypeRef{Name: "DigestV2"}, TaskQueue: "q2"},
	})
	if err != nil || updated.Action.WorkflowType.Name != "DigestV2" {
		t.Fatalf("acme.UpdateSchedule = (%+v, %v)", updated, err)
	}

	if err := acme.PauseSchedule("", "daily", "maint"); err != nil {
		t.Fatalf("acme.PauseSchedule: %v", err)
	}
	if s, ok, _ := acme.DescribeSchedule("", "daily"); !ok || !s.State.Paused || s.State.Note != "maint" {
		t.Fatalf("after pause: %+v", s)
	}
	if err := globex.PauseSchedule("", "daily", "hijack"); err == nil {
		t.Fatal("globex paused acme's schedule")
	}

	if err := acme.UnpauseSchedule("", "daily"); err != nil {
		t.Fatalf("acme.UnpauseSchedule: %v", err)
	}
	if s, ok, _ := acme.DescribeSchedule("", "daily"); !ok || s.State.Paused {
		t.Fatalf("after unpause: %+v", s)
	}

	if err := acme.DeleteSchedule("", "daily"); err != nil {
		t.Fatalf("acme.DeleteSchedule: %v", err)
	}
	if scheds, err := acme.ListSchedules(""); err != nil || len(scheds) != 0 {
		t.Fatalf("after delete: %+v, err=%v", scheds, err)
	}
}

// TestMCP_NamespaceOptionalDefault verifies that all MCP tool schemas treat
// "namespace" as optional (defaulting to "default") and org-scoped tool calls
// succeed without passing a namespace.
func TestMCP_NamespaceOptionalDefault(t *testing.T) {
	emb, err := Embed(context.Background(), EmbedConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	defer emb.Stop(context.Background())

	h := emb.MCPHandler()

	// tools/list must never mark "namespace" as required.
	code, body := orgHTTPDo(t, h, "acme", http.MethodPost, "/v1/tasks/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list",
	})
	if code != 200 {
		t.Fatalf("tools/list code=%d", code)
	}
	tools := body["result"].(map[string]any)["tools"].([]any)
	for _, raw := range tools {
		tool := raw.(map[string]any)
		schema := tool["inputSchema"].(map[string]any)
		req, _ := schema["required"].([]any)
		for _, r := range req {
			if r == "namespace" {
				t.Fatalf("tool %q still marks namespace as required", tool["name"])
			}
		}
	}

	// tools/call start_workflow + create_schedule + list_workflows without namespace.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"start_workflow", map[string]any{"workflow_id": "mcp-wf", "workflow_type": "Demo"}},
		{"list_workflows", map[string]any{}},
		{"describe_workflow", map[string]any{"workflow_id": "mcp-wf"}},
		{"create_schedule", map[string]any{"schedule_id": "mcp-sc", "cron": "@every 1h", "workflow_type": "Demo", "task_queue": "q"}},
		{"list_schedules", map[string]any{}},
		{"pause_schedule", map[string]any{"schedule_id": "mcp-sc", "paused": true}},
	} {
		code, resp := orgHTTPDo(t, h, "acme", http.MethodPost, "/v1/tasks/mcp", map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": tc.name, "arguments": tc.args},
		})
		if code != 200 || resp["error"] != nil {
			t.Fatalf("mcp %s failed: code=%d resp=%+v", tc.name, code, resp)
		}
	}

	// Org isolation holds on MCP tool calls without namespace.
	_, resp := orgHTTPDo(t, h, "globex", http.MethodPost, "/v1/tasks/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "list_workflows", "arguments": map[string]any{}},
	})
	content := resp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var listed struct {
		Executions []any `json:"executions"`
	}
	if err := json.Unmarshal([]byte(content), &listed); err != nil || len(listed.Executions) != 0 {
		t.Fatalf("globex MCP list_workflows leaked: %s (err=%v)", content, err)
	}
}
