// Copyright © 2026 Hanzo AI. MIT License.

package store

import "testing"

func BenchmarkPrincipal_StringAndParse(b *testing.B) {
	ps := []Principal{
		{},
		Org("acme-corp"),
		OrgProject("acme-corp", "gpu-fleet"),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p := ps[i%len(ps)]
		s := p.String()
		got, err := ParsePrincipal(s)
		if err != nil || got != p {
			b.Fatalf("roundtrip mismatch: %v %+v != %+v", err, got, p)
		}
	}
}

func BenchmarkRouter_KeyParsing(b *testing.B) {
	keys := []string{
		"act/default/job-001/run-abcdef0123456789",
		"ahist/default/job-001/run-abcdef0123456789/00000000000000000001",
		"ns/default",
		"wf/gpu-jobs/wf-01/run-01",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k := keys[i%len(keys)]
		_, _, _, ok := NsFromKey(k)
		if !ok {
			b.Fatalf("NsFromKey(%q) failed", k)
		}
		_, _, _ = SplitPrefix(k)
		_ = IsCrossNamespacePrefix(k)
	}
}
