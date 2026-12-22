// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/tasks/internal/dbtest"
	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

func TestActivityPair(t *testing.T) {
	t.Run("shards", func(t *testing.T) {
		// One file manager owns each open encrypted shard. A second manager
		// has a separate view of the file until the first closes it.
		m, err := storepkg.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		st := newFileStore(m)
		t.Cleanup(func() { _ = st.close() })
		exerciseActivityPair(t, func() *store { return st })
	})
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		exerciseActivityPair(t, func() *store {
			st, err := newSharedStore(t.Context(), open())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.close() })
			return st
		})
	})
}

func exerciseActivityPair(t *testing.T, open func() *store) {
	t.Helper()
	const left, right = "lane", "lane-old"
	view := func(org string) View {
		st := open()
		en := newEngine(st)
		t.Cleanup(en.actNotify.Close)
		return View{en: en.As(Org(org))}
	}
	a, b, other := view("acme"), view("acme"), view("unrelated")
	for _, v := range []View{a, other} {
		for _, ns := range []string{left, right} {
			if err := v.RegisterNamespace(Namespace{NamespaceInfo: NamespaceInfo{Name: ns}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, ns := range []string{left, right} {
		if _, ok, err := b.en.DescribeNamespace(ns); err != nil || !ok {
			t.Fatalf("second engine cannot read lane %s: ok=%t err=%v", ns, ok, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	opts := func(id string) StartActivityOptions {
		return StartActivityOptions{ActivityID: id, RequestID: id, RunID: id, Type: TypeRef{Name: "echo"}, TaskQueue: "q", Identity: "owner"}
	}
	for i := range 24 {
		id := fmt.Sprintf("new-%03d", i)
		start := make(chan struct{})
		results := make(chan error, 2)
		submit := func(v View, primary, alt string) {
			<-start
			_, err := v.StartActivityInPair(ctx, primary, alt, opts(id))
			results <- err
		}
		go submit(a, left, right)
		go submit(b, right, left)
		close(start)
		var accepted, conflicts int
		for range 2 {
			switch err := <-results; {
			case err == nil:
				accepted++
			case errors.Is(err, ErrActivityInPeer):
				conflicts++
			default:
				t.Fatalf("%s unexpected start error: %v", id, err)
			}
		}
		if accepted != 1 || conflicts != 1 {
			t.Fatalf("%s accepted %d, conflicts %d", id, accepted, conflicts)
		}
		_, l, le := b.DescribeActivity(left, id, id)
		_, r, re := a.DescribeActivity(right, id, id)
		if le != nil || re != nil || l == r {
			t.Fatalf("%s left %t (%v), right %t (%v)", id, l, le, r, re)
		}
		winner, loser := left, right
		if r {
			winner, loser = loser, winner
		}
		retry := opts(id)
		retry.Identity = "must-not-replace"
		row, err := b.StartActivityInPair(ctx, winner, loser, retry)
		if err != nil || row == nil || row.Identity != "owner" {
			t.Fatalf("%s same-lane replay changed the winner: %v", id, err)
		}
		if _, err := other.StartActivityInPair(ctx, loser, winner, opts(id)); err != nil {
			t.Fatalf("%s blocked another tenant: %v", id, err)
		}
	}
	// A finished activity is still the original execution. Replaying on the
	// alternate lane must not create a fresh attempt after a cancellation.
	const ended = "ended"
	if _, err := a.StartActivityInPair(ctx, left, right, opts(ended)); err != nil {
		t.Fatal(err)
	}
	if err := a.en.CancelActivity(left, ended, ended, "finished test", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.StartActivityInPair(ctx, right, left, opts(ended)); !errors.Is(err, ErrActivityInPeer) {
		t.Fatalf("alternate start after cancellation: %v", err)
	}
	if row, err := b.StartActivityInPair(ctx, left, right, opts(ended)); err != nil || row == nil || row.Status != activityStateCanceled {
		t.Fatalf("same-lane retry after cancellation: row=%v err=%v", row, err)
	}
	bad := opts("bad")
	bad.RunID = "other"
	for _, tc := range []struct {
		alt string
		in  StartActivityOptions
	}{{left, opts("same")}, {"", opts("no-peer")}, {right, bad}, {right, opts("a/b")}} {
		if _, err := a.StartActivityInPair(ctx, left, tc.alt, tc.in); err == nil {
			t.Fatal("invalid pair accepted")
		}
	}
	stopped, stop := context.WithCancel(ctx)
	stop()
	if _, err := a.StartActivityInPair(stopped, left, right, opts("stop")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled start returned %v", err)
	}
	if _, ok, err := b.DescribeActivity(left, "stop", "stop"); ok || err != nil {
		t.Fatalf("canceled start persisted=%v, err=%v", ok, err)
	}
}
