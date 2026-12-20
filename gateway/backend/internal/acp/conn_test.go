package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fnHandler struct {
	req   func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)
	notif func(method string, params json.RawMessage)
}

func (h fnHandler) HandleRequest(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
	if h.req == nil {
		return nil, &RPCError{Code: CodeMethodNotFound, Message: "method not found"}
	}
	return h.req(ctx, m, p)
}

func (h fnHandler) HandleNotification(_ context.Context, m string, p json.RawMessage) {
	if h.notif != nil {
		h.notif(m, p)
	}
}

func pair(t *testing.T, a, b Handler) (*Conn, *Conn) {
	t.Helper()
	x, y := net.Pipe()
	ca, cb := NewConn(x, a, Options{}), NewConn(y, b, Options{})
	t.Cleanup(func() { _ = ca.Close(); _ = cb.Close() })
	return ca, cb
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestCallRoundTrip(t *testing.T) {
	b := fnHandler{req: func(_ context.Context, m string, _ json.RawMessage) (any, *RPCError) {
		if m != MethodSessionNew {
			return nil, &RPCError{Code: CodeMethodNotFound}
		}
		return NewSessionResponse{SessionID: "s1"}, nil
	}}
	a, _ := pair(t, nil, b)
	var res NewSessionResponse
	if err := a.Call(ctxT(t), MethodSessionNew, NewSessionRequest{CWD: "/w", MCPServers: []McpServerHTTP{}}, &res); err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "s1" {
		t.Fatalf("got %q", res.SessionID)
	}
}

func TestBidirectionalRequests(t *testing.T) {
	var bConn *Conn
	var bMu sync.Mutex
	bh := fnHandler{req: func(ctx context.Context, m string, _ json.RawMessage) (any, *RPCError) {
		bMu.Lock()
		c := bConn
		bMu.Unlock()
		var perm RequestPermissionResponse
		err := c.Call(ctx, MethodRequestPermission, RequestPermissionRequest{
			SessionID: "s1", ToolCall: json.RawMessage(`{"toolCallId":"t"}`),
			Options: []PermissionOption{{OptionID: "ok", Name: "Allow", Kind: OptionAllowOnce}},
		}, &perm)
		if err != nil || perm.Outcome.Outcome != OutcomeSelected || perm.Outcome.OptionID != "ok" {
			return nil, &RPCError{Code: CodeInternal, Message: "permission failed"}
		}
		return PromptResponse{StopReason: StopEndTurn}, nil
	}}
	ah := fnHandler{req: func(context.Context, string, json.RawMessage) (any, *RPCError) {
		return RequestPermissionResponse{Outcome: PermissionOutcome{Outcome: OutcomeSelected, OptionID: "ok"}}, nil
	}}
	a, b := pair(t, ah, bh)
	bMu.Lock()
	bConn = b
	bMu.Unlock()
	var res PromptResponse
	if err := a.Call(ctxT(t), MethodSessionPrompt, PromptRequest{SessionID: "s1"}, &res); err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopEndTurn {
		t.Fatalf("stop reason %q", res.StopReason)
	}
}

func TestUnknownMethodAnswersMethodNotFound(t *testing.T) {
	a, _ := pair(t, nil, fnHandler{})
	err := a.Call(ctxT(t), "nope", nil, nil)
	var re *RPCError
	if !errors.As(err, &re) || re.Code != CodeMethodNotFound {
		t.Fatalf("got %v", err)
	}
}

func TestGarbageLinesAreSkipped(t *testing.T) {
	x, y := net.Pipe()
	t.Cleanup(func() { _ = y.Close() })
	notified := make(chan string, 1)
	c := NewConn(x, fnHandler{notif: func(m string, _ json.RawMessage) { notified <- m }}, Options{})
	t.Cleanup(func() { _ = c.Close() })

	go func() {
		_, _ = io.WriteString(y, "not json at all\n")
		_, _ = io.WriteString(y, `{"jsonrpc":"2.0","id":999,"result":{}}`+"\n")
		_, _ = io.WriteString(y, `{"jsonrpc":"2.0","method":"x/unknown","params":{}}`+"\n")
	}()
	select {
	case <-notified:
	case <-time.After(5 * time.Second):
		t.Fatal("notification not delivered")
	}
	select {
	case <-c.Done():
		t.Fatalf("conn closed: %v", c.Err())
	default:
	}
	// The peer side answers the next call.
	go func() {
		buf := make([]byte, 4096)
		n, _ := y.Read(buf)
		var m message
		_ = json.Unmarshal(buf[:n], &m)
		_, _ = y.Write([]byte(`{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":{"sessionId":"ok"}}` + "\n"))
	}()
	var res NewSessionResponse
	if err := c.Call(ctxT(t), MethodSessionNew, nil, &res); err != nil || res.SessionID != "ok" {
		t.Fatalf("call after garbage: %v %+v", err, res)
	}
}

func TestOversizedLineEndsConn(t *testing.T) {
	x, y := net.Pipe()
	t.Cleanup(func() { _ = y.Close() })
	c := NewConn(x, nil, Options{})
	t.Cleanup(func() { _ = c.Close() })
	go func() {
		_, _ = y.Write([]byte(strings.Repeat("a", defaultMaxLineBytes+1)))
		_, _ = y.Write([]byte("\n"))
	}()
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("conn did not end")
	}
	if !errors.Is(c.Err(), ErrLineTooLong) {
		t.Fatalf("err = %v", c.Err())
	}
}

func TestCallCancelledByContext(t *testing.T) {
	release := make(chan struct{})
	b := fnHandler{req: func(context.Context, string, json.RawMessage) (any, *RPCError) {
		<-release
		return struct{}{}, nil
	}}
	a, _ := pair(t, nil, b)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- a.Call(ctx, "slow", nil, nil) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	close(release) // late response is dropped
	time.Sleep(50 * time.Millisecond)
	select {
	case <-a.Done():
		t.Fatal("conn closed by late response")
	default:
	}
	a.mu.Lock()
	n := len(a.pending)
	a.mu.Unlock()
	if n != 0 {
		t.Fatalf("pending = %d", n)
	}
}

func TestPeerCloseFailsPendingCalls(t *testing.T) {
	started := make(chan struct{})
	var b *Conn
	bh := fnHandler{req: func(context.Context, string, json.RawMessage) (any, *RPCError) {
		close(started)
		select {}
	}}
	a, bb := pair(t, nil, bh)
	b = bb
	errc := make(chan error, 1)
	go func() { errc <- a.Call(ctxT(t), "hang", nil, nil) }()
	<-started
	_ = b.Close()
	if err := <-errc; !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v", err)
	}
}

func TestNoRawNewlinesOnTheWire(t *testing.T) {
	x, y := net.Pipe()
	c := NewConn(x, nil, Options{})
	t.Cleanup(func() { _ = c.Close(); _ = y.Close() })
	go func() { _ = c.Notify(context.Background(), "m", map[string]string{"t": "a\nb"}) }()
	buf := make([]byte, 4096)
	n, _ := y.Read(buf)
	if got := strings.Count(string(buf[:n]), "\n"); got != 1 {
		t.Fatalf("newlines = %d in %q", got, buf[:n])
	}
}

func TestNotificationsArriveInOrder(t *testing.T) {
	const n = 500
	var mu sync.Mutex
	var got []int
	h := fnHandler{notif: func(_ string, p json.RawMessage) {
		var v struct{ N int }
		_ = json.Unmarshal(p, &v)
		mu.Lock()
		got = append(got, v.N)
		mu.Unlock()
	}}
	a, _ := pair(t, nil, h)
	for i := 0; i < n; i++ {
		if err := a.Notify(context.Background(), "session/update", map[string]int{"N": i}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		l := len(got)
		mu.Unlock()
		if l == n {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != n {
		t.Fatalf("got %d notifications", len(got))
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("position %d holds %d", i, v)
		}
	}
}

func TestResponseObservedAfterEarlierNotifications(t *testing.T) {
	const k = 50
	var handled atomic.Int64
	// A is the client: it handles session/update and calls session/prompt on B.
	ah := fnHandler{notif: func(string, json.RawMessage) {
		time.Sleep(time.Millisecond)
		handled.Add(1)
	}}
	var bConn atomic.Pointer[Conn]
	bh := fnHandler{req: func(ctx context.Context, _ string, _ json.RawMessage) (any, *RPCError) {
		for i := 0; i < k; i++ {
			_ = bConn.Load().Notify(ctx, MethodSessionUpdate, map[string]int{"i": i})
		}
		return PromptResponse{StopReason: StopEndTurn}, nil
	}}
	a, b := pair(t, ah, bh)
	bConn.Store(b)
	var res PromptResponse
	if err := a.Call(ctxT(t), MethodSessionPrompt, PromptRequest{SessionID: "s"}, &res); err != nil {
		t.Fatal(err)
	}
	if got := handled.Load(); got != k {
		t.Fatalf("response observed after %d of %d updates", got, k)
	}
}

func TestQueueOverflowEndsConn(t *testing.T) {
	x, y := net.Pipe()
	block := make(chan struct{})
	c := NewConn(x, fnHandler{notif: func(string, json.RawMessage) { <-block }}, Options{})
	t.Cleanup(func() { close(block); _ = c.Close(); _ = y.Close() })
	go func() {
		line := []byte(`{"jsonrpc":"2.0","method":"m"}` + "\n")
		for i := 0; i < inboundQueueSize+10; i++ {
			if _, err := y.Write(line); err != nil {
				return
			}
		}
	}()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("conn did not end")
	}
	if !errors.Is(c.Err(), ErrQueueOverflow) {
		t.Fatalf("err = %v", c.Err())
	}
}
