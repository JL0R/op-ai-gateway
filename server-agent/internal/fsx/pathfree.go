// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"syscall"
)

// Unclassified is the class PathFree gives an error it cannot name without
// the error's own text.
const Unclassified = "unclassified error"

// Classed is implemented by an error whose text the code builds from fixed
// words, codes and counts only, so it names its own class for a log line
// (PathFree returns PathFreeClass, also through wrapping).
type Classed interface {
	PathFreeClass() string
}

// pathFreeSentinels are standard-library errors whose own text names no
// path.
var pathFreeSentinels = []error{
	context.Canceled, context.DeadlineExceeded,
	io.EOF, io.ErrUnexpectedEOF, io.ErrShortWrite, io.ErrClosedPipe,
	fs.ErrNotExist, fs.ErrExist, fs.ErrPermission, fs.ErrInvalid, fs.ErrClosed,
	net.ErrClosed, errors.ErrUnsupported,
}

// PathFree is err for a log line, without the file path a *fs.PathError,
// *os.LinkError or *os.SyscallError carries or any other text a wrapper
// added (log lines may leave the host). In this order it is:
//   - the class of a Classed error in err's chain;
//   - the system error number's text, where err wraps one;
//   - the text of the first of known, then of the standard-library
//     sentinels (context, io, io/fs, net.ErrClosed), that err wraps: the
//     sentinel's own text, never err's (known must name no path);
//   - "timeout" for a net.Error that timed out, "invalid JSON" for a
//     document that does not parse or fit (encoding/json);
//   - Unclassified otherwise. The text of an unknown error is never used.
//
// A nil err is "".
func PathFree(err error, known ...error) string {
	if err == nil {
		return ""
	}
	var c Classed
	if errors.As(err, &c) {
		return c.PathFreeClass()
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	if s, ok := sentinelText(err, known); ok {
		return s
	}
	if s, ok := sentinelText(err, pathFreeSentinels); ok {
		return s
	}
	return stdClass(err)
}

// stdClass is the fixed class of a standard-library error that carries no
// errno and is no sentinel.
func stdClass(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	if errors.As(err, &se) || errors.As(err, &te) {
		return "invalid JSON"
	}
	return Unclassified
}

// sentinelText is the text of the first of sentinels err wraps.
func sentinelText(err error, sentinels []error) (string, bool) {
	for _, s := range sentinels {
		if errors.Is(err, s) {
			return s.Error(), true
		}
	}
	return "", false
}
