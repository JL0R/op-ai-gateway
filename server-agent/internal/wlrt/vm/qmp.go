// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// QMP is a minimal QEMU Machine Protocol client over a unix socket.
type QMP struct {
	mu   sync.Mutex
	conn net.Conn
	r    *bufio.Reader
}

type qmpMessage struct {
	Return json.RawMessage `json:"return"`
	Error  *struct {
		Class string `json:"class"`
		Desc  string `json:"desc"`
	} `json:"error"`
	Event string `json:"event"`
	QMP   any    `json:"QMP"`
}

// DialQMP connects to path, reads the greeting and negotiates capabilities.
func DialQMP(ctx context.Context, path string) (*QMP, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	q := &QMP{conn: conn, r: bufio.NewReader(conn)}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(pastDeadline()) })
	defer stop()
	var greeting qmpMessage
	if err := q.readMsg(&greeting); err != nil {
		_ = conn.Close()
		return nil, ctxErr(ctx, err)
	}
	if greeting.QMP == nil {
		_ = conn.Close()
		return nil, errors.New("qmp: missing greeting")
	}
	if _, err := q.roundTrip(ctx, "qmp_capabilities", nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return q, nil
}

// Execute runs one command and returns its "return" payload. A QMP error
// reply becomes an error carrying class and description.
func (q *QMP) Execute(ctx context.Context, cmd string, args any) (json.RawMessage, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.roundTripLocked(ctx, cmd, args)
}

// Close closes the connection.
func (q *QMP) Close() error { return q.conn.Close() }

func (q *QMP) roundTrip(ctx context.Context, cmd string, args any) (json.RawMessage, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.roundTripLocked(ctx, cmd, args)
}

func (q *QMP) roundTripLocked(ctx context.Context, cmd string, args any) (json.RawMessage, error) {
	req := map[string]any{"execute": cmd}
	if args != nil {
		req["arguments"] = args
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = q.conn.SetDeadline(dl)
	} else {
		_ = q.conn.SetDeadline(zeroTime())
	}
	stop := context.AfterFunc(ctx, func() { _ = q.conn.SetDeadline(pastDeadline()) })
	defer stop()
	if _, err := q.conn.Write(append(data, '\n')); err != nil {
		return nil, ctxErr(ctx, err)
	}
	for {
		var m qmpMessage
		if err := q.readMsg(&m); err != nil {
			return nil, ctxErr(ctx, err)
		}
		switch {
		case m.Event != "":
			continue
		case m.Error != nil:
			return nil, fmt.Errorf("qmp %s: %s: %s", cmd, m.Error.Class, m.Error.Desc)
		case m.Return != nil:
			return m.Return, nil
		}
	}
}

func (q *QMP) readMsg(m *qmpMessage) error {
	line, err := q.r.ReadBytes('\n')
	if err != nil {
		return err
	}
	return json.Unmarshal(line, m)
}

func ctxErr(ctx context.Context, err error) error {
	if ce := ctx.Err(); ce != nil {
		return ce
	}
	return err
}

func zeroTime() (t time.Time) { return }

func pastDeadline() time.Time { return time.Unix(1, 0) }
