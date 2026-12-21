// Copyright © 2026 Hanzo AI. MIT License.
package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var scienceTestMCP = flag.String("science-test-mcp", "", "absolute path to a local hanzo-mcp test binary")
var scienceLongTest = flag.Bool("science-idle", false, "also exercise the actual 20 second heartbeat over 130 seconds")

// A loopback proxy with an inactivity deadline. Swallowing heartbeat
// comments emulates the older unmaintained stream without any status reads.
type scienceIdleWriter struct {
	http.ResponseWriter
	idle     *time.Timer
	suppress bool
	beats    *atomic.Int32
	private  *atomic.Bool
}

func (w *scienceIdleWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("FIXTURE-PRIVATE")) {
		w.private.Store(true)
	}
	if bytes.HasPrefix(p, []byte(": keep-alive")) {
		if w.suppress {
			return len(p), nil
		}
		w.beats.Add(1)
	}
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.idle.Reset(28 * time.Second)
	}
	return n, err
}

func (w *scienceIdleWriter) Flush() { w.ResponseWriter.(http.Flusher).Flush() }

func TestScienceNativeWait(t *testing.T) {
	if *scienceTestMCP == "" {
		t.Skip("specify -science-test-mcp to exercise the native runtime")
	}
	if !filepath.IsAbs(*scienceTestMCP) {
		t.Fatal("absolute binary path required")
	}
	type testCase struct {
		name  string
		delay time.Duration
		block bool
	}
	cases := []testCase{{"FirstRead", 0, false}}
	if *scienceLongTest {
		cases = append(cases, testCase{"NoKeepalive", 130 * time.Second, true}, testCase{"WithKeepalive", 130 * time.Second, false})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			started := time.Now()
			b := newBroker()
			e := &Embedded{engine: &engine{broker: b}}
			var feeds, reads, beats, active atomic.Int32
			var invalid, private, complete atomic.Bool
			ctx, stop := context.WithTimeout(context.Background(), 155*time.Second)
			defer stop()
			emit := func() {
				if ctx.Err() != nil {
					return
				}
				complete.Store(true)
				b.publish(Event{Kind: "activity.completed", Namespace: "gpu-jobs", WorkflowID: "bench-7", RunID: "r2",
					Data: &StandaloneActivity{TaskQueue: "gpu:fixture", Input: "FIXTURE-PRIVATE", LeaseToken: "FIXTURE-PRIVATE", Result: strings.Repeat("FIXTURE-PRIVATE", 8192)}})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer loopback" || r.Header.Get("X-Org-Id") != "fixture" {
					invalid.Store(true)
					w.WriteHeader(403)
					return
				}
				switch r.URL.Path {
				case "/v1/flow/events":
					q := r.URL.Query()
					if q.Get("view") != "signals" || q.Get("namespace") != "gpu-jobs" || q.Get("workflow_id") != "bench-7" || q.Get("run_id") != "r2" {
						invalid.Store(true)
						w.WriteHeader(400)
						return
					}
					feeds.Add(1)
					active.Add(1)
					defer active.Add(-1)
					stream, closeStream := context.WithCancel(r.Context())
					defer closeStream()
					idle := time.AfterFunc(28*time.Second, closeStream)
					defer idle.Stop()
					e.sseHandler().ServeHTTP(&scienceIdleWriter{w, idle, tc.block, &beats, &private}, r.WithContext(stream))
				case "/v1/workflow/namespaces/gpu-jobs/activities/bench-7/r2":
					n := reads.Add(1)
					state := "SCHEDULED"
					if n == 1 {
						if feeds.Load() != 1 {
							invalid.Store(true)
						}
						b.publish(Event{Kind: "activity.completed", Namespace: "gpu-jobs", WorkflowID: "bench-7", RunID: "r1", Data: "FIXTURE-PRIVATE"})
						b.publish(Event{Kind: "activity.timedout", Namespace: "gpu-jobs", WorkflowID: "bench-7", RunID: "r2"})
						if tc.delay == 0 {
							emit()
						} else {
							time.AfterFunc(tc.delay, emit)
						}
					} else if n == 2 && complete.Load() {
						state = "COMPLETED"
					} else {
						invalid.Store(true)
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, "{\"execution\":{\"workflowId\":\"bench-7\",\"runId\":\"r2\"},\"status\":\"ACTIVITY_TASK_STATE_%s\",\"result\":\"FIXTURE-PRIVATE\"}", state)
				default:
					invalid.Store(true)
					w.WriteHeader(404)
				}
			}))
			cmd := exec.CommandContext(ctx, *scienceTestMCP, "call", "research")
			cmd.Env = []string{"HANZO_API_BASE=" + server.URL, "HANZO_API_KEY=loopback", "HANZO_ORG=fixture"}
			cmd.Stdin = strings.NewReader("{\"action\":\"events\",\"id\":\"bench-7\",\"run_id\":\"r2\",\"namespace\":\"gpu-jobs\",\"wait_ms\":150000}")
			raw, err := cmd.Output()
			stop()
			server.Close()
			if tc.block {
				// A valid typed cloud error keeps its JSON envelope on stdout
				// and exits 1. Other process errors are never valid receipts.
				exit, ok := err.(*exec.ExitError)
				if !ok || exit.ExitCode() != 1 {
					t.Fatalf("wanted exit 1 for stream gap, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if invalid.Load() || private.Load() || bytes.Contains(raw, []byte("FIXTURE-PRIVATE")) {
				t.Fatal("request, credential scope or signal projection violated")
			}
			var outer struct{ Content []struct{ Text string } }
			if json.Unmarshal(raw, &outer) != nil || len(outer.Content) != 1 {
				t.Fatal("missing native reply")
			}
			var result struct {
				OK   bool
				Data struct {
					Status, Source string
					Terminal       bool
				}
				Error struct{ Code string }
				Meta  struct {
					Phase    string
					Observed string `json:"last_observed"`
				}
			}
			if json.Unmarshal([]byte(outer.Content[0].Text), &result) != nil {
				t.Fatal("invalid research envelope")
			}
			t.Logf("elapsed_ms=%d streams=%d exact_reads=%d comments=%d state=%s source=%s error=%s", time.Since(started).Milliseconds(), feeds.Load(), reads.Load(), beats.Load(), result.Data.Status, result.Data.Source, result.Error.Code)
			if feeds.Load() != 1 || active.Load() != 0 || len(b.subs) != 0 {
				t.Fatal("incomplete subscription cleanup")
			}
			if tc.block {
				if result.OK || result.Error.Code != "STREAM_GAP" || result.Meta.Phase != "listening" || result.Meta.Observed != "SCHEDULED" || reads.Load() != 1 {
					t.Fatal("missed or misclassified idle disconnect")
				}
			} else if !result.OK || !result.Data.Terminal || result.Data.Status != "COMPLETED" || result.Data.Source != "event_confirmed" || reads.Load() != 2 || (tc.delay > 0 && beats.Load() < 6) {
				t.Fatal("no confirmed terminal receipt")
			}
		})
	}
}
