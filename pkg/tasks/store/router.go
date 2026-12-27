// Copyright © 2026 Hanzo AI. MIT License.

package store

import (
	"strings"
)

// nsFromKey parses the canonical key layout to derive the namespace
// segment. Returns ("", false) for keys that are themselves the
// namespace registry (`ns/<name>`); the caller treats those specially.
//
// Layout reference:
//
//	ns/<name>
//	wf/<ns>/<workflowId>/<runId>
//	wfh/<ns>/<workflowId>/<runId>/<eventId>
//	sc/<ns>/<scheduleId>
//	bt/<ns>/<batchId>
//	dp/<ns>/<deploymentName>
//	nx/<ns>/<endpointName>
//	id/<ns>/<email>
//	sa/<ns>/<attrName>
//	idem/<ns>/<workflowId>/<requestId>
//	wfopen/<ns>/<workflowId>/<runId>
//	wfidx/<ns>
//	act/<ns>/<activityId>/<runId>
//	ahist/<ns>/<activityId>/<runId>/<eventId>
//	actopen/<ns>/<activityId>/<runId>
//	actidx/<ns>
//	purge/<ns>
func NsFromKey(key string) (kind, ns, rest string, ok bool) {
	slash := strings.IndexByte(key, '/')
	if slash <= 0 {
		return "", "", "", false
	}
	kind = key[:slash]
	tail := key[slash+1:]
	if kind == "ns" {
		return kind, tail, "", true
	}
	slash2 := strings.IndexByte(tail, '/')
	if slash2 <= 0 {
		return kind, tail, "", true
	}
	ns = tail[:slash2]
	rest = tail[slash2+1:]
	return kind, ns, rest, true
}

// CrossNamespaceKinds lists the kinds whose List(prefix) operations
// must enumerate every shard under the org. Anything else routes to a
// single shard.
var CrossNamespaceKinds = map[string]bool{
	"ns": true,
	"nx": true, // ListAllNexusEndpoints uses bare "nx/" prefix
}

// IsCrossNamespacePrefix reports whether prefix is a bare kind/ scan
// that must fan out across shards.
func IsCrossNamespacePrefix(prefix string) bool {
	slash := strings.IndexByte(prefix, '/')
	if slash < 0 {
		return CrossNamespaceKinds[prefix]
	}
	if !CrossNamespaceKinds[prefix[:slash]] {
		return false
	}
	// "ns/" scans every namespace; "ns/foo/" is a single key.
	rest := prefix[slash+1:]
	return len(rest) == 0 || rest[0] == '/'
}

// SplitPrefix returns (kind, ns, suffix) for a list prefix. ns may be
// empty when IsCrossNamespacePrefix(prefix) is true.
func SplitPrefix(prefix string) (kind, ns, suffix string) {
	i := strings.IndexByte(prefix, '/')
	if i < 0 {
		return prefix, "", ""
	}
	kind = prefix[:i]
	rest := prefix[i+1:]
	j := strings.IndexByte(rest, '/')
	if j < 0 {
		return kind, rest, ""
	}
	return kind, rest[:j], rest[j+1:]
}
