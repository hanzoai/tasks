// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	storepkg "hanzo.ai/tasks/pkg/tasks/store"
)

// A change of a run's state is several rows: its record, an event of its history, the
// claim on its next decision. A step writes them together or not at all, so a write
// that fails leaves the run as it was and the change can be made again. What must not
// happen before the rows are there (handing work to a worker, telling the live feed)
// waits until they are.

// step is a change of state being made: the store its engine sees. Reads see what the
// step has written so far.
type step struct {
	backend
	cells map[string]*cell
	order []string // the keys written, first write first
	after []func()
	owed  []runRef // the runs it hands work of to a worker
}

// runRef names one run of a tenant.
type runRef struct{ ns, wf, run string }

// cell is one row as the step has it: read once, or written (dirty). A nil value is a
// row that is not there.
type cell struct {
	value []byte
	dirty bool
}

func (s *step) get(ctx context.Context, p Principal, key string) ([]byte, bool, error) {
	c, ok := s.cells[key]
	if !ok {
		v, found, err := s.backend.get(ctx, p, key)
		if err != nil {
			return nil, false, err
		}
		c = &cell{}
		if found {
			c.value = v
		}
		s.cells[key] = c
	}
	return c.value, c.value != nil, nil
}

func (s *step) set(key string, value []byte) {
	c := s.cells[key]
	if c == nil {
		c = &cell{}
		s.cells[key] = c
	}
	if !c.dirty {
		s.order = append(s.order, key)
	}
	c.value, c.dirty = value, true
}

func (s *step) put(_ context.Context, _ Principal, key string, value []byte) error {
	s.set(key, value)
	return nil
}

func (s *step) del(_ context.Context, _ Principal, key string) error {
	s.set(key, nil)
	return nil
}

func (s *step) list(ctx context.Context, p Principal, prefix string, fn func(key string, body []byte) error) error {
	rows := map[string][]byte{}
	if err := s.backend.list(ctx, p, prefix, func(key string, body []byte) error {
		rows[key] = append([]byte(nil), body...)
		return nil
	}); err != nil {
		return err
	}
	for _, key := range s.order {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if v := s.cells[key].value; v != nil {
			rows[key] = v
		} else {
			delete(rows, key)
		}
	}
	keys := make([]string, 0, len(rows))
	for key := range rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := fn(key, rows[key]); err != nil {
			return err
		}
	}
	return nil
}

// commit writes everything the step changed, as one.
func (s *step) commit(st *store) error {
	var puts []storepkg.Row
	var dels []string
	for _, key := range s.order {
		if v := s.cells[key].value; v != nil {
			puts = append(puts, storepkg.Row{Key: key, Value: v})
		} else {
			dels = append(dels, key)
		}
	}
	if len(puts)+len(dels) == 0 {
		return nil
	}
	return st.write(puts, dels)
}

// atomically makes one change of state: fn works on an engine whose writes are kept
// until it returns and then land together. An error from fn writes nothing. Inside a
// step it joins that step. Caller holds the locks of the runs fn changes.
//
// A fault leaves it open whether the change landed: the reply is what was lost. The
// runs it would have handed work of to a worker are repaired.
func (e *engine) atomically(fn func(e *engine) error) error {
	if e.step != nil {
		return fn(e)
	}
	owed, err := e.attempt(fn)
	for _, r := range owed {
		e.repair(r.ns, r.wf, r.run, nil)
	}
	return err
}

// attempt is atomically for a caller that settles a fault itself: owed is the runs to
// repair when the change may have landed without its work being handed out.
func (e *engine) attempt(fn func(e *engine) error) (owed []runRef, err error) {
	s := &step{backend: e.store.be, cells: map[string]*cell{}}
	in := e.view(&store{be: s, mgr: e.store.mgr, shared: e.store.shared, principal: e.store.principal}, e.principal)
	in.step, in.base = s, e
	if err := fn(in); err != nil {
		return nil, err
	}
	if err := s.commit(e.store); err != nil {
		return s.owed, err
	}
	for _, f := range s.after {
		f()
	}
	return nil, nil
}

// handOut runs fn, which gives work of a run to a worker, once that work is written.
func (e *engine) handOut(ns, wf, run string, fn func(d *dispatcher)) {
	if r := (runRef{ns, wf, run}); e.step != nil && !slices.Contains(e.step.owed, r) {
		e.step.owed = append(e.step.owed, r)
	}
	e.then(func(e *engine) {
		if e.disp != nil {
			fn(e.disp)
		}
	})
}

// then runs fn once what this engine has written is in the store: at the end of the
// step, or now when there is none. fn gets the engine outside the step.
func (e *engine) then(fn func(e *engine)) {
	if e.step == nil {
		fn(e)
		return
	}
	base := e.base
	e.step.after = append(e.step.after, func() { fn(base) })
}

// fault is an error of the store itself: it did not answer, or refused for the moment.
// The same call may succeed later, unlike one that the state of a run rules out.
type fault struct{ error }

func (f fault) Unwrap() error { return f.error }

func faulted(err error) error {
	if err == nil || isFault(err) {
		return err
	}
	return fault{err}
}

func isFault(err error) bool {
	var f fault
	return errors.As(err, &f)
}

// The pauses between attempts at repairing a run.
const (
	repairFirst = 100 * time.Millisecond
	repairMax   = 30 * time.Second
)

// repair finishes a step of a run that ended in a fault, once the store answers again.
// The step may have landed or not, so it is made again (apply, which changes nothing in
// a run that has moved on; nil when there is nothing to make again), and then whatever
// this engine owes of the run and no worker holds is handed out.
func (e *engine) repair(ns, wf, run string, apply func() error) {
	self := e.cl.self()
	others := func(owner string) bool { return owner != self }
	go func() {
		for wait := repairFirst; ; wait = min(2*wait, repairMax) {
			select {
			case <-e.quit:
				return
			case <-time.After(wait):
			}
			if apply != nil {
				if isFault(apply()) {
					continue
				}
				apply = nil
			}
			if _, err := e.recoverRun(ns, wf, run, others); !isFault(err) {
				return
			}
		}
	}()
}
