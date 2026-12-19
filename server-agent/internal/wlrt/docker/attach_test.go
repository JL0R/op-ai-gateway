// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package docker

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// hijackAttach answers an attach request the way dockerd does (101 UPGRADED,
// then the multiplexed stream on the raw connection) and hands the
// connection to serve.
func hijackAttach(t *testing.T, w http.ResponseWriter, serve func(rw *bufio.ReadWriter)) {
	t.Helper()
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	_ = rw.Flush()
	serve(rw)
}

// TestAttachDemux: the attach asks for stdin and stdout only, stdout frames
// split across chunk boundaries arrive whole and in order on Stdout (stderr
// frames are dropped), and what is written to Stdin reaches the container,
// also after the caller's context ended.
func TestAttachDemux(t *testing.T) {
	gotQuery := make(chan map[string]string, 1)
	gotStdin := make(chan string, 1)
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.41/containers/abc/attach" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		gotQuery <- map[string]string{
			"stream": q.Get("stream"), "stdin": q.Get("stdin"), "stdout": q.Get("stdout"), "stderr": q.Get("stderr"),
			"upgrade": r.Header.Get("Upgrade"),
		}
		hijackAttach(t, w, func(rw *bufio.ReadWriter) {
			out := append(frame(1, `{"jsonrpc":"2.0",`), frame(2, "noise on stderr\n")...)
			out = append(out, frame(1, `"id":1}`+"\n")...)
			// Three writes that cut through a header and a payload.
			for _, part := range [][]byte{out[:5], out[5:20], out[20:]} {
				_, _ = rw.Write(part)
				_ = rw.Flush()
				time.Sleep(5 * time.Millisecond)
			}
			line, _ := rw.ReadString('\n')
			gotStdin <- line
		})
	})
	ctx, cancel := context.WithCancel(t.Context())
	s, err := c.Attach(ctx, "abc")
	if err != nil {
		t.Fatal(err)
	}
	cancel() // the handshake is over: the stream must outlive the context
	defer func() { _ = s.Close() }()

	q := <-gotQuery
	if q["stream"] != "1" || q["stdin"] != "1" || q["stdout"] != "1" || q["stderr"] != "0" {
		t.Errorf("attach query %v, want stream=1 stdin=1 stdout=1 stderr=0", q)
	}
	if !strings.EqualFold(q["upgrade"], "tcp") {
		t.Errorf("attach Upgrade header %q, want tcp", q["upgrade"])
	}
	line, err := bufio.NewReader(s.Stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if line != `{"jsonrpc":"2.0","id":1}`+"\n" {
		t.Fatalf("stdout %q", line)
	}
	if _, err := io.WriteString(s.Stdin, `{"jsonrpc":"2.0","id":2}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case in := <-gotStdin:
		if in != `{"jsonrpc":"2.0","id":2}`+"\n" {
			t.Fatalf("stdin %q", in)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stdin never reached the container")
	}
}

// The stream ends with io.EOF on Stdout once the container side closes (the
// process exited), and Close is safe afterwards and twice.
func TestAttachStdoutEndsWhenTheContainerCloses(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		hijackAttach(t, w, func(rw *bufio.ReadWriter) {
			_, _ = rw.Write(frame(1, "bye\n"))
			_ = rw.Flush()
		})
	})
	s, err := c.Attach(t.Context(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(s.Stdout)
	if err != nil || string(b) != "bye\n" {
		t.Fatalf("stdout %q err %v", b, err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	_ = s.Close()
}

// An attach the daemon refuses is an *Error with its reason class; a missing
// container is not_found.
func TestAttachRefused(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container: secret-name"})
	})
	_, err := c.Attach(t.Context(), "abc")
	if reasonOf(t, err) != ReasonNotFound || strings.Contains(err.Error(), "secret-name") {
		t.Fatalf("err %v", err)
	}
	c2, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "not an upgrade")
	})
	if _, err := c2.Attach(t.Context(), "abc"); reasonOf(t, err) != ReasonDaemonError {
		t.Fatalf("200 instead of 101: %v", err)
	}
}

// Restart posts the grace in seconds and treats 204 as success.
func TestClientRestart(t *testing.T) {
	var got string
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path + "?" + r.URL.RawQuery
		w.WriteHeader(http.StatusNoContent)
	})
	if err := c.Restart(t.Context(), "abc", 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if got != "POST /v1.41/containers/abc/restart?t=3" {
		t.Fatalf("request %q", got)
	}
	c2, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	if err := c2.Restart(t.Context(), "abc", time.Second); reasonOf(t, err) != ReasonNotFound {
		t.Fatalf("err %v", err)
	}
}

// The log follower of a stdio container asks for stderr only.
func TestClientLogsWithoutStdout(t *testing.T) {
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("stdout") != "0" || q.Get("stderr") != "1" || q.Get("follow") != "1" {
			t.Errorf("query %v", q)
		}
	})
	rc, err := c.Logs(t.Context(), "a", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
}

// AttachStderr asks for stderr only (no stdin, no stdout) and returns the
// multiplexed stream for Demux; it works on a container that is not
// running yet (the daemon holds it until the process starts).
func TestAttachStderr(t *testing.T) {
	gotQuery := make(chan map[string]string, 1)
	c, _ := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		gotQuery <- map[string]string{"stream": q.Get("stream"), "stdin": q.Get("stdin"), "stdout": q.Get("stdout"), "stderr": q.Get("stderr")}
		hijackAttach(t, w, func(rw *bufio.ReadWriter) {
			_, _ = rw.Write(frame(2, "warn: started\n"))
			_ = rw.Flush()
		})
	})
	rc, err := c.AttachStderr(t.Context(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	q := <-gotQuery
	if q["stream"] != "1" || q["stdin"] != "0" || q["stdout"] != "0" || q["stderr"] != "1" {
		t.Errorf("stderr attach query %v", q)
	}
	var got string
	if err := Demux(rc, func(s string, b []byte) { got += s + ":" + string(b) }); err != nil || got != "stderr:warn: started\n" {
		t.Fatalf("%q %v", got, err)
	}
}

// The log driver travels only when set: a generic create body has none.
func TestCreateConfigLogDriver(t *testing.T) {
	b, _ := json.Marshal(CreateConfig{HostConfig: HostConfig{LogConfig: &LogConfig{Type: "none"}}})
	if !strings.Contains(string(b), `"LogConfig":{"Type":"none"}`) {
		t.Fatalf("body %s", b)
	}
	b, _ = json.Marshal(CreateConfig{})
	if strings.Contains(string(b), "LogConfig") {
		t.Fatalf("generic body %s", b)
	}
}
