// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
)

func seedActivityRun(t *testing.T, v View, ns, id, run string) {
	t.Helper()
	if _, err := v.StartActivity(ns, id, run, TypeRef{Name: "echo"}, "q", map[string]any{"key": "v"}, nil, "", "1h", "1h", "1m", "tester", ""); err != nil {
		t.Fatal(err)
	}
}

func TestVisitActivityRuns(t *testing.T) {
	srv := embedFixture(t, t.TempDir(), nil)
	v := srv.View(Org("acme"))
	other := srv.View(Org("other"))
	for _, u := range []View{v, other} {
		for _, ns := range []string{"lane", "adjacent"} {
			if err := u.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: ns}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	seedActivityRun(t, other, "lane", "job", "outside")
	seedActivityRun(t, v, "adjacent", "job", "parallel")
	seedActivityRun(t, v, "lane", "jobs", "neighbor")
	for i := range 18 {
		seedActivityRun(t, v, "lane", "job/child", fmt.Sprintf("sub%02d", i))
	}
	var want []string
	for i := 34; i >= 0; i-- {
		run := fmt.Sprintf("r%02d", i)
		want = append(want, run)
		seedActivityRun(t, v, "lane", "job", run)
	}
	slices.Reverse(want)
	var got []string
	err := v.VisitActivityRuns(t.Context(), "lane", "job", func(a *StandaloneActivity) error {
		run := a.Execution.RunId
		got = append(got, run)
		// Re-entering the same store would hang inside a locked cursor.
		if _, ok, err := v.DescribeActivity("lane", "job", run); err != nil || !ok {
			t.Fatalf("read: %v %t", err, ok)
		}
		a.Input = nil
		return nil
	})
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v, error %v", got, want, err)
	}
	if a, ok, err := v.DescribeActivity("lane", "job", want[0]); err != nil || !ok || a.Input == nil {
		t.Fatal("visit changed storage")
	}
	if err := v.VisitActivityRuns(t.Context(), "lane", "missing", func(*StandaloneActivity) error { t.Fatal("nonmatching row"); return nil }); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := v.VisitActivityRuns(t.Context(), "lane", "job/child", func(*StandaloneActivity) error { n++; return nil }); err != nil || n != 18 {
		t.Fatalf("nested ID: count=%d, err=%v", n, err)
	}
}

func TestVisitActivityRunsStops(t *testing.T) {
	v := embedFixture(t, t.TempDir(), nil).View(Org("one"))
	for _, run := range []string{"a", "b", "c"} {
		seedActivityRun(t, v, "", "job", run)
	}
	stop := errors.New("enough")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	err := v.VisitActivityRuns(ctx, "", "job", func(*StandaloneActivity) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Errorf("stop %v after %d", err, calls)
	}
	calls = 0
	err = v.VisitActivityRuns(ctx, "", "job", func(*StandaloneActivity) error { calls++; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Errorf("cancel %v after %d", err, calls)
	}
	if err := v.VisitActivityRuns(ctx, "", "job", func(*StandaloneActivity) error { return stop }); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled before call: %v", err)
	}
	for _, tc := range []struct{ ns, id string }{{"", ""}, {"a/b", "x"}, {"", "x\x00"}} {
		if err := v.VisitActivityRuns(t.Context(), tc.ns, tc.id, func(*StandaloneActivity) error { return nil }); err == nil {
			t.Errorf("invalid selector accepted")
		}
	}
	if err := v.VisitActivityRuns(t.Context(), "", "job", nil); err == nil {
		t.Error("missing visitor")
	}
}

func TestVisitActivityRunsRejectsWrongIdentity(t *testing.T) {
	v := embedFixture(t, t.TempDir(), nil).View(Org("one"))
	seedActivityRun(t, v, "", "job", "good")
	if err := v.en.store.put(actKey(defaultNamespace, "job", "bad"), StandaloneActivity{Execution: ExecutionRef{WorkflowId: "other", RunId: "bad"}}); err != nil {
		t.Fatal(err)
	}
	if err := v.VisitActivityRuns(t.Context(), "", "job", func(*StandaloneActivity) error { t.Fatal("untrusted row"); return nil }); err == nil {
		t.Fatal("unexpected row was treated as absence")
	}
}
