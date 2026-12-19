// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import "strings"

// FleetHeartbeat is the latest worker presence, independent of the historical
// registration. Pointer fields distinguish false from an unknown capability.
type FleetHeartbeat struct {
	Busy         *bool  `json:"busy,omitempty"`
	BusyReason   string `json:"busyReason,omitempty"`
	Version      string `json:"version,omitempty"`
	Revision     string `json:"revision,omitempty"`
	Dispatch     string `json:"dispatch,omitempty"`
	SSEConnected *bool  `json:"sse_connected,omitempty"`
}

// Never copy arbitrary heartbeat payloads to a listable activity. Job progress,
// device details and free-form diagnostic text stay out of the worker summary.
func fleetHeartbeat(details any) *FleetHeartbeat {
	raw, ok := details.(map[string]any)
	if !ok {
		return nil
	}
	field := func(k string) string {
		s, _ := raw[k].(string)
		if len(s) > 96 {
			return ""
		}
		for _, c := range s {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._+/", c) {
				continue
			}
			return ""
		}
		return s
	}
	flag := func(k string) *bool {
		if b, ok := raw[k].(bool); ok {
			return &b
		}
		return nil
	}
	h := FleetHeartbeat{Busy: flag("busy"), SSEConnected: flag("sse_connected"),
		Version: field("version"), Revision: field("revision"), Dispatch: field("dispatch")}
	if h.Busy != nil && *h.Busy {
		for _, k := range []string{"busy_reason", "busyReason"} {
			value, _ := raw[k].(string)
			name, _, _ := strings.Cut(value, ":")
			switch name {
			case "capacity", "storage_admission", "headroom", "active_dev_session", "active_research_run", "local_gpu_lock_held", "gpu_utilization_high":
				h.BusyReason = name
			}
			if h.BusyReason != "" {
				break
			}
		}
	}
	if h == (FleetHeartbeat{}) {
		return nil
	}
	return &h
}
