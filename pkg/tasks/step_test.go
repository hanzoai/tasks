// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/sdk/client"
	"hanzo.ai/tasks/pkg/tasks/internal/dbtest"
	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// unsure is a store whose next write fails: refused, so that nothing lands, or
// unanswered, so that it lands and the caller never hears.
type unsure struct {
	backend
	refuse, lose atomic.Bool
}

func (u *unsure) write(ctx context.Context, p Principal, puts []storepkg.Row, dels []string) error {
	if u.refuse.Swap(false) {
		return errors.New("the store refuses")
	}
	err := u.backend.write(ctx, p, puts, dels)
	if err == nil && u.lose.Swap(false) {
		return errors.New("the reply is lost")
	}
	return err
}

// settled waits until got is want and stays so: a repair that does too much is as wrong
// as one that does nothing.
func settled(t *testing.T, want string, got func() string) {
	t.Helper()
	var last string
	for end, same := time.Now().Add(10*time.Second), 0; time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if last = got(); last != want {
			same = 0
		} else if same++; same == 10 {
			return
		}
	}
	t.Fatalf("got  %s\nwant %s", last, want)
}

// A step of a run whose write fails is neither lost nor done twice, whether the write
// landed or not: the run ends where it would have without the failure.
func TestFailedWriteLosesNothing(t *testing.T) {
	dbtest.Engines(t, func(t *testing.T, open dbtest.Open) {
		for _, lands := range []bool{false, true} {
			t.Run(fmt.Sprintf("lands=%v", lands), func(t *testing.T) { checkFailedWrite(t, openShared(t, open), lands) })
		}
	})
	t.Run("files", func(t *testing.T) { checkFailedWrite(t, newStore(), true) })
}

func checkFailedWrite(t *testing.T, st *store, lands bool) {
	u := &unsure{backend: st.be}
	st.be = u
	en := newEngine(st)
	t.Cleanup(func() { close(en.quit) })
	if _, ok, _ := en.DescribeNamespace("default"); !ok {
		regDefaultNS(t, en)
	}
	sent := &captureSend{}
	en.disp.send = sent.fn
	for peer, kind := range map[string]taskKind{"wf": kindWorkflow, "act": kindActivity} {
		if _, err := en.disp.Subscribe(peer, "default", "tq", kind); err != nil {
			t.Fatal(err)
		}
	}
	fail := func() {
		if lands {
			u.lose.Store(true)
		} else {
			u.refuse.Store(true)
		}
	}
	id := fmt.Sprintf("wf-%v", lands)
	start := func() (*WorkflowExecution, error) {
		return en.StartWorkflowWithRequestID("default", id, "", TypeRef{Name: "W"}, "tq", nil, "request")
	}
	state := func(run string) string {
		return fmt.Sprintf("decisions=%d activities=%d scheduled=%d completed=%d",
			countDeliveries(sent, OpcodeDeliverWorkflowTask), countDeliveries(sent, OpcodeDeliverActivityTask),
			countEventType(t, en, id, run, evtActivityScheduled), countEventType(t, en, id, run, evtActivityCompleted))
	}

	// The start fails, and is asked for again with the same request id: one run.
	fail()
	if _, err := start(); !isFault(err) {
		t.Fatalf("a start whose write failed says %v", err)
	}
	wf, err := start()
	if err != nil {
		t.Fatal(err)
	}
	run := wf.Execution.RunId
	settled(t, "decisions=1 activities=0 scheduled=0 completed=0", func() string { return state(run) })

	// The worker's decision fails. What did not land is asked for again; what landed is
	// handed out.
	schedule := []client.WorkflowCommand{{Kind: 2, Seq: 0, ActivityType: "A", TaskQueue: "tq"}}
	decide := func() error { return en.decided(takeDecision(t, en, sent), schedule) }
	fail()
	if err := decide(); !isFault(err) {
		t.Fatalf("a decision whose write failed says %v", err)
	}
	decisions := 1
	if !lands {
		decisions = 2
		settled(t, "decisions=2 activities=0 scheduled=0 completed=0", func() string { return state(run) })
		if err := decide(); err != nil {
			t.Fatal(err)
		}
	}
	settled(t, fmt.Sprintf("decisions=%d activities=1 scheduled=1 completed=0", decisions), func() string { return state(run) })

	// The worker's result fails. The worker answers once, and the activity runs once.
	act := takeActivity(t, en, sent)
	fail()
	if err := en.completeWorkflowActivity("default", id, run, act.seq, act.epoch, []byte(`1`), nil); !isFault(err) {
		t.Fatalf("a result whose write failed says %v", err)
	}
	settled(t, fmt.Sprintf("decisions=%d activities=1 scheduled=1 completed=1", decisions+1), func() string { return state(run) })
}

// takeDecision is the worker answering the newest workflow task it was sent.
func takeDecision(t *testing.T, en *engine, sent *captureSend) *pendingWorkflowTask {
	t.Helper()
	var out *pendingWorkflowTask
	for _, c := range sent.snapshot() {
		if c.opcode != OpcodeDeliverWorkflowTask {
			continue
		}
		d, err := client.DecodeWorkflowTaskDelivery(c.body)
		if err != nil {
			t.Fatal(err)
		}
		if task, ok := en.disp.CompleteWorkflowTask(d.TaskToken); ok {
			out = task
		}
	}
	if out == nil {
		t.Fatal("no decision was asked for")
	}
	return out
}

// takeActivity is the worker answering the newest activity it was sent.
func takeActivity(t *testing.T, en *engine, sent *captureSend) *pendingActivityTask {
	t.Helper()
	var out *pendingActivityTask
	for _, c := range sent.snapshot() {
		if c.opcode != OpcodeDeliverActivityTask {
			continue
		}
		d, err := client.DecodeActivityTaskDelivery(c.body)
		if err != nil {
			t.Fatal(err)
		}
		if task, ok := en.disp.ResolveActivityToken(d.TaskToken); ok {
			out = task
		}
	}
	if out == nil {
		t.Fatal("no activity was handed out")
	}
	return out
}

// A step reads what it wrote, and nothing of it is in the store before its end or after
// an error.
func TestStepIsWholeOrNothing(t *testing.T) {
	en := newEngine(newStore())
	regDefaultNS(t, en)
	keys := func(e *engine) (out string) {
		_ = e.store.list("idem/default/", func(key string, body []byte) error {
			out += key[len("idem/default/"):] + "=" + string(body) + " "
			return nil
		})
		return out
	}
	for _, k := range []string{"a", "b"} {
		if err := en.store.put("idem/default/"+k, 1); err != nil {
			t.Fatal(err)
		}
	}
	told := 0
	change := func(fail error) error {
		return en.atomically(func(e *engine) error {
			_ = e.store.put("idem/default/b", 2)
			_ = e.store.put("idem/default/c", 3)
			_ = e.store.del("idem/default/a")
			e.then(func(*engine) { told++ })
			if got := keys(e); got != "b=2 c=3 " {
				t.Errorf("the step reads %q", got)
			}
			if got := keys(en); got != "a=1 b=1 " || told != 0 {
				t.Errorf("before its end the store holds %q and %d were told", got, told)
			}
			return fail
		})
	}
	if err := change(errors.New("no")); err == nil || keys(en) != "a=1 b=1 " || told != 0 {
		t.Fatalf("a step that failed left %q, told %d, said %v", keys(en), told, err)
	}
	if err := change(nil); err != nil || keys(en) != "b=2 c=3 " || told != 1 {
		t.Fatalf("a step left %q, told %d, said %v", keys(en), told, err)
	}
}
