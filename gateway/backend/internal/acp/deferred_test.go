// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
)

// deferredHandler records the wire order of notifications and requests and keeps the
// reply functions so the test answers later.
type deferredHandler struct {
	mu      sync.Mutex
	order   []string
	replies map[string]func(any, *RPCError)
	got     chan string
}

func (h *deferredHandler) HandleRequest(context.Context, string, json.RawMessage) (any, *RPCError) {
	return nil, &RPCError{Code: CodeInternal, Message: "HandleRequest must not be used"}
}

func (h *deferredHandler) HandleNotification(_ context.Context, m string, _ json.RawMessage) {
	h.mu.Lock()
	h.order = append(h.order, "n:"+m)
	h.mu.Unlock()
	h.got <- m
}

func (h *deferredHandler) HandleRequestDeferred(_ context.Context, m string, _ json.RawMessage, reply func(any, *RPCError)) {
	h.mu.Lock()
	h.order = append(h.order, "r:"+m)
	h.replies[m] = reply
	h.mu.Unlock()
	h.got <- m
}

func TestDeferredRequestsKeepWireOrderAndAnswerLater(t *testing.T) {
	h := &deferredHandler{replies: map[string]func(any, *RPCError){}, got: make(chan string, 16)}
	client, agent := pair(t, h, nil)
	ctx := ctxT(t)

	_ = agent.Notify(ctx, "n/one", nil)
	type result struct {
		res RequestPermissionResponse
		err error
	}
	done := make(chan result, 1)
	go func() {
		var r RequestPermissionResponse
		err := agent.Call(ctx, MethodRequestPermission, RequestPermissionRequest{SessionID: "s"}, &r)
		done <- result{r, err}
	}()
	for range 2 {
		recvT(t, ctx, h.got)
	}
	_ = agent.Notify(ctx, "n/two", nil)
	recvT(t, ctx, h.got)

	h.mu.Lock()
	order := append([]string(nil), h.order...)
	reply := h.replies[MethodRequestPermission]
	h.mu.Unlock()
	want := []string{"n:n/one", "r:" + MethodRequestPermission, "n:n/two"}
	if len(order) != len(want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order %v, want %v", order, want)
		}
	}

	select {
	case <-done:
		t.Fatal("the request was answered before reply was called")
	default:
	}
	reply(RequestPermissionResponse{Outcome: PermissionOutcome{Outcome: OutcomeSelected, OptionID: "ok"}}, nil)
	reply(nil, &RPCError{Code: CodeInternal, Message: "second reply must be ignored"})
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		t.Fatal("no answer")
	}
	if r.err != nil || r.res.Outcome.OptionID != "ok" {
		t.Fatalf("got %+v, %v", r.res, r.err)
	}
	_ = client
}

func TestDeferredReplyCarriesErrors(t *testing.T) {
	h := &deferredHandler{replies: map[string]func(any, *RPCError){}, got: make(chan string, 4)}
	_, agent := pair(t, h, nil)
	ctx := ctxT(t)
	errc := make(chan error, 1)
	go func() { errc <- agent.Call(ctx, "fs/read_text_file", map[string]string{"path": "/x"}, nil) }()
	recvT(t, ctx, h.got)
	h.mu.Lock()
	reply := h.replies["fs/read_text_file"]
	h.mu.Unlock()
	reply(nil, &RPCError{Code: CodeMethodNotFound, Message: "method not found"})
	var re *RPCError
	if err := <-errc; !errors.As(err, &re) || re.Code != CodeMethodNotFound {
		t.Fatalf("got %v", err)
	}
}

func recvT[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("timed out waiting")
		var zero T
		return zero
	}
}

// TestDoneWaitsForQueuedWorkAfterClose: however the conn ends (here a local Close while a
// handler runs), Done closes only after every line already read was handled, so a
// notification read before the end is never observed after it.
func TestDoneWaitsForQueuedWorkAfterClose(t *testing.T) {
	x, y := net.Pipe()
	t.Cleanup(func() { _ = y.Close() })
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var handled atomic.Int32
	c := NewConn(x, fnHandler{notif: func(string, json.RawMessage) {
		entered <- struct{}{}
		<-release
		handled.Add(1)
	}}, Options{})
	ctx := ctxT(t)
	_, _ = io.WriteString(y, `{"jsonrpc":"2.0","method":"a"}`+"\n")
	_, _ = io.WriteString(y, `{"jsonrpc":"2.0","method":"b"}`+"\n")
	recvT(t, ctx, entered)

	_ = c.Close()
	select {
	case <-c.Done():
		t.Fatal("Done closed while read notifications were still queued")
	default:
	}
	close(release)
	recvT(t, ctx, c.Done())
	if n := handled.Load(); n != 2 {
		t.Fatalf("handled %d notifications before Done, want 2", n)
	}
	if !errors.Is(c.Err(), ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", c.Err())
	}
}

// TestCallUndecodableResult: a result that does not decode is ErrInvalidResult, so a caller
// can tell it from a broken connection (the connection stays open).
func TestCallUndecodableResult(t *testing.T) {
	agent := fnHandler{req: func(context.Context, string, json.RawMessage) (any, *RPCError) {
		return "not an object", nil
	}}
	client, _ := pair(t, nil, agent)
	var res NewSessionResponse
	err := client.Call(ctxT(t), MethodSessionNew, NewSessionRequest{}, &res)
	if !errors.Is(err, ErrInvalidResult) {
		t.Fatalf("err = %v, want ErrInvalidResult", err)
	}
	select {
	case <-client.Done():
		t.Fatal("the connection ended")
	default:
	}
}
