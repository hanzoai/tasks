// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// start puts one job on the gpu queue with a bounded retry, a lease and timeouts.
func start(t *testing.T, en *engine, ns, id string) {
	t.Helper()
	if _, err := en.StartActivity(ns, id, id, TypeRef{Name: "studio.render"}, "gpu", map[string]any{"prompt": 1},
		&RetryPolicy{MaximumAttempts: 3}, "", "168h", "4h", "1h", "", ""); err != nil {
		t.Fatalf("start %s: %v", id, err)
	}
}

// A start never replaces work: a queued job or a claimed one answers
// ErrActivityExists and is left exactly as it was.
func TestStart_NeverReplacesWork(t *testing.T) {
	en, ns := engineFixture(t)
	start(t, en, ns, "job")
	if _, err := en.StartActivity(ns, "job", "job", TypeRef{Name: "studio.render"}, "gpu", nil, nil, "", "", "", "", "", ""); !errors.Is(err, ErrActivityExists) {
		t.Fatalf("a second start of a queued job: %v, want ErrActivityExists", err)
	}
	claimed, ok, err := en.ClaimNextActivity(ns, "gpu", "dgx", 0)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err := en.StartActivity(ns, "job", "job", TypeRef{Name: "studio.render"}, "gpu", nil, nil, "", "", "", "", "", ""); !errors.Is(err, ErrActivityExists) {
		t.Fatalf("a start over a claimed job: %v, want ErrActivityExists", err)
	}
	now, _, _ := en.DescribeActivity(ns, "job", "job")
	if now.Status != activityStateStarted || now.Identity != "dgx" || now.LeaseExpiry != claimed.LeaseExpiry || now.Input == nil {
		t.Fatalf("the claimed job moved: %+v", now)
	}
}

// A retry carrying the original start's request id still answers the job it made.
func TestStart_SameRequestAnswersTheJob(t *testing.T) {
	en, ns := engineFixture(t)
	a, err := en.StartActivity(ns, "job", "job", TypeRef{Name: "echo"}, "gpu", nil, nil, "", "", "", "", "", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := en.StartActivity(ns, "job", "job", TypeRef{Name: "echo"}, "gpu", nil, nil, "", "", "", "", "", "req-1")
	if err != nil || b.StartTime != a.StartTime {
		t.Fatalf("a retried start: %+v %v", b, err)
	}
}

// What is not work may be replaced: a finished job's id is reused, and a worker
// rewrites its presence record (started by heartbeat, never claimed) to
// re-register.
func TestStart_ReplacesWhatIsNotWork(t *testing.T) {
	en, ns := engineFixture(t)
	start(t, en, ns, "job")
	if err := en.CompleteActivity(ns, "job", "job", "done", "dgx"); err != nil {
		t.Fatal(err)
	}
	start(t, en, ns, "job")
	if a, _, _ := en.DescribeActivity(ns, "job", "job"); a.Status != activityStateScheduled {
		t.Fatalf("a finished id did not start again: %s", a.Status)
	}

	if _, err := en.StartActivity(ns, "dgx", "dgx", TypeRef{Name: "fleet.worker"}, "fleet", map[string]any{"v": 1}, nil, "", "", "", "120s", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := en.HeartbeatActivity(ns, "dgx", "dgx", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := en.StartActivity(ns, "dgx", "dgx", TypeRef{Name: "fleet.worker"}, "fleet", map[string]any{"v": 2}, nil, "", "", "", "120s", "", ""); err != nil {
		t.Fatalf("a worker re-registering its presence: %v", err)
	}
	if a, _, _ := en.DescribeActivity(ns, "dgx", "dgx"); fmt.Sprint(a.Input) != "map[v:2]" {
		t.Fatalf("presence after re-register: %v", a.Input)
	}
}

// Concurrent starts of one id make one job: one is created, every other is
// refused, and the record is written once.
func TestStart_ConcurrentStartsMakeOneJob(t *testing.T) {
	en, ns := engineFixture(t)
	var made, refused atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := en.StartActivity(ns, "job", "job", TypeRef{Name: "studio.render"}, "gpu", nil, nil, "", "", "", "", "", "")
			switch {
			case err == nil:
				made.Add(1)
			case errors.Is(err, ErrActivityExists):
				refused.Add(1)
			}
		}()
	}
	wg.Wait()
	if made.Load() != 1 || refused.Load() != 31 {
		t.Fatalf("%d made, %d refused; want 1 and 31", made.Load(), refused.Load())
	}
	events, _, err := en.GetActivityHistory(ns, "job", "job", 0, 100, false)
	if err != nil || len(events) != 1 {
		t.Fatalf("history %d events (%v), want one SCHEDULED", len(events), err)
	}
}

// Release is a compare-and-swap from claimed-by-identity back to scheduled: the
// attempt count, the attempt bound, the input and every timeout survive, the claim
// is cleared, and another worker can claim it next.
func TestRelease_HandsAClaimBack(t *testing.T) {
	en, ns := engineFixture(t)
	start(t, en, ns, "job")
	if _, _, err := en.ClaimNextActivity(ns, "gpu", "dgx", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := en.ReleaseActivity(ns, "job", "job", "evo"); !errors.Is(err, ErrNotClaimant) {
		t.Fatalf("a release by another worker: %v, want ErrNotClaimant", err)
	}
	a, err := en.ReleaseActivity(ns, "job", "job", "dgx")
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if a.Status != activityStateScheduled || a.Identity != "" || a.LeaseExpiry != "" {
		t.Fatalf("released job: %+v", a)
	}
	if a.Attempt != 1 || a.MaximumAttempts != 3 || a.ScheduleToStartTimeout != "168h" || a.StartToCloseTimeout != "4h" ||
		a.HeartbeatTimeout != "1h" || a.Input == nil || a.RetryPolicy == nil || a.RetryPolicy.MaximumAttempts != 3 {
		t.Fatalf("a release changed the job's budget: %+v", a)
	}
	if _, err := en.ReleaseActivity(ns, "job", "job", "dgx"); !errors.Is(err, ErrNotClaimant) {
		t.Fatalf("a release of a queued job: %v, want ErrNotClaimant", err)
	}
	b, ok, err := en.ClaimNextActivity(ns, "gpu", "evo", 0)
	if err != nil || !ok || b.Identity != "evo" || b.Attempt != 1 {
		t.Fatalf("claim after release: %+v %v %v", b, ok, err)
	}
	if err := en.CompleteActivity(ns, "job", "job", "ok", "evo"); err != nil {
		t.Fatal(err)
	}
	if _, err := en.ReleaseActivity(ns, "job", "job", "evo"); err == nil || errors.Is(err, ErrNotClaimant) {
		t.Fatalf("a release of a finished job: %v, want the terminal refusal", err)
	}
	if _, err := en.ReleaseActivity(ns, "nope", "nope", "evo"); err == nil {
		t.Fatal("a release of an unknown job was answered")
	}
}

// A release racing a completion never resurrects the completed job.
func TestRelease_NeverResurrectsACompletion(t *testing.T) {
	en, ns := engineFixture(t)
	for i := range 200 {
		id := fmt.Sprintf("job-%d", i)
		start(t, en, ns, id)
		if _, ok, err := en.claimOne(ns, id, id, "dgx", 0); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", id, ok, err)
		}
		var wg sync.WaitGroup
		var completed atomic.Bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			if en.CompleteActivity(ns, id, id, "ok", "dgx") == nil {
				completed.Store(true)
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = en.ReleaseActivity(ns, id, id, "dgx")
		}()
		wg.Wait()
		a, _, _ := en.DescribeActivity(ns, id, id)
		if completed.Load() && a.Status != activityStateCompleted {
			t.Fatalf("%s was completed and then released back to %s", id, a.Status)
		}
	}
}

// Release over HTTP, on the activity route family the fleet already uses.
func TestRelease_HTTP(t *testing.T) {
	_, h := httpFixture(t)
	base := "/v1/tasks/namespaces/default/activities"
	if code, _ := httpDo(t, h, "POST", base, map[string]any{
		"activityId": "job", "runId": "job", "activityType": map[string]any{"name": "studio.render"},
		"taskQueue": "gpu", "retryPolicy": map[string]any{"maximumAttempts": 2},
	}); code != 200 {
		t.Fatalf("start: %d", code)
	}
	if code, _ := httpDo(t, h, "POST", base, map[string]any{
		"activityId": "job", "runId": "job", "activityType": map[string]any{"name": "studio.render"}, "taskQueue": "gpu",
	}); code != 409 {
		t.Fatalf("a second start of a queued job: %d, want 409", code)
	}
	if code, _ := httpDo(t, h, "POST", base+"/claim", map[string]any{"taskQueue": "gpu", "identity": "dgx", "leaseSeconds": 60}); code != 200 {
		t.Fatalf("claim: %d", code)
	}
	if code, _ := httpDo(t, h, "POST", base+"/job/job/release", map[string]any{}); code != 400 {
		t.Fatalf("a release with no identity: %d, want 400", code)
	}
	if code, _ := httpDo(t, h, "POST", base+"/job/job/release", map[string]any{"identity": "evo"}); code != 409 {
		t.Fatalf("a release by another worker: %d, want 409", code)
	}
	code, out := httpDo(t, h, "POST", base+"/job/job/release", map[string]any{"identity": "dgx"})
	if code != 200 || out["status"] != activityStateScheduled || out["attempt"] != float64(1) || out["maximumAttempts"] != float64(2) {
		t.Fatalf("release: %d %v", code, out)
	}
	if code, _ := httpDo(t, h, "POST", base+"/nope/nope/release", map[string]any{"identity": "dgx"}); code != 404 {
		t.Fatalf("a release of an unknown job: %d, want 404", code)
	}
	if code, _ := httpDo(t, h, "POST", base+"/job/job/cancel", map[string]any{}); code != 200 {
		t.Fatalf("cancel: %d", code)
	}
	if code, _ := httpDo(t, h, "POST", base+"/job/job/release", map[string]any{"identity": "dgx"}); code != 409 {
		t.Fatalf("a release of a cancelled job: %d, want 409", code)
	}
}
