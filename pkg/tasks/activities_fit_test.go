// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/tasks/internal/dbtest"
	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// eachStore runs body on an engine over files and on one over every shared database.
func eachStore(t *testing.T, body func(t *testing.T, en *engine)) {
	t.Run("files", func(t *testing.T) {
		en, _ := engineFixture(t)
		body(t, en)
	})
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		st, err := newSharedStore(context.Background(), open())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.close() })
		en := newEngine(st)
		t.Cleanup(en.actNotify.Close)
		regDefaultNS(t, en)
		body(t, en)
	})
}

func send(t *testing.T, en *engine, id, typ string) {
	t.Helper()
	if _, err := en.StartActivity("default", id, id, TypeRef{Name: typ}, "gpu", nil, nil, "", "", "", "", "", ""); err != nil {
		t.Fatalf("start %s: %v", id, err)
	}
}

// only is a worker that runs one type of job.
func only(typ string) func(*StandaloneActivity) bool {
	return func(a *StandaloneActivity) bool { return a.Type.Name == typ }
}

// A job a worker cannot take stays as it was: nothing is written to it, a worker that
// can take it has it at once, and the jobs behind it are not held up by it.
func TestAJobThatDoesNotFitIsPassedOverUntouched(t *testing.T) {
	eachStore(t, func(t *testing.T, en *engine) {
		ctx := context.Background()
		send(t, en, "first", "cuda")
		send(t, en, "second", "metal")
		before, _, err := en.DescribeActivity("default", "first", "first")
		if err != nil {
			t.Fatal(err)
		}

		mac, ok, err := en.ClaimFittingActivityWait(ctx, "default", "gpu", "mac", 0, 0, only("metal"))
		if err != nil || !ok || mac.Execution.WorkflowId != "second" {
			t.Fatalf("the metal worker got %+v, %v, %v", mac, ok, err)
		}
		for range 5 {
			if a, ok, err := en.ClaimFittingActivityWait(ctx, "default", "gpu", "mac", 0, 0, only("metal")); ok || err != nil {
				t.Fatalf("the metal worker was handed %+v, %v", a, err)
			}
		}
		after, _, err := en.DescribeActivity("default", "first", "first")
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != before.Status || after.HistoryLength != before.HistoryLength || after.DeferCount != 0 || after.NotBefore != "" || after.LeaseEpoch != before.LeaseEpoch {
			t.Fatalf("a job nobody took changed from %+v to %+v", before, after)
		}
		got, ok, err := en.ClaimFittingActivityWait(ctx, "default", "gpu", "dgx", 0, 0, only("cuda"))
		if err != nil || !ok || got.Execution.WorkflowId != "first" || got.LeaseToken == "" {
			t.Fatalf("the cuda worker got %+v, %v, %v", got, ok, err)
		}
	})
}

// Work wakes one waiting worker. When that one cannot take it, the wakeup goes on to
// the next, so the worker that can has it without waiting for its next look.
func TestAWakeupReachesTheWorkerTheJobFits(t *testing.T) {
	eachStore(t, func(t *testing.T, en *engine) {
		var asked atomic.Int64
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		defer func() { cancel(); wg.Wait() }()
		wait := func(name string, fits func(*StandaloneActivity) bool) <-chan *StandaloneActivity {
			got := make(chan *StandaloneActivity, 1)
			had := en.actNotify.WaiterCount()
			wg.Go(func() {
				a, _, _ := en.ClaimFittingActivityWait(ctx, "default", "gpu", name, 0, 30*time.Second, fits)
				got <- a
			})
			for en.actNotify.WaiterCount() == had {
				time.Sleep(time.Millisecond)
			}
			return got
		}
		// The workers that cannot take it wait longest, so they are woken first.
		const macs = 4
		for i := range macs {
			wait(fmt.Sprint("mac", i), func(a *StandaloneActivity) bool { asked.Add(1); return a.Type.Name == "metal" })
		}
		dgx := wait("dgx", only("cuda"))
		time.Sleep(100 * time.Millisecond)

		start := time.Now()
		send(t, en, "job", "cuda")
		select {
		case a := <-dgx:
			if a == nil || a.Execution.WorkflowId != "job" {
				t.Fatalf("dgx got %+v", a)
			}
			t.Logf("dgx had the job after %v", time.Since(start))
		case <-time.After(5 * time.Second):
			t.Fatal("the job waited while a worker that could take it slept")
		}

		// Nobody can take the next one: each worker looks, and then they rest.
		asked.Store(0)
		send(t, en, "nobody", "rocm")
		for end := time.Now().Add(5 * time.Second); asked.Load() < macs && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond)
		settled := asked.Load()
		if settled < macs {
			t.Fatalf("%d of %d waiting workers were asked", settled, macs)
		}
		if en.cl.shared() && en.isSharedWithoutHealthyListen() {
			return // without a listener workers look again once a second, by design
		}
		time.Sleep(500 * time.Millisecond)
		if n := asked.Load(); n != settled || n > 2*macs {
			t.Fatalf("workers that can take nothing keep waking each other: asked %d times, then %d", settled, n)
		}
	})
}

// Two workers who both fit never have the same job, and every job is had.
func TestFittingClaimsNeverShareAJob(t *testing.T) {
	eachStore(t, func(t *testing.T, en *engine) {
		const jobs = 24
		for i := range jobs {
			send(t, en, fmt.Sprintf("job-%02d", i), "cuda")
		}
		var mu sync.Mutex
		had := map[string]string{}
		var wg sync.WaitGroup
		for w := range 4 {
			wg.Go(func() {
				name := fmt.Sprint("dgx", w)
				for {
					a, ok, err := en.ClaimFittingActivityWait(context.Background(), "default", "gpu", name, 0, 0, only("cuda"))
					if err != nil {
						t.Error(err)
						return
					}
					if !ok {
						return
					}
					mu.Lock()
					if other, twice := had[a.Execution.WorkflowId]; twice {
						t.Errorf("%s was handed to %s and to %s", a.Execution.WorkflowId, other, name)
					}
					had[a.Execution.WorkflowId] = name
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if len(had) != jobs {
			t.Fatalf("%d of %d jobs were handed out", len(had), jobs)
		}
	})
}

// A job whose worker went away is ready again for a worker it fits.
func TestAnAbandonedJobIsOfferedToAWorkerItFits(t *testing.T) {
	eachStore(t, func(t *testing.T, en *engine) {
		ctx := context.Background()
		send(t, en, "job", "cuda")
		if _, ok, err := en.ClaimFittingActivityWait(ctx, "default", "gpu", "gone", time.Second, 0, only("cuda")); !ok || err != nil {
			t.Fatal(ok, err)
		}
		a, ok, err := en.ClaimFittingActivityWait(ctx, "default", "gpu", "dgx", 0, 5*time.Second, only("cuda"))
		if err != nil || !ok || a.Identity != "dgx" || a.LeaseEpoch != 2 {
			t.Fatalf("after its lease the job went to %+v, %v, %v", a, ok, err)
		}
	})
}

// However many jobs a worker cannot take stand in front, it has the one that fits, and
// it is asked about each of the others once.
func TestAJobThatFitsIsFoundBehindManyThatDoNot(t *testing.T) {
	eachStore(t, func(t *testing.T, en *engine) {
		const others = readyWindow + 44
		for i := range others {
			send(t, en, fmt.Sprintf("job-%03d", i), "cuda")
		}
		claim := func() (*StandaloneActivity, bool, int) {
			asked := 0
			a, ok, err := en.ClaimFittingActivityWait(context.Background(), "default", "gpu", "mac", 0, 0, func(a *StandaloneActivity) bool {
				asked++
				return a.Type.Name == "metal"
			})
			if err != nil {
				t.Fatal(err)
			}
			return a, ok, asked
		}
		if a, ok, asked := claim(); ok || asked != others {
			t.Fatalf("with nothing that fits: %+v, %v, asked about %d of %d", a, ok, asked, others)
		}
		send(t, en, "last", "metal")
		if a, ok, asked := claim(); !ok || a.Execution.WorkflowId != "last" || asked != others+1 {
			t.Fatalf("got %+v, %v, asked about %d of %d", a, ok, asked, others+1)
		}
	})
}

// looks counts how often a worker asks the store what is ready.
type looks struct {
	backend
	n int
}

func (l *looks) readyActivities(ctx context.Context, p Principal, ns, taskQueue string, limit int) ([]storepkg.ReadyActivity, int64, int64, error) {
	l.n++
	return l.backend.readyActivities(ctx, p, ns, taskQueue, limit)
}

func (l *looks) readyTenants(ctx context.Context, ns, taskQueue string) ([]storepkg.ReadyTenant, int64, int64, error) {
	l.n++
	return l.backend.readyTenants(ctx, ns, taskQueue)
}

// Without a listener a waiting worker looks again by itself, less and less often: in
// three seconds at 0, 0.25, 0.75, 1.75 and 2.75.
func TestAWaitWithoutAListenerLooksLessAndLessOften(t *testing.T) {
	const wait = 3 * time.Second
	for name, claim := range map[string]func(en *engine) (bool, error){
		"fitting": func(en *engine) (bool, error) {
			_, ok, err := en.ClaimFittingActivityWait(context.Background(), "default", "gpu", "mac", 0, wait, only("metal"))
			return ok, err
		},
		"fair": func(en *engine) (bool, error) {
			_, _, ok, err := en.ClaimNextActivityFair(context.Background(), "default", "empty", "mac", 0, wait)
			return ok, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
				pod, _ := podPair(t, open)
				if !pod.en.isSharedWithoutHealthyListen() {
					t.Fatal("this store has a listener")
				}
				pod.en.listenOnce.Do(func() {}) // and it gets none
				send(t, pod.en, "job", "cuda")
				l := &looks{backend: pod.en.store.be}
				pod.en.store.be = l
				if ok, err := claim(pod.en); ok || err != nil {
					t.Fatal(ok, err)
				}
				if l.n < 3 || l.n > 6 {
					t.Fatalf("%d looks in %v", l.n, wait)
				}
			})
		})
	}
}
