// Copyright © 2026 Hanzo AI. MIT License.

// Native realtime event tail for Go callers.
//
// Default transport is Pure-PQ ZAP over the shared ZAP client connection
// (OpcodeSubscribeEvents 0x0091, OpcodeDeliverEvent 0x00B5,
// OpcodeUnsubscribeEvents 0x0092) — inheriting Pure-PQ mTLS 1.3
// (MLKEM1024 + FIPS 204 ML-DSA-65) and IAM auth_token automatically with
// zero plaintext HTTP port (:7243) required.
//
// Explicit http:// or https:// URLs remain supported as an SSE fallback
// for browser/HTTP gateways.
//
// No gRPC. No protobuf. No upstream client.

package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Event mirrors pkg/tasks.Event on the wire.
type Event struct {
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	WorkflowID string `json:"workflow_id,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	ScheduleID string `json:"schedule_id,omitempty"`
	BatchID    string `json:"batch_id,omitempty"`
	At         string `json:"at"`
	Data       any    `json:"data,omitempty"`
}

type eventSub struct {
	ch        chan Event
	closeOnce sync.Once
}

func (s *eventSub) close() {
	s.closeOnce.Do(func() { close(s.ch) })
}

func (c *clientImpl) ensureEventHandlerLocked() {
	if c.eventWired {
		return
	}
	c.eventWired = true
	if c.eventSubs == nil {
		c.eventSubs = make(map[uint64]*eventSub)
	}
	if c.eventClosedCh == nil {
		c.eventClosedCh = make(chan struct{})
	}
	c.transport.Handle(OpcodeDeliverEvent, func(_ string, body []byte) {
		if len(body) == 0 {
			return
		}
		var ev Event
		if err := json.Unmarshal(body, &ev); err != nil {
			return
		}
		c.eventMu.Lock()
		subs := make([]*eventSub, 0, len(c.eventSubs))
		for _, sub := range c.eventSubs {
			subs = append(subs, sub)
		}
		c.eventMu.Unlock()

		for _, sub := range subs {
			select {
			case sub.ch <- ev:
			default:
				// Drop oldest to avoid stalling the ZAP receive loop.
				select {
				case <-sub.ch:
				default:
				}
				select {
				case sub.ch <- ev:
				default:
				}
			}
		}
	})
}

func (c *clientImpl) closeEventSubs() {
	c.eventMu.Lock()
	if c.eventClosedCh != nil {
		select {
		case <-c.eventClosedCh:
		default:
			close(c.eventClosedCh)
		}
	}
	for id, sub := range c.eventSubs {
		sub.close()
		delete(c.eventSubs, id)
	}
	c.eventMu.Unlock()
}

// SubscribeEvents streams realtime engine Events over the client's shared
// ZAP transport (OpcodeSubscribeEvents 0x0091 / OpcodeDeliverEvent 0x00B5 /
// OpcodeUnsubscribeEvents 0x0092). Cancel ctx to stop and unsubscribe.
func (c *clientImpl) SubscribeEvents(ctx context.Context) (<-chan Event, error) {
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, ErrClosed
	}
	c.mu.RUnlock()

	sub := &eventSub{ch: make(chan Event, 64)}
	c.eventMu.Lock()
	c.ensureEventHandlerLocked()
	c.eventNextID++
	localID := c.eventNextID
	c.eventSubs[localID] = sub
	closedCh := c.eventClosedCh
	c.eventMu.Unlock()

	var resp struct {
		SubscriptionID string `json:"subscription_id"`
	}
	err := c.roundTrip(ctx, OpcodeSubscribeEvents, map[string]any{
		"namespace": c.namespace,
	}, &resp)
	if err != nil {
		c.eventMu.Lock()
		delete(c.eventSubs, localID)
		c.eventMu.Unlock()
		sub.close()
		return nil, err
	}

	go func() {
		select {
		case <-ctx.Done():
			c.eventMu.Lock()
			delete(c.eventSubs, localID)
			c.eventMu.Unlock()
			sub.close()
			if resp.SubscriptionID != "" {
				unsubCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = c.roundTrip(unsubCtx, OpcodeUnsubscribeEvents, map[string]any{
					"subscription_id": resp.SubscriptionID,
				}, nil)
				cancel()
			}
		case <-closedCh:
			// Client.Close already closed sub.ch.
		}
	}()

	return sub.ch, nil
}

// SubscribeEventsWithOptions dials a Tasks frontend with opts (Pure-PQ ZAP
// by default on TCP, Unix socket locally) and streams Events until ctx is
// canceled, closing the underlying ZAP connection when the stream ends.
func SubscribeEventsWithOptions(ctx context.Context, opts Options) (<-chan Event, error) {
	cli, err := Dial(opts)
	if err != nil {
		return nil, err
	}
	ch, err := cli.SubscribeEvents(ctx)
	if err != nil {
		cli.Close()
		return nil, err
	}
	out := make(chan Event, 64)
	go func() {
		defer close(out)
		defer cli.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				select {
				case <-ctx.Done():
					return
				case out <- ev:
				}
			}
		}
	}()
	return out, nil
}

// SubscribeEvents opens a realtime event stream from a Hanzo Tasks frontend
// and returns a channel that yields decoded Events until ctx is canceled or
// the connection drops.
//
// Transport selection (ZAP-first):
//   - ZAP addresses (`zap+pq://host:port`, `zap+purepq://host:port`,
//     `zap://host:port`, unix socket paths, or bare `host:port`) dial the
//     native ZAP event stream (Pure-PQ mTLS 1.3 via ParseZAPAddress +
//     ResolveClientPQTLS).
//   - Explicit `http://` or `https://` URLs fall back to SSE on
//     `/v1/tasks/events` for browser/HTTP gateway compatibility.
func SubscribeEvents(ctx context.Context, addr string) (<-chan Event, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, errors.New("hanzo/tasks/client.SubscribeEvents: addr required")
	}
	low := strings.ToLower(addr)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return subscribeEventsHTTP(ctx, addr)
	}
	return SubscribeEventsWithOptions(ctx, Options{Address: addr})
}

func subscribeEventsHTTP(ctx context.Context, httpAddr string) (<-chan Event, error) {
	url := strings.TrimRight(httpAddr, "/") + "/v1/tasks/events"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("hanzo/tasks/client.SubscribeEvents: %s → %d", url, resp.StatusCode)
	}

	out := make(chan Event, 16)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		// SSE frames are well under any sensible cap; bump the buffer
		// to 256 KiB to handle large workflow data payloads.
		scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)
		for scanner.Scan() {
			if ctx.Err() != nil {
				return
			}
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "" {
				continue
			}
			var ev Event
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case out <- ev:
			}
		}
	}()
	return out, nil
}
