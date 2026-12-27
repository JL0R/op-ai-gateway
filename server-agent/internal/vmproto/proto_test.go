package vmproto

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestFrameRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	msgs := []Msg{
		{Type: "hello", Hello: &Hello{Proto: Version, InstanceID: "wlc_1"}},
		{Type: "hello_ok"},
		{Type: "start", Start: &StartConfig{
			Argv: []string{"/bin/app", "--x"}, Env: []string{"A=1"}, WorkingDir: "/srv", User: "1000:1000",
			Port: 8080, Stdio: true, Mounts: []GuestMount{{Tag: "vol0", Target: "/data", ReadOnly: true}},
			ScratchMB: 512, Net: NetConfig{Address: "10.0.2.15", Prefix: 24, Gateway: "10.0.2.2", DNS: "10.0.2.3"},
		}},
		{Type: "started"},
		{Type: "exited", Exited: &Exited{Code: 137, Signal: "SIGKILL"}},
		{Type: "stop", Stop: &Stop{GraceMS: 10000}},
		{Type: "signal", Signal: &Signal{Name: "SIGHUP"}},
		{Type: "restart"},
		{Type: "exec", Exec: &Exec{ID: "e1", Argv: []string{"ls", "-l"}}},
		{Type: "exec_status", Exec: &Exec{ID: "e1"}},
		{Type: "exec_result", ExecResult: &ExecResult{ID: "e1", Running: false, Code: 3}},
		{Type: "log", Log: &Log{Stream: "stdout", Line: []byte("hi\x00\xff"), At: at}},
		{Type: "prepare", Prepare: &PrepareConfig{
			Layers: []PrepLayer{{Digest: "sha256:abc", MediaType: "application/vnd.oci.image.layer.v1.tar+gzip"}},
			Config: json.RawMessage(`{"os":"linux"}`),
		}},
		{Type: "prepared", Prepared: &Prepared{Bytes: 1 << 33}},
		{Type: "error", Error: &Error{Code: "bad_request"}},
	}
	var buf bytes.Buffer
	for _, m := range msgs {
		if err := WriteMsg(&buf, m); err != nil {
			t.Fatalf("WriteMsg(%s): %v", m.Type, err)
		}
	}
	for _, want := range msgs {
		got, err := ReadMsg(&buf)
		if err != nil {
			t.Fatalf("ReadMsg(%s): %v", want.Type, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", want.Type, got, want)
		}
	}
	if buf.Len() != 0 {
		t.Errorf("%d unread bytes", buf.Len())
	}
	// exec_status carries only the ID on the wire.
	var b bytes.Buffer
	_ = WriteMsg(&b, Msg{Type: "exec_status", Exec: &Exec{ID: "e1"}})
	if strings.Contains(b.String(), "argv") {
		t.Errorf("exec_status payload leaks argv: %q", b.String())
	}
}

func TestReadMsgRejectsOversize(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], MaxFrame+1)
	// Only the header is present: an oversize length must fail before the
	// body is read (a body read would report a truncation instead).
	_, err := ReadMsg(bytes.NewReader(hdr[:]))
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("err = %v, want ErrFrameTooLarge", err)
	}
	big := Msg{Type: "log", Log: &Log{Stream: "stdout", Line: make([]byte, MaxFrame)}}
	if err := WriteMsg(&bytes.Buffer{}, big); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("WriteMsg oversize err = %v, want ErrFrameTooLarge", err)
	}
}

func TestReadMsgRejectsTruncated(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteMsg(&buf, Msg{Type: "stop", Stop: &Stop{GraceMS: 1}}); err != nil {
		t.Fatal(err)
	}
	full := buf.Bytes()
	for _, n := range []int{0, 2, 4, len(full) - 1} {
		if _, err := ReadMsg(bytes.NewReader(full[:n])); err == nil {
			t.Errorf("truncated to %d bytes: want error", n)
		}
	}
	// Valid length, body not JSON.
	bad := append([]byte{0, 0, 0, 3}, "abc"...)
	if _, err := ReadMsg(bytes.NewReader(bad)); err == nil {
		t.Error("garbage body: want error")
	}
}

func TestCheckHelloVersion(t *testing.T) {
	if err := CheckHello(Hello{Proto: Version}); err != nil {
		t.Errorf("matching version: %v", err)
	}
	for _, p := range []int{0, Version + 1} {
		if err := CheckHello(Hello{Proto: p}); !errors.Is(err, ErrVersion) {
			t.Errorf("proto %d: err = %v, want ErrVersion", p, err)
		}
	}
}

func TestTargetHeaderRoundTrip(t *testing.T) {
	cases := []struct {
		t    Target
		wire string
	}{
		{Target{Kind: "tcp", Port: 8080}, "tcp 8080\n"},
		{Target{Kind: "tcp", Port: 65535}, "tcp 65535\n"},
		{Target{Kind: "stdio"}, "stdio\n"},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		if err := WriteTarget(&buf, c.t); err != nil {
			t.Fatal(err)
		}
		if buf.String() != c.wire {
			t.Errorf("wire = %q, want %q", buf.String(), c.wire)
		}
		got, err := ReadTarget(bufio.NewReader(&buf))
		if err != nil || got != c.t {
			t.Errorf("ReadTarget = %+v, %v; want %+v", got, err, c.t)
		}
	}
	for _, bad := range []Target{{Kind: "udp", Port: 1}, {Kind: "tcp", Port: 0}, {Kind: "stdio", Port: 5}} {
		if err := WriteTarget(&bytes.Buffer{}, bad); err == nil {
			t.Errorf("WriteTarget(%+v): want error", bad)
		}
	}
}

func TestReadTargetRejectsGarbage(t *testing.T) {
	for _, in := range []string{
		"tcp 0\n", "tcp 70000\n", "udp 1\n", "tcp\n", "tcp x\n", "stdio 1\n", "tcp 1 2\n", "\n",
		strings.Repeat("a", 40),
		strings.Repeat("a", 40) + "\n",
		"tcp 80",
	} {
		if _, err := ReadTarget(bufio.NewReader(strings.NewReader(in))); err == nil {
			t.Errorf("ReadTarget(%q): want error", in)
		}
	}
}

func TestTargetReply(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteTargetReply(&buf, "ok"); err != nil || buf.String() != "ok\n" {
		t.Fatalf("ok reply = %q, %v", buf.String(), err)
	}
	if err := ReadTargetReply(bufio.NewReader(&buf)); err != nil {
		t.Errorf("ok: %v", err)
	}
	buf.Reset()
	if err := WriteTargetReply(&buf, "refused"); err != nil || buf.String() != "err refused\n" {
		t.Fatalf("err reply = %q, %v", buf.String(), err)
	}
	err := ReadTargetReply(bufio.NewReader(&buf))
	var re *ReplyError
	if !errors.As(err, &re) || re.Code != "refused" {
		t.Errorf("err = %v, want ReplyError{refused}", err)
	}
	for _, in := range []string{"", "ok", "err\n", "nope\n", strings.Repeat("e", 100) + "\n"} {
		if err := ReadTargetReply(bufio.NewReader(strings.NewReader(in))); err == nil {
			t.Errorf("ReadTargetReply(%q): want error", in)
		}
	}
	if err := WriteTargetReply(&bytes.Buffer{}, "bad code\n"); err == nil {
		t.Error("code with whitespace: want error")
	}
	// Reply codes follow the gateway's reason grammar ^[a-z_]{1,64}$: no digits.
	if err := WriteTargetReply(&bytes.Buffer{}, "e1"); err == nil {
		t.Error("code with a digit: want error")
	}
	if err := ReadTargetReply(bufio.NewReader(strings.NewReader("err e1\n"))); !errors.Is(err, ErrBadReply) {
		t.Errorf("reply code with a digit = %v, want ErrBadReply", err)
	}
}

func TestGuestFailureCodes(t *testing.T) {
	for _, code := range GuestFailureCodes() {
		if !validErrorCode(code) || !IsGuestFailureCode(code) {
			t.Errorf("guest failure code %q breaks the grammar or the set", code)
		}
	}
	for _, code := range []string{"", "busy", "Start_failed", "rootfs_no_space2"} {
		if IsGuestFailureCode(code) {
			t.Errorf("IsGuestFailureCode(%q) = true", code)
		}
	}
}

func TestMsgValidate(t *testing.T) {
	valid := []Msg{
		{Type: "hello", Hello: &Hello{Proto: Version}},
		{Type: "hello_ok", Hello: &Hello{Proto: Version}},
		{Type: "start", Start: &StartConfig{}},
		{Type: "started"},
		{Type: "exited", Exited: &Exited{Code: 1}},
		{Type: "stop", Stop: &Stop{GraceMS: 10}},
		{Type: "stop"},
		{Type: "restart"},
		{Type: "restart", Stop: &Stop{}},
		{Type: "signal", Signal: &Signal{Name: "TERM"}},
		{Type: "exec", Exec: &Exec{ID: "e"}},
		{Type: "exec_status", Exec: &Exec{ID: "e"}},
		{Type: "exec_result", ExecResult: &ExecResult{ID: "e"}},
		{Type: "log", Log: &Log{Stream: "stderr"}},
		{Type: "prepare", Prepare: &PrepareConfig{}},
		{Type: "prepared", Prepared: &Prepared{Bytes: 1}},
		{Type: "error", Error: &Error{Code: "rootfs_prepare_failed"}},
		{Type: "error", Error: &Error{Code: strings.Repeat("a", 64)}},
	}
	for _, m := range valid {
		if err := m.Validate(); err != nil {
			t.Errorf("%s: %v", m.Type, err)
		}
	}
	invalid := map[string]Msg{
		"empty type":         {},
		"unknown type":       {Type: "reboot"},
		"missing payload":    {Type: "prepared"},
		"missing hello":      {Type: "hello_ok"},
		"wrong payload":      {Type: "prepared", Error: &Error{Code: "x"}},
		"extra payload":      {Type: "prepared", Prepared: &Prepared{}, Log: &Log{}},
		"payload on started": {Type: "started", Exited: &Exited{}},
		"stop wrong payload": {Type: "stop", Signal: &Signal{}},
		"empty code":         {Type: "error", Error: &Error{}},
		"code too long":      {Type: "error", Error: &Error{Code: strings.Repeat("a", 65)}},
		"code with digit":    {Type: "error", Error: &Error{Code: "e1"}},
		"code with path":     {Type: "error", Error: &Error{Code: "/etc/passwd"}},
		"code upper":         {Type: "error", Error: &Error{Code: "ENOSPC"}},
	}
	for name, m := range invalid {
		err := m.Validate()
		if !errors.Is(err, ErrInvalidMsg) {
			t.Errorf("%s: err = %v, want ErrInvalidMsg", name, err)
			continue
		}
		if strings.Contains(err.Error(), "passwd") {
			t.Errorf("%s: error echoes untrusted input: %v", name, err)
		}
	}
}
