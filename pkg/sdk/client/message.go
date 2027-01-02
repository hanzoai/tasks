// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"lux.network/zap"
)

// Message is the body of one typed ZAP request or response. Fields returns a
// pointer to each field in wire order; new fields go at the end.
//
// On the wire the root object holds 8-byte slots: the field count, then one
// slot per field. A reader skips slots it does not know and leaves fields the
// sender did not have at their zero value.
type Message interface{ Fields() []any }

// flagMessage marks a frame built by Encode, so a transport wraps it in the
// request envelope instead of sending it as a worker frame.
const flagMessage uint16 = 0x0004

// repeated is a field carried as length-prefixed items.
type repeated interface {
	encode() ([]byte, error)
	decode([]byte) error
}

// Encode returns m as a ZAP frame.
func Encode(m Message) ([]byte, error) {
	fields := m.Fields()
	b := zap.NewBuilder(256)
	obj := b.StartObject(8 * (len(fields) + 1))
	obj.SetUint32(0, uint32(len(fields)))
	for i, f := range fields {
		at := 8 * (i + 1)
		var err error
		switch v := f.(type) {
		case *string:
			setStringBytes(obj, at, *v)
		case *[]byte:
			obj.SetBytes(at, *v)
		case *bool:
			obj.SetBool(at, *v)
		case *int8:
			obj.SetInt8(at, *v)
		case *int64:
			obj.SetInt64(at, *v)
		case *time.Duration:
			obj.SetInt64(at, int64(*v))
		case *time.Time:
			if !v.IsZero() {
				obj.SetInt64(at, v.UnixNano())
			}
		case repeated:
			var p []byte
			p, err = v.encode()
			obj.SetBytes(at, p)
		case Message:
			var p []byte
			p, err = Encode(v)
			obj.SetBytes(at, p)
		default:
			err = fmt.Errorf("unsupported field type %T", f)
		}
		if err != nil {
			return nil, fmt.Errorf("tasks wire: encode %T: %w", m, err)
		}
	}
	obj.FinishAsRoot()
	return b.FinishWithFlags(flagMessage), nil
}

// Decode reads a frame built by Encode into m. The result does not alias data.
func Decode(data []byte, m Message) error {
	msg, err := zap.Parse(data)
	if err != nil {
		return fmt.Errorf("tasks wire: decode %T: %w", m, err)
	}
	if msg.Flags()&flagMessage == 0 {
		return fmt.Errorf("tasks wire: decode %T: not a typed message", m)
	}
	root, size := msg.Root(), len(msg.Bytes())
	if root.IsNull() || root.Offset() < 0 || root.Offset()+8 > size {
		return fmt.Errorf("tasks wire: decode %T: no root", m)
	}
	n := int(root.Uint32(0))
	if n > (size-root.Offset())/8-1 {
		return fmt.Errorf("tasks wire: decode %T: truncated", m)
	}
	for i, f := range m.Fields() {
		if i >= n {
			break
		}
		at := 8 * (i + 1)
		switch v := f.(type) {
		case *bool:
			*v = root.Bool(at)
		case *int8:
			*v = root.Int8(at)
		case *int64:
			*v = root.Int64(at)
		case *time.Duration:
			*v = time.Duration(root.Int64(at))
		case *time.Time:
			if ns := root.Int64(at); ns != 0 {
				*v = time.Unix(0, ns).UTC()
			}
		default:
			p := root.Bytes(at)
			if int(root.Uint32(at+4)) != len(p) {
				return fmt.Errorf("tasks wire: decode %T: field %d out of bounds", m, i)
			}
			if len(p) == 0 {
				continue
			}
			switch v := f.(type) {
			case *string:
				*v = string(p)
			case *[]byte:
				*v = append([]byte(nil), p...)
			case repeated:
				err = v.decode(p)
			case Message:
				err = Decode(p, v)
			default:
				err = fmt.Errorf("unsupported field type %T", f)
			}
			if err != nil {
				return fmt.Errorf("tasks wire: decode %T field %d: %w", m, i, err)
			}
		}
	}
	return nil
}

// isMessage reports whether body is a frame built by Encode.
func isMessage(body []byte) bool {
	return len(body) >= zap.HeaderSize && isFramedZAP(body) && binary.LittleEndian.Uint16(body[6:8])&flagMessage != 0
}

// stringList carries a []string.
type stringList struct{ v *[]string }

func (l stringList) encode() ([]byte, error) {
	var out []byte
	for _, s := range *l.v {
		out = appendStringU32(out, s)
	}
	return out, nil
}

func (l stringList) decode(p []byte) error {
	for len(p) > 0 {
		s, rest, err := readStringU32(p)
		if err != nil {
			return err
		}
		*l.v, p = append(*l.v, s), rest
	}
	return nil
}

// messageList carries a slice of messages.
type messageList[T any, P interface {
	*T
	Message
}] struct{ v *[]T }

func (l messageList[T, P]) encode() ([]byte, error) {
	var out []byte
	for i := range *l.v {
		p, err := Encode(P(&(*l.v)[i]))
		if err != nil {
			return nil, err
		}
		out = appendBytesU32(out, p)
	}
	return out, nil
}

func (l messageList[T, P]) decode(p []byte) error {
	for len(p) > 0 {
		item, rest, err := readBytesU32(p)
		if err != nil {
			return err
		}
		var v T
		if err := Decode(item, P(&v)); err != nil {
			return err
		}
		*l.v, p = append(*l.v, v), rest
	}
	return nil
}

// jsonArgs carries a schedule's arguments, the caller's data, as a JSON array.
// Decoding splits the array and leaves each element unread.
type jsonArgs struct{ v *[]any }

func (a jsonArgs) encode() ([]byte, error) {
	if len(*a.v) == 0 {
		return nil, nil
	}
	return json.Marshal(*a.v)
}

func (a jsonArgs) decode(p []byte) error {
	var items []json.RawMessage
	if err := json.Unmarshal(p, &items); err != nil {
		return errors.New("arguments are not a JSON array")
	}
	for _, item := range items {
		*a.v = append(*a.v, item)
	}
	return nil
}

// StartWorkflowRequest is the body of StartWorkflow and SignalWithStartWorkflow.
// Input, Memo and SignalInput are the caller's data.
type StartWorkflowRequest struct {
	Namespace    string
	WorkflowID   string
	WorkflowType string
	TaskQueue    string
	Input        []byte
	Memo         []byte
	SignalName   string
	SignalInput  []byte
}

func (r *StartWorkflowRequest) Fields() []any {
	return []any{&r.Namespace, &r.WorkflowID, &r.WorkflowType, &r.TaskQueue, &r.Input, &r.Memo, &r.SignalName, &r.SignalInput}
}

// WorkflowRequest addresses one run. Name is the signal or query name and
// Input its argument.
type WorkflowRequest struct {
	Namespace  string
	WorkflowID string
	RunID      string
	Name       string
	Input      []byte
	Reason     string
	Identity   string
}

func (r *WorkflowRequest) Fields() []any {
	return []any{&r.Namespace, &r.WorkflowID, &r.RunID, &r.Name, &r.Input, &r.Reason, &r.Identity}
}

// WorkflowResponse names the run a start created.
type WorkflowResponse struct {
	WorkflowID string
	RunID      string
}

func (r *WorkflowResponse) Fields() []any { return []any{&r.WorkflowID, &r.RunID} }

// QueryResponse carries a query's result.
type QueryResponse struct{ Result []byte }

func (r *QueryResponse) Fields() []any { return []any{&r.Result} }

// NamespaceRequest names a namespace; list requests and DescribeNamespace send it.
type NamespaceRequest struct{ Namespace string }

func (r *NamespaceRequest) Fields() []any { return []any{&r.Namespace} }

// ScheduleRequest addresses one schedule. Schedule is read by create and
// update, Paused by pause.
type ScheduleRequest struct {
	Namespace  string
	ScheduleID string
	Paused     bool
	Schedule   Schedule
}

func (r *ScheduleRequest) Fields() []any {
	return []any{&r.Namespace, &r.ScheduleID, &r.Paused, &r.Schedule}
}

// Subscription names an event subscription.
type Subscription struct{ ID string }

func (r *Subscription) Fields() []any { return []any{&r.ID} }

func (i *WorkflowExecutionInfo) Fields() []any {
	return []any{&i.WorkflowID, &i.RunID, &i.WorkflowType, &i.StartTime, &i.CloseTime,
		(*int8)(&i.Status), &i.HistoryLength, &i.TaskQueue}
}

func (r *ListWorkflowsResponse) Fields() []any {
	return []any{messageList[WorkflowExecutionInfo, *WorkflowExecutionInfo]{&r.Executions}}
}

func (s *Schedule) Fields() []any {
	return []any{&s.ID, stringList{&s.Spec.Cron}, &s.Spec.Interval, &s.Action.WorkflowType,
		&s.Action.TaskQueue, jsonArgs{&s.Action.Input}, &s.Paused}
}

func (r *ListSchedulesResponse) Fields() []any {
	return []any{messageList[Schedule, *Schedule]{&r.Schedules}}
}

func (r *RegisterNamespaceRequest) Fields() []any {
	return []any{&r.Name, &r.Description, &r.OwnerEmail}
}

func (n *Namespace) Fields() []any {
	return []any{&n.Info.Name, (*int8)(&n.Info.State), &n.Info.Description, &n.Info.OwnerEmail, &n.Config.Retention}
}

func (r *ListNamespacesResponse) Fields() []any {
	return []any{messageList[Namespace, *Namespace]{&r.Namespaces}}
}

func (r *CheckHealthResponse) Fields() []any { return []any{&r.Service, &r.Status} }
