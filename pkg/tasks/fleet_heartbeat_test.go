// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFleetPresenceProjection(t *testing.T) {
	e, fixture := engineFixture(t)
	if err := e.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: "fleet"}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ns, kind string
		present  bool
	}{
		{"fleet", "fleet.worker", true}, {fixture, "fleet.worker", false}, {"fleet", "job", false},
	} {
		id := "worker-" + tc.ns + tc.kind
		_, err := e.StartActivity(tc.ns, id, id, TypeRef{Name: tc.kind}, "queue", nil, nil, "", "", "", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		beat := func(details map[string]any) *FleetHeartbeat {
			t.Helper()
			if err := e.HeartbeatActivity(tc.ns, id, id, details); err != nil {
				t.Fatal(err)
			}
			a, ok, err := e.DescribeActivity(tc.ns, id, id)
			if !ok || err != nil {
				t.Fatalf("missing presence %v", err)
			}
			b, _ := json.Marshal(a)
			if strings.Contains(string(b), "private") {
				t.Fatalf("private data copied to activity: %s", b)
			}
			return a.LastHeartbeatDetails
		}
		h := beat(map[string]any{"version": "hanzod/0.6.10", "revision": "98765abc", "dispatch": "sse-v1",
			"busy": true, "busy_reason": "headroom: private", "sse_connected": false, "token": "private"})
		if !tc.present {
			if h != nil {
				t.Error("other activity copied details")
			}
			continue
		}
		if h == nil || h.Busy == nil || !*h.Busy || h.BusyReason != "headroom" || h.SSEConnected == nil || *h.SSEConnected ||
			h.Version != "hanzod/0.6.10" || h.Dispatch != "sse-v1" || h.Revision != "98765abc" {
			t.Fatalf("bad projection: %+v", h)
		}
		h = beat(map[string]any{"busy": false, "busyReason": "active_research_run", "version": strings.Repeat("x", 97)})
		if h == nil || h.Busy == nil || *h.Busy || h.SSEConnected != nil || h.BusyReason != "" || h.Version != "" {
			t.Fatalf("stale heartbeat: %+v", h)
		}
		if beat(map[string]any{"token": "private"}) != nil {
			t.Error("expected unknown heartbeat")
		}
	}
}
