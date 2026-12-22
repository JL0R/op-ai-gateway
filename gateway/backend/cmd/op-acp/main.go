// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command op-acp carries stdio ACP (newline-delimited JSON-RPC, as editors speak it to a
// custom agent) to the gateway's /acp/<slug> WebSocket endpoint. It does no parsing beyond
// framing: one stdin line is one text frame, one text frame is one stdout line.
//
// Usage: OP_ACP_TOKEN=<api token> op-acp <wss-or-https-url-to-/acp/slug>
//
// Exit codes: 0 stdin ended and the socket was closed cleanly, 1 the socket closed or failed
// (reason on stderr), 2 usage or configuration error. Nothing but protocol lines goes to
// stdout; diagnostics go to stderr.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/acp"
	"os"
	"strings"
	"sync"

	"github.com/coder/websocket"
)

// maxLineBytes mirrors the ACP wire layer's 16 MiB line limit.
const maxLineBytes = 16 << 20

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr))
}

// dialURL maps the accepted schemes to the ones the WebSocket client dials: https becomes
// wss, http becomes ws, wss and ws pass through. The cleartext schemes (http, ws) would send
// OP_ACP_TOKEN unencrypted, so they are accepted only for a loopback host (localhost,
// 127.0.0.0/8, ::1): a local gateway or a test setup.
func dialURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", errors.New("the endpoint must be a wss:// or https:// URL")
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "wss":
	case "http", "ws":
		if !loopbackHost(u.Hostname()) {
			return "", errors.New("http:// and ws:// are allowed only for a loopback host; use https:// or wss://")
		}
		u.Scheme = "ws"
	default:
		return "", errors.New("the endpoint must be a wss:// or https:// URL")
	}
	return u.String(), nil
}

// loopbackHost reports whether host is "localhost" or a loopback IP literal. No name is
// resolved: a DNS answer could point anywhere.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func run(args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	target, token, code := runConfig(args, getenv, stderr)
	if code != 0 {
		return code
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ws, _, err := websocket.Dial(ctx, target, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if err != nil {
		fmt.Fprintf(stderr, "op-acp: connect failed: %v\n", err)
		return 1
	}
	ws.SetReadLimit(maxLineBytes + 1)

	var once sync.Once
	exit := make(chan int, 1)
	finish := func(code int, msg string) {
		once.Do(func() {
			if msg != "" {
				fmt.Fprintln(stderr, "op-acp: "+msg)
			}
			exit <- code
		})
	}

	go pumpSocketToStdout(ctx, ws, stdout, finish)
	go pumpStdinToSocket(ctx, ws, stdin, finish)

	code = <-exit
	if code == 0 {
		// stdin ended: close the socket cleanly (the reader's close error cannot win,
		// the exit code is already decided).
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}
	cancel()
	_ = ws.CloseNow()
	return code
}

// runConfig checks the command line and the environment and returns the URL to dial and the
// token, or a non-zero exit code (2, the reason already on stderr).
func runConfig(args []string, getenv func(string) string, stderr io.Writer) (target, token string, code int) {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: op-acp <wss-or-https-url-to-/acp/slug>")
		return "", "", 2
	}
	token = getenv("OP_ACP_TOKEN")
	if token == "" {
		fmt.Fprintln(stderr, "OP_ACP_TOKEN is not set")
		return "", "", 2
	}
	target, err := dialURL(args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return "", "", 2
	}
	return target, token, 0
}

// pumpSocketToStdout copies each text frame to stdout as one line until the socket or stdout
// fails, then reports the exit through finish.
func pumpSocketToStdout(ctx context.Context, ws *websocket.Conn, stdout io.Writer, finish func(int, string)) {
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			finish(1, "connection closed: "+closeReason(err))
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		if _, err := stdout.Write(append(bytes.TrimRight(data, "\n"), '\n')); err != nil {
			finish(1, "stdout closed")
			return
		}
	}
}

// pumpStdinToSocket sends each non-blank stdin line as one text frame. At EOF it reports a
// clean exit (0), on a socket or stdin error a failure (1), through finish.
func pumpStdinToSocket(ctx context.Context, ws *websocket.Conn, stdin io.Reader, finish func(int, string)) {
	br := bufio.NewReaderSize(stdin, 64<<10)
	for {
		line, err := readLine(br)
		if len(line) > 0 {
			if werr := ws.Write(ctx, websocket.MessageText, line); werr != nil {
				finish(1, "connection closed: "+closeReason(werr))
				return
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			finish(0, "")
			return
		default:
			finish(1, "stdin: "+err.Error())
			return
		}
	}
}

// closeReason renders a WebSocket error as the peer's close reason when it sent one.
func closeReason(err error) string {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		if ce.Reason != "" {
			return fmt.Sprintf("%s (code %d)", ce.Reason, int(ce.Code))
		}
		return fmt.Sprintf("code %d", int(ce.Code))
	}
	return err.Error()
}

// readLine reads one stdin line without its newline, never buffering more than maxLineBytes.
// At EOF it returns a final unterminated line together with io.EOF; blank lines come back
// empty.
func readLine(br *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > maxLineBytes+1 {
			return nil, acp.ErrLineTooLong
		}
		buf = append(buf, frag...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return bytes.TrimSpace(buf), err
	}
}
