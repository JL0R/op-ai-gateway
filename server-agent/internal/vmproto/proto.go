// Package vmproto is the vsock protocol shared by the ServerAgent and the
// in-guest init (op-guest). The control channel carries length-prefixed JSON
// messages; the data channel opens with a one-line target header and a one-line
// reply, then becomes a raw byte stream.
//
// It is a stdlib-only leaf so both binaries can import it without dragging in
// anything else.
package vmproto

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Version is the protocol version both sides must speak.
const Version = 1

// ControlPort and DataPort are the vsock ports the guest listens on.
const (
	ControlPort uint32 = 1024
	DataPort    uint32 = 1025
)

// MaxFrame is the largest accepted control frame body in bytes.
const MaxFrame = 1 << 20

const (
	maxTargetLine = 32
	maxReplyLine  = 80
	maxReplyCode  = 64
)

var (
	// ErrFrameTooLarge reports a control frame above MaxFrame.
	ErrFrameTooLarge = errors.New("vmproto: frame too large")
	// ErrVersion reports a protocol version mismatch.
	ErrVersion = errors.New("vmproto: protocol version mismatch")
	// ErrBadTarget reports a malformed data-channel target header.
	ErrBadTarget = errors.New("vmproto: bad target header")
	// ErrBadReply reports a malformed data-channel reply.
	ErrBadReply = errors.New("vmproto: bad target reply")
	// ErrInvalidMsg reports a control message that fails Validate.
	ErrInvalidMsg = errors.New("vmproto: invalid message")
)

// ReplyError is the refusal a guest sends in answer to a target header.
type ReplyError struct{ Code string }

func (e *ReplyError) Error() string { return "vmproto: target refused: " + e.Code }

// Msg is one control message. Type selects which payload field is set:
// hello hello_ok start started exited stop signal restart exec exec_status
// exec_result log prepare prepared error.
type Msg struct {
	Type       string         `json:"type"`
	Hello      *Hello         `json:"hello,omitempty"`
	Start      *StartConfig   `json:"start,omitempty"`
	Exited     *Exited        `json:"exited,omitempty"`
	Stop       *Stop          `json:"stop,omitempty"`
	Signal     *Signal        `json:"signal,omitempty"`
	Exec       *Exec          `json:"exec,omitempty"`
	ExecResult *ExecResult    `json:"exec_result,omitempty"`
	Log        *Log           `json:"log,omitempty"`
	Prepare    *PrepareConfig `json:"prepare,omitempty"`
	Prepared   *Prepared      `json:"prepared,omitempty"`
	Error      *Error         `json:"error,omitempty"`
}

// Hello opens the control channel.
type Hello struct {
	Proto      int    `json:"proto"`
	InstanceID string `json:"instance_id"`
}

// StartConfig tells the guest what to run.
type StartConfig struct {
	Argv       []string     `json:"argv,omitempty"`
	Env        []string     `json:"env,omitempty"`
	WorkingDir string       `json:"working_dir,omitempty"`
	User       string       `json:"user,omitempty"`
	Port       int          `json:"port,omitempty"`
	Stdio      bool         `json:"stdio,omitempty"`
	Mounts     []GuestMount `json:"mounts,omitempty"`
	ScratchMB  int          `json:"scratch_mb,omitempty"`
	Net        NetConfig    `json:"net"`
}

// GuestMount is a virtiofs share the guest mounts at Target.
type GuestMount struct {
	Tag      string `json:"tag"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// NetConfig is the guest's static IPv4 configuration
// (10.0.2.15/24, gateway 10.0.2.2, DNS 10.0.2.3).
type NetConfig struct {
	Address string `json:"address"`
	Prefix  int    `json:"prefix"`
	Gateway string `json:"gateway"`
	DNS     string `json:"dns"`
}

// Exited reports that the workload process ended.
type Exited struct {
	Code   int    `json:"code"`
	Signal string `json:"signal,omitempty"`
}

// Stop asks the guest to stop the workload, SIGKILLing after GraceMS.
type Stop struct {
	GraceMS int `json:"grace_ms"`
}

// Signal forwards a signal to the workload.
type Signal struct {
	Name string `json:"name"`
}

// Exec runs a command in the guest. It is also the payload of exec_status,
// where only ID is set.
type Exec struct {
	ID   string   `json:"id"`
	Argv []string `json:"argv,omitempty"`
}

// ExecResult is the reply to exec and to exec_status.
type ExecResult struct {
	ID      string `json:"id"`
	Running bool   `json:"running,omitempty"`
	Code    int    `json:"code"`
}

// Log is one line of workload output; Stream is "stdout" or "stderr".
type Log struct {
	Stream string    `json:"stream"`
	Line   []byte    `json:"line"`
	At     time.Time `json:"at"`
}

// PrepareConfig asks a preparation VM to build a rootfs from image layers.
type PrepareConfig struct {
	Layers []PrepLayer     `json:"layers"`
	Config json.RawMessage `json:"config,omitempty"`
}

// PrepLayer names one layer blob by digest and media type.
type PrepLayer struct {
	Digest    string `json:"digest"`
	MediaType string `json:"media_type"`
}

// Prepared reports the size of the finished rootfs.
type Prepared struct {
	Bytes int64 `json:"bytes"`
}

// Error is a stable, path-free failure code.
type Error struct {
	Code string `json:"code"`
}

// The guest's codes for a failed start or prepare. The agent logs them with
// the instance; the gateway sees only start_failed or rootfs_prepare_failed.
const (
	CodeSetupFailed         = "setup_failed"     // mounts, network or hostname
	CodeBadImageConfig      = "bad_image_config" // /.op/config.json unreadable
	CodeUserUnknown         = "user_unknown"     // the user or group is not in the image
	CodeWorkdirMissing      = "workdir_missing"  // the working dir cannot be created
	CodeExecNotFound        = "exec_not_found"   // argv[0] is not in the image or PATH
	CodeStartFailed         = "start_failed"     // any other start failure
	CodeRootfsNoSpace       = "rootfs_no_space"  // the rootfs image is full
	CodeLayerInvalid        = "layer_invalid"    // a layer is malformed or escapes the root
	CodeRootfsPrepareFailed = "rootfs_prepare_failed"
)

var guestFailureCodes = []string{
	CodeSetupFailed, CodeBadImageConfig, CodeUserUnknown, CodeWorkdirMissing, CodeExecNotFound,
	CodeStartFailed, CodeRootfsNoSpace, CodeLayerInvalid, CodeRootfsPrepareFailed,
}

// GuestFailureCodes lists the guest's start and prepare failure codes.
func GuestFailureCodes() []string { return append([]string(nil), guestFailureCodes...) }

// IsGuestFailureCode reports whether code is one of GuestFailureCodes, so a
// caller logs only codes it knows, never guest-chosen text.
func IsGuestFailureCode(code string) bool {
	for _, c := range guestFailureCodes {
		if c == code {
			return true
		}
	}
	return false
}

// payloadRule names the payload field a message Type carries ("" = none)
// and whether it may be absent.
type payloadRule struct {
	field    string
	optional bool
}

// msgPayloads is the known set of Types. stop and restart may omit their
// Stop payload (the guest then applies its default grace).
var msgPayloads = map[string]payloadRule{
	"hello":       {field: "hello"},
	"hello_ok":    {field: "hello"},
	"start":       {field: "start"},
	"started":     {},
	"exited":      {field: "exited"},
	"stop":        {field: "stop", optional: true},
	"restart":     {field: "stop", optional: true},
	"signal":      {field: "signal"},
	"exec":        {field: "exec"},
	"exec_status": {field: "exec"},
	"exec_result": {field: "exec_result"},
	"log":         {field: "log"},
	"prepare":     {field: "prepare"},
	"prepared":    {field: "prepared"},
	"error":       {field: "error"},
}

// setPayloads lists the payload fields of m that are set.
func (m Msg) setPayloads() []string {
	var s []string
	for _, p := range []struct {
		name string
		set  bool
	}{
		{"hello", m.Hello != nil},
		{"start", m.Start != nil},
		{"exited", m.Exited != nil},
		{"stop", m.Stop != nil},
		{"signal", m.Signal != nil},
		{"exec", m.Exec != nil},
		{"exec_result", m.ExecResult != nil},
		{"log", m.Log != nil},
		{"prepare", m.Prepare != nil},
		{"prepared", m.Prepared != nil},
		{"error", m.Error != nil},
	} {
		if p.set {
			s = append(s, p.name)
		}
	}
	return s
}

// validErrorCode reports whether code matches ^[a-z_]{1,64}$.
func validErrorCode(code string) bool {
	if code == "" || len(code) > maxReplyCode {
		return false
	}
	for _, c := range code {
		if (c < 'a' || c > 'z') && c != '_' {
			return false
		}
	}
	return true
}

// Validate checks a message read from an untrusted peer: Type is known, the
// payload that Type carries is present (unless optional) and no other is,
// and an Error code matches ^[a-z_]{1,64}$. The error never quotes the
// message, so it is safe to log or forward.
func (m Msg) Validate() error {
	rule, ok := msgPayloads[m.Type]
	if !ok {
		return fmt.Errorf("%w: unknown type", ErrInvalidMsg)
	}
	set := m.setPayloads()
	switch {
	case len(set) > 1:
		return fmt.Errorf("%w: more than one payload", ErrInvalidMsg)
	case len(set) == 1 && set[0] != rule.field:
		return fmt.Errorf("%w: payload does not match the type", ErrInvalidMsg)
	case len(set) == 0 && rule.field != "" && !rule.optional:
		return fmt.Errorf("%w: payload missing", ErrInvalidMsg)
	}
	if m.Error != nil && !validErrorCode(m.Error.Code) {
		return fmt.Errorf("%w: bad error code", ErrInvalidMsg)
	}
	return nil
}

// WriteMsg writes m as a 4-byte big-endian length followed by its JSON.
func WriteMsg(w io.Writer, m Msg) error {
	body, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("vmproto: encode %q: %w", m.Type, err)
	}
	if len(body) > MaxFrame {
		return ErrFrameTooLarge
	}
	frame := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(frame, uint32(len(body)))
	copy(frame[4:], body)
	_, err = w.Write(frame)
	return err
}

// ReadMsg reads one frame. A length above MaxFrame fails before the body is
// read; a short header or body is an error.
func ReadMsg(r io.Reader) (Msg, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Msg{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > MaxFrame {
		return Msg{}, ErrFrameTooLarge
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return Msg{}, err
	}
	var m Msg
	if err := json.Unmarshal(body, &m); err != nil {
		return Msg{}, fmt.Errorf("vmproto: decode frame: %w", err)
	}
	return m, nil
}

// CheckHello returns ErrVersion unless h speaks this package's Version.
func CheckHello(h Hello) error {
	if h.Proto != Version {
		return fmt.Errorf("%w: got %d, want %d", ErrVersion, h.Proto, Version)
	}
	return nil
}

// Target is where a data-channel connection should be spliced: "tcp" to a
// port inside the guest, or "stdio" to the workload's stdin/stdout.
type Target struct {
	Kind string
	Port int
}

// WriteTarget writes the one-line header "tcp <port>\n" or "stdio\n".
func WriteTarget(w io.Writer, t Target) error {
	var line string
	switch {
	case t.Kind == "tcp" && t.Port >= 1 && t.Port <= 65535:
		line = "tcp " + strconv.Itoa(t.Port) + "\n"
	case t.Kind == "stdio" && t.Port == 0:
		line = "stdio\n"
	default:
		return ErrBadTarget
	}
	_, err := io.WriteString(w, line)
	return err
}

// readLine reads up to limit bytes including the newline and returns the line
// without it. Nothing beyond the newline is consumed.
func readLine(r *bufio.Reader, limit int, bad error) (string, error) {
	buf := make([]byte, 0, limit)
	for len(buf) < limit {
		b, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", fmt.Errorf("%w: truncated", bad)
			}
			return "", err
		}
		if b == '\n' {
			return string(buf), nil
		}
		buf = append(buf, b)
	}
	return "", fmt.Errorf("%w: line too long", bad)
}

// ReadTarget reads a header of at most 32 bytes.
func ReadTarget(r *bufio.Reader) (Target, error) {
	line, err := readLine(r, maxTargetLine, ErrBadTarget)
	if err != nil {
		return Target{}, err
	}
	fields := strings.Split(line, " ")
	switch {
	case len(fields) == 1 && fields[0] == "stdio":
		return Target{Kind: "stdio"}, nil
	case len(fields) == 2 && fields[0] == "tcp":
		p, err := strconv.Atoi(fields[1])
		if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != fields[1] {
			return Target{}, fmt.Errorf("%w: bad port", ErrBadTarget)
		}
		return Target{Kind: "tcp", Port: p}, nil
	}
	return Target{}, ErrBadTarget
}

// validReplyCode is the error-code grammar ^[a-z_]{1,64}$, the gateway's
// reason grammar too, so a reply code can be forwarded unchanged.
func validReplyCode(code string) bool { return validErrorCode(code) }

// WriteTargetReply answers a target header: code "ok" writes "ok\n", any
// other code writes "err <code>\n". A code is [a-z_]{1,64}.
func WriteTargetReply(w io.Writer, code string) error {
	if !validReplyCode(code) {
		return ErrBadReply
	}
	line := "err " + code + "\n"
	if code == "ok" {
		line = "ok\n"
	}
	_, err := io.WriteString(w, line)
	return err
}

// ReadTargetReply returns nil for "ok" and a *ReplyError for "err <code>".
func ReadTargetReply(r *bufio.Reader) error {
	line, err := readLine(r, maxReplyLine, ErrBadReply)
	if err != nil {
		return err
	}
	if line == "ok" {
		return nil
	}
	if code, ok := strings.CutPrefix(line, "err "); ok && validReplyCode(code) {
		return &ReplyError{Code: code}
	}
	return ErrBadReply
}
