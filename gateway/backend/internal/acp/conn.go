package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
)

// JSON-RPC and ACP error codes.
const (
	CodeInvalidRequest  = -32600
	CodeMethodNotFound  = -32601
	CodeInternal        = -32603
	CodeBusy            = -32000
	CodeSessionNotFound = -32002
)

const defaultMaxLineBytes = 16 << 20

// ErrLineTooLong ends a connection whose peer sent a line over Options.MaxLineBytes.
var ErrLineTooLong = errors.New("acp: line exceeds the maximum length")

// ErrQueueOverflow ends a connection whose inbound notification queue filled up because
// the handler did not keep pace.
var ErrQueueOverflow = errors.New("acp: inbound queue overflow")

const inboundQueueSize = 1024

// ErrInvalidResult is returned by Call when the peer's result does not decode into the
// caller's type; the connection stays open.
var ErrInvalidResult = errors.New("acp: the result does not decode")

// ErrClosed is returned by calls on a closed connection.
var ErrClosed = errors.New("acp: connection closed")

// RPCError is a JSON-RPC error object. It is also the error type Call returns.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("acp rpc error %d: %s", e.Code, e.Message) }

// Handler serves the requests and notifications the peer sends. HandleRequest runs in its
// own goroutine, so it may block (for example on a permission wait) without stalling the
// connection. HandleNotification calls are delivered in wire order by one goroutine, and
// responses to Call are delivered through the same queue, so a response is observed only
// after every notification read before it was handled. A HandleNotification must therefore
// not wait for a Call on the same connection (that would deadlock); it should return
// quickly. A handler that also implements DeferredRequestHandler receives requests in wire
// order instead and answers them later.
type Handler interface {
	HandleRequest(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)
	HandleNotification(ctx context.Context, method string, params json.RawMessage)
}

// DeferredRequestHandler is an optional extension of Handler. When the handler implements
// it, requests are not served by HandleRequest; they are delivered to HandleRequestDeferred
// in wire order on the same goroutine as notifications, so a request is observed only after
// every notification read before it was handled. The handler answers through reply, from
// any goroutine and at any later time; only the first reply is sent. HandleRequestDeferred
// must return quickly and must not wait for a Call on the same connection. A request left
// unanswered when the connection ends needs no reply.
type DeferredRequestHandler interface {
	HandleRequestDeferred(ctx context.Context, method string, params json.RawMessage, reply func(result any, rerr *RPCError))
}

// Options tunes a Conn.
type Options struct {
	MaxLineBytes int // default 16 MiB
	Logger       *slog.Logger
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type response struct {
	result json.RawMessage
	err    *RPCError
}

// Conn is one JSON-RPC 2.0 connection over a newline-delimited stream. Both sides may issue
// requests, so it serves the ACP client and the ACP agent role alike.
type Conn struct {
	rwc     io.ReadWriteCloser
	handler Handler
	maxLine int
	log     *slog.Logger

	wmu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan response

	inbound      chan func()
	consumerDone chan struct{}

	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	err     error // set before done closes
	failErr error // the first local cause of the end (Close, a write error); guarded by mu
}

// NewConn starts the reader goroutine. h may be nil, then every request is answered
// method-not-found and notifications are ignored.
func NewConn(rwc io.ReadWriteCloser, h Handler, opts Options) *Conn {
	if opts.MaxLineBytes <= 0 {
		opts.MaxLineBytes = defaultMaxLineBytes
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Conn{
		rwc: rwc, handler: h, maxLine: opts.MaxLineBytes, log: opts.Logger,
		pending: map[int64]chan response{}, inbound: make(chan func(), inboundQueueSize),
		consumerDone: make(chan struct{}), ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
	go c.consume()
	go c.readLoop()
	return c
}

// Done is closed when the connection has ended. However it ended (peer close, Close, a
// write error), Done closes only after every line already read was handled, so work queued
// before the end is never observed after it. The one exception is ErrQueueOverflow, which
// ends the connection at once.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err is the reason the connection ended (io.EOF for a clean peer close, ErrClosed after
// Close); nil while it is open.
func (c *Conn) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// Close ends the connection and fails pending calls. It does not wait for Done, so a
// handler may call it.
func (c *Conn) Close() error {
	c.fail(ErrClosed)
	return nil
}

// fail starts the end of the connection for a local cause: it records the first cause and
// closes the stream, which ends the read loop; the read loop drains the queued work and then
// closes Done with that cause.
func (c *Conn) fail(err error) {
	c.mu.Lock()
	if c.failErr == nil {
		c.failErr = err
	}
	c.mu.Unlock()
	c.cancel()
	_ = c.rwc.Close()
}

// finish closes Done with the first local cause if there was one, else with err.
func (c *Conn) finish(err error) {
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return
	default:
	}
	if c.failErr != nil {
		err = c.failErr
	}
	c.err = err
	close(c.done)
	c.mu.Unlock()
	c.cancel()
	_ = c.rwc.Close()
}

// Call sends a request and decodes the result into result (nil to discard). A JSON-RPC
// error comes back as *RPCError, an undecodable result as ErrInvalidResult, a closed
// connection as an error wrapping the cause.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	return c.CallObserved(ctx, method, params, result, nil)
}

// MethodCancelRequest is the optional $/cancel_request notification (ACP request
// cancellation): its params name the id of an outstanding request.
const MethodCancelRequest = "$/cancel_request"

// CancelRequestNotification is the params of $/cancel_request.
type CancelRequestNotification struct {
	RequestID int64 `json:"requestId"`
}

// CallObserved is Call that reports the request's id to sent once the request is on the
// wire, so the caller can cancel it with $/cancel_request.
func (c *Conn) CallObserved(ctx context.Context, method string, params, result any, sent func(id int64)) error {
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	ch := make(chan response, 1)
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return c.closedErr()
	default:
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()
	drop := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}

	idRaw, _ := json.Marshal(id)
	if err := c.write(message{JSONRPC: "2.0", ID: idRaw, Method: method, Params: raw}); err != nil {
		drop()
		return err
	}
	if sent != nil {
		sent(id)
	}
	select {
	case r := <-ch:
		return decodeResponse(r, result)
	case <-ctx.Done():
		drop()
		return ctx.Err()
	case <-c.done:
		drop()
		// A response may have raced in just before the close.
		select {
		case r := <-ch:
			return decodeResponse(r, result)
		default:
		}
		return c.closedErr()
	}
}

// decodeResponse returns the response's error or decodes its result into result (nil to
// discard); a result that does not decode is ErrInvalidResult.
func decodeResponse(r response, result any) error {
	if r.err != nil {
		return r.err
	}
	if result == nil || len(r.result) == 0 {
		return nil
	}
	if err := json.Unmarshal(r.result, result); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidResult, err)
	}
	return nil
}

func (c *Conn) closedErr() error {
	if c.err == nil || errors.Is(c.err, ErrClosed) {
		return ErrClosed
	}
	return fmt.Errorf("acp: connection ended: %w", c.err)
}

// Notify sends a notification.
func (c *Conn) Notify(ctx context.Context, method string, params any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	return c.write(message{JSONRPC: "2.0", Method: method, Params: raw})
}

func marshalParams(params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	return json.Marshal(params)
}

func (c *Conn) write(m message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.done:
		return c.closedErr()
	default:
	}
	if _, err := c.rwc.Write(b); err != nil {
		c.fail(err)
		return err
	}
	return nil
}

// consume runs the ordered inbound work (notifications and responses) one item at a time.
func (c *Conn) consume() {
	defer close(c.consumerDone)
	for f := range c.inbound {
		f()
	}
}

func (c *Conn) enqueue(f func()) bool {
	select {
	case c.inbound <- f:
		return true
	default:
		return false
	}
}

func (c *Conn) readLoop() {
	br := bufio.NewReaderSize(c.rwc, 64<<10)
	for {
		line, err := c.readLine(br)
		if len(line) > 0 && !c.dispatch(line) {
			close(c.inbound)
			c.finish(ErrQueueOverflow)
			return
		}
		if err != nil {
			// Let everything read so far be handled before the conn is reported done.
			close(c.inbound)
			<-c.consumerDone
			c.finish(err)
			return
		}
	}
}

// readLine reads one line without ever buffering more than maxLine bytes.
func (c *Conn) readLine(br *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > c.maxLine+1 { // +1 for the newline
			return nil, ErrLineTooLong
		}
		buf = append(buf, frag...)
		switch {
		case err == nil:
			return bytes.TrimSpace(buf), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			// EOF or a read error: a final unterminated line is dropped.
			return nil, err
		}
	}
}

// dispatch routes one line; it reports false when the inbound queue overflowed.
func (c *Conn) dispatch(line []byte) bool {
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		c.log.Debug("acp: skipping non-JSON line")
		return true
	}
	switch {
	case m.Method != "" && len(m.ID) > 0 && string(m.ID) != "null":
		if dh, ok := c.handler.(DeferredRequestHandler); ok {
			reply := c.replier(m.ID)
			return c.enqueue(func() { dh.HandleRequestDeferred(c.ctx, m.Method, m.Params, reply) })
		}
		go c.serve(m)
	case m.Method != "":
		if c.handler != nil {
			return c.enqueue(func() { c.handler.HandleNotification(c.ctx, m.Method, m.Params) })
		}
	case len(m.ID) > 0:
		var id int64
		if json.Unmarshal(m.ID, &id) != nil {
			c.log.Debug("acp: response with a non-integer id dropped")
			return true
		}
		return c.enqueue(func() {
			c.mu.Lock()
			ch, ok := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if !ok {
				c.log.Debug("acp: response for an unknown id dropped")
				return
			}
			ch <- response{result: m.Result, err: m.Error}
		})
	default:
		c.log.Debug("acp: skipping unclassifiable message")
	}
	return true
}

func (c *Conn) serve(m message) {
	var (
		res  any
		rerr *RPCError
	)
	if c.handler == nil {
		rerr = &RPCError{Code: CodeMethodNotFound, Message: "method not found"}
	} else {
		res, rerr = c.handler.HandleRequest(c.ctx, m.Method, m.Params)
	}
	c.respond(m.ID, res, rerr)
}

// replier returns the reply function of one deferred request: it sends the first answer
// and ignores the rest.
func (c *Conn) replier(id json.RawMessage) func(any, *RPCError) {
	var once sync.Once
	return func(res any, rerr *RPCError) {
		once.Do(func() { c.respond(id, res, rerr) })
	}
}

// respond writes the response to the request with the given id.
func (c *Conn) respond(id json.RawMessage, res any, rerr *RPCError) {
	out := message{JSONRPC: "2.0", ID: id}
	if rerr != nil {
		out.Error = rerr
	} else {
		if res == nil {
			res = struct{}{}
		}
		raw, err := json.Marshal(res)
		if err != nil {
			out.Error = &RPCError{Code: CodeInternal, Message: "result not encodable"}
		} else {
			out.Result = raw
		}
	}
	if err := c.write(out); err != nil {
		c.log.Debug("acp: response not sent", "err", err)
	}
}
