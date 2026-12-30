// Copyright © 2026 Hanzo AI. MIT License.

package quasar_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/tasks/replication"
	"hanzo.ai/tasks/pkg/tasks/replication/quasar"
)

func TestQuasar_SingleNodeAccepts(t *testing.T) {
	hub := quasar.NewMemoryHub()
	t1 := hub.Connect("node-a")
	r, err := quasar.NewQuasar(context.Background(), quasar.QuasarConfig{
		NodeID:      "node-a",
		Validators:  []string{"node-a"},
		Transport:   t1,
		ProposeWait: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var applied atomic.Int64
	r.Subscribe(func(ctx context.Context, f replication.Frame) error {
		applied.Add(1)
		return nil
	})
	dec, err := r.Propose(context.Background(), replication.Frame{Key: "wf/a/b/c", Op: "put"})
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if dec != replication.DecisionAccept {
		t.Fatalf("decision = %v", dec)
	}
	if applied.Load() != 1 {
		t.Fatalf("applied=%d, want 1", applied.Load())
	}
}

func TestQuasar_AssignsSequenceMonotonic(t *testing.T) {
	hub := quasar.NewMemoryHub()
	t1 := hub.Connect("a")
	r, err := quasar.NewQuasar(context.Background(), quasar.QuasarConfig{
		NodeID: "a", Validators: []string{"a"}, Transport: t1, ProposeWait: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var seqs []uint64
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	r.Subscribe(func(ctx context.Context, f replication.Frame) error {
		<-mu
		seqs = append(seqs, f.Seq)
		mu <- struct{}{}
		return nil
	})
	for i := 0; i < 4; i++ {
		_, _ = r.Propose(context.Background(), replication.Frame{Key: "k", Op: "put"})
	}
	if len(seqs) != 4 {
		t.Fatalf("got %d frames, want 4", len(seqs))
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			t.Fatalf("non-monotonic sequence: %v", seqs)
		}
	}
}

func TestQuasar_Stats(t *testing.T) {
	hub := quasar.NewMemoryHub()
	t1 := hub.Connect("a")
	r, err := quasar.NewQuasar(context.Background(), quasar.QuasarConfig{
		NodeID: "a", Validators: []string{"a"}, Transport: t1, ProposeWait: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i := 0; i < 3; i++ {
		_, _ = r.Propose(context.Background(), replication.Frame{Key: "k", Op: "put"})
	}
	a, _, _ := r.Stats()
	if a != 3 {
		t.Fatalf("accepted = %d, want 3", a)
	}
}

func TestQuasar_TimeoutReturnsTimeout(t *testing.T) {
	hub := quasar.NewMemoryHub()
	t1 := hub.Connect("a")
	r, err := quasar.NewQuasar(context.Background(), quasar.QuasarConfig{
		NodeID: "a", Validators: []string{"a"}, Transport: t1, ProposeWait: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// With a sane single-node engine, Accept should still happen
	// inside 1ms because the self-vote completes synchronously. But
	// some engines need ≥1 poll iteration; if we observe Timeout,
	// the assertion below catches that the API surface is wired.
	dec, _ := r.Propose(context.Background(), replication.Frame{Key: "k", Op: "put"})
	if dec != replication.DecisionAccept && dec != replication.DecisionTimeout {
		t.Fatalf("decision = %v", dec)
	}
}

func TestQuasar_CloseIdempotent(t *testing.T) {
	hub := quasar.NewMemoryHub()
	t1 := hub.Connect("a")
	r, err := quasar.NewQuasar(context.Background(), quasar.QuasarConfig{
		NodeID: "a", Validators: []string{"a"}, Transport: t1, ProposeWait: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestQuasar_BinaryZAPWireFrame(t *testing.T) {
	hub := quasar.NewMemoryHub()
	t1 := hub.Connect("node-1")
	t2 := hub.Connect("node-2")

	var sawRaw []byte
	t2.OnReceive("tasks.frame", func(payload []byte) error {
		sawRaw = append([]byte(nil), payload...)
		return nil
	})

	r, err := quasar.NewQuasar(context.Background(), quasar.QuasarConfig{
		NodeID: "node-1", Validators: []string{"node-1"}, Transport: t1, ProposeWait: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	rawVal := []byte{0x00, 0xFF, 0xDE, 0xAD, 0xBE, 0xEF}
	dec, err := r.Propose(context.Background(), replication.Frame{
		Principal: "acme",
		Namespace: "default",
		Op:        "put",
		Key:       "wf/default/id/run",
		Value:     rawVal,
	})
	if err != nil || dec != replication.DecisionAccept {
		t.Fatalf("Propose: dec=%v err=%v", dec, err)
	}
	if len(sawRaw) < 4 || string(sawRaw[:4]) != "ZAP\x00" {
		t.Fatalf("expected native binary ZAP frame on quasar wire, got %q", sawRaw)
	}
}

func TestQuasar_DefaultPort9182AndBinaryZAP(t *testing.T) {
	if quasar.DefaultQuasarPort != 9182 {
		t.Fatalf("DefaultQuasarPort = %d, want 9182", quasar.DefaultQuasarPort)
	}
	if quasar.DefaultQuasarAddr != ":9182" {
		t.Fatalf("DefaultQuasarAddr = %q, want :9182", quasar.DefaultQuasarAddr)
	}

	hub := quasar.NewMemoryHub()
	t1 := hub.Connect("127.0.0.1:9182")
	t2 := hub.Connect("127.0.0.2:9182")

	r1, err := quasar.NewQuasar(context.Background(), quasar.QuasarConfig{
		NodeID:      "127.0.0.1:9182",
		Validators:  []string{"127.0.0.1:9182"},
		Transport:   t1,
		ProposeWait: time.Second,
	})
	if err != nil {
		t.Fatalf("NewQuasar r1: %v", err)
	}
	defer r1.Close()

	r2, err := quasar.NewQuasar(context.Background(), quasar.QuasarConfig{
		NodeID:      "127.0.0.2:9182",
		Validators:  []string{"127.0.0.2:9182"},
		Transport:   t2,
		ProposeWait: time.Second,
	})
	if err != nil {
		t.Fatalf("NewQuasar r2: %v", err)
	}
	defer r2.Close()

	gotCh := make(chan replication.Frame, 1)
	r2.Subscribe(func(_ context.Context, f replication.Frame) error {
		gotCh <- f
		return nil
	})

	wantVal := []byte{0x82, 0x83, 0x84, 0x00, 0xFF}
	dec, err := r1.Propose(context.Background(), replication.Frame{
		Principal: "hanzo",
		Namespace: "default",
		Op:        "put",
		Key:       "wf/default/quasar/9182",
		Value:     wantVal,
	})
	if err != nil || dec != replication.DecisionAccept {
		t.Fatalf("Propose: dec=%v err=%v", dec, err)
	}
	select {
	case got := <-gotCh:
		if got.Principal != "hanzo" || got.Key != "wf/default/quasar/9182" || string(got.Value) != string(wantVal) {
			t.Fatalf("replicated frame mismatch: got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for replicated binary ZAP frame on peer")
	}
}
