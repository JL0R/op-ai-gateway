// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeQMPServer accepts one connection, sends the greeting and answers each
// command with reply(cmd).
func fakeQMPServer(t *testing.T, reply func(cmd string) string) (string, chan string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "qmp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "q.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	cmds := make(chan string, 8)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = c.Write([]byte(`{"QMP":{"version":{},"capabilities":["oob"]}}` + "\n"))
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			var req struct {
				Execute string `json:"execute"`
			}
			_ = json.Unmarshal(sc.Bytes(), &req)
			cmds <- req.Execute
			_, _ = c.Write([]byte(reply(req.Execute) + "\n"))
		}
	}()
	return path, cmds
}

func TestQMPHandshakeAndExecute(t *testing.T) {
	path, cmds := fakeQMPServer(t, func(cmd string) string {
		if cmd == "stop" {
			return `{"timestamp":{}, "event":"STOP"}` + "\n" + `{"return":{}}`
		}
		return `{"return":{}}`
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q, err := DialQMP(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	out, err := q.Execute(ctx, "stop", nil)
	if err != nil || string(out) != "{}" {
		t.Fatalf("out=%s err=%v", out, err)
	}
	if first, second := <-cmds, <-cmds; first != "qmp_capabilities" || second != "stop" {
		t.Fatalf("commands %q %q", first, second)
	}
}

func TestQMPErrorReply(t *testing.T) {
	path, _ := fakeQMPServer(t, func(cmd string) string {
		if cmd == "qmp_capabilities" {
			return `{"return":{}}`
		}
		return `{"error":{"class":"CommandNotFound","desc":"no such command"}}`
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q, err := DialQMP(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	_, err = q.Execute(ctx, "bogus", nil)
	if err == nil || !strings.Contains(err.Error(), "CommandNotFound") {
		t.Fatalf("err = %v", err)
	}
}
