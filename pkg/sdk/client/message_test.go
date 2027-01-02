// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"encoding/binary"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"lux.network/zap"
)

func messages() []Message {
	at := time.Date(2026, 6, 1, 12, 0, 0, 5, time.UTC)
	info := WorkflowExecutionInfo{WorkflowID: "w", RunID: "r", WorkflowType: "T", StartTime: at, Status: WorkflowStatusRunning, HistoryLength: 3, TaskQueue: "q"}
	sched := Schedule{
		ID:     "s",
		Spec:   ScheduleSpec{Cron: []string{"@daily", ""}, Interval: time.Minute},
		Action: ScheduleAction{WorkflowType: "T", TaskQueue: "q", Input: []any{json.RawMessage(`"a"`), json.RawMessage(`9007199254740993`)}},
		Paused: true,
	}
	ns := Namespace{Info: NamespaceInfo{Name: "n", State: NamespaceStateRegistered, OwnerEmail: "a@b"}, Config: NamespaceConfig{Retention: time.Hour}}
	return []Message{
		&StartWorkflowRequest{Namespace: "n", WorkflowID: "w", WorkflowType: "T", TaskQueue: "q", Input: []byte(`[1]`), Memo: []byte(`{}`), SignalName: "s", SignalInput: []byte{0, 1}},
		&WorkflowRequest{Namespace: "n", WorkflowID: "w", RunID: "r", Name: "s", Input: []byte(`1`), Reason: "x", Identity: "i"},
		&WorkflowResponse{WorkflowID: "w", RunID: "r"},
		&info,
		&ListWorkflowsResponse{Executions: []WorkflowExecutionInfo{info, {WorkflowID: "w2"}}},
		&ScheduleRequest{Namespace: "n", ScheduleID: "s", Paused: true, Schedule: sched},
		&ListSchedulesResponse{Schedules: []Schedule{sched}},
		&ns,
		&ListNamespacesResponse{Namespaces: []Namespace{ns}},
		&RegisterNamespaceRequest{Name: "n", Description: "d", OwnerEmail: "e"},
		&CheckHealthResponse{Service: "tasks", Status: "ok"},
		&QueryResponse{Result: []byte(`{}`)},
		&NamespaceRequest{Namespace: "n"},
		&Subscription{ID: "ev-1"},
	}
}

func empty(m Message) Message { return reflect.New(reflect.TypeOf(m).Elem()).Interface().(Message) }

func TestMessageRoundTrip(t *testing.T) {
	t.Parallel()
	for _, in := range messages() {
		frame, err := Encode(in)
		if err != nil {
			t.Fatalf("%T: encode: %v", in, err)
		}
		out := empty(in)
		if err := Decode(frame, out); err != nil {
			t.Fatalf("%T: decode: %v", in, err)
		}
		if !reflect.DeepEqual(in, out) {
			t.Fatalf("%T: got %+v, want %+v", in, out, in)
		}
	}
}

func TestMessageTruncated(t *testing.T) {
	t.Parallel()
	for _, in := range messages() {
		frame, err := Encode(in)
		if err != nil {
			t.Fatal(err)
		}
		// Cut short with the header's size unchanged, then with the size
		// rewritten to match: neither may decode.
		for n := 0; n < len(frame); n++ {
			cut := append([]byte(nil), frame[:n]...)
			if err := Decode(cut, empty(in)); err == nil {
				t.Fatalf("%T: %d of %d bytes decoded", in, n, len(frame))
			}
		}
		cut := append([]byte(nil), frame[:len(frame)-1]...)
		binary.LittleEndian.PutUint32(cut[12:16], uint32(len(cut)))
		if err := Decode(cut, empty(in)); err == nil {
			t.Fatalf("%T: short last field decoded", in)
		}
	}
}

func TestMessageOversized(t *testing.T) {
	t.Parallel()
	frame, err := Encode(&Subscription{ID: "ev-1"})
	if err != nil {
		t.Fatal(err)
	}
	root := int(binary.LittleEndian.Uint32(frame[8:12]))
	for name, at := range map[string]int{"field count": root, "field length": root + 12} {
		bad := append([]byte(nil), frame...)
		binary.LittleEndian.PutUint32(bad[at:], 1<<31)
		if err := Decode(bad, &Subscription{}); err == nil {
			t.Fatalf("oversized %s decoded", name)
		}
	}

	// A command count the payload cannot hold is refused before it is
	// allocated.
	b := zap.NewBuilder(64)
	obj := b.StartObject(CommandsEnvelopeObjSize)
	obj.SetUint8(FieldCommandsVersion, CommandsVersionBinary)
	obj.SetBytes(FieldCommandsPayload, binary.LittleEndian.AppendUint32(nil, 1<<31))
	obj.FinishAsRoot()
	if _, err := DecodeCommandsBinary(b.FinishWithFlags(FlagNativeBinary)); err == nil {
		t.Fatal("oversized command count decoded")
	}
}

// widerSubscription is Subscription as a later version might send it.
type widerSubscription struct {
	ID    string
	Extra string
}

func (w *widerSubscription) Fields() []any { return []any{&w.ID, &w.Extra} }

func TestMessageUnknownAndMissingFields(t *testing.T) {
	t.Parallel()
	frame, err := Encode(&widerSubscription{ID: "ev-1", Extra: "new"})
	if err != nil {
		t.Fatal(err)
	}
	var old Subscription
	if err := Decode(frame, &old); err != nil || old.ID != "ev-1" {
		t.Fatalf("unknown field: %+v, %v", old, err)
	}
	if frame, err = Encode(&old); err != nil {
		t.Fatal(err)
	}
	var wide widerSubscription
	if err := Decode(frame, &wide); err != nil || wide.ID != "ev-1" || wide.Extra != "" {
		t.Fatalf("missing field: %+v, %v", wide, err)
	}
}

func TestDecodeRefusesJSON(t *testing.T) {
	t.Parallel()
	if err := Decode([]byte(`{"namespace":"default"}`), &NamespaceRequest{}); err == nil {
		t.Fatal("a JSON body decoded")
	}
}
