// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"op-ai-server-agent/internal/resumable"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Limits shared by the outbound downloads (Hugging Face and GitHub).
const (
	fetchCopyBufSize = 1 << 20
	fetchDrainSize   = 64 << 10
)

// fetchError is a classified failure of an outbound request (Hugging Face or
// GitHub). Its message is a fixed English text: never a URL, a response body
// or a token.
type fetchError struct {
	code       string
	msg        string
	retryable  bool
	retryAfter time.Duration
	// waitMax caps retryAfter (0 = hfRetryAfterMax). free marks a retry
	// that is not a failed attempt: a rate limit waiting for its reset.
	waitMax time.Duration
	free    bool
	// resetAt is when a rate limit resets (GitHub), zero when unknown.
	resetAt time.Time
}

func (e *fetchError) Error() string { return e.code + ": " + e.msg }

func fetchFail(code, msg string) *fetchError { return &fetchError{code: code, msg: msg} }

func fetchRetryable(code, msg string) *fetchError {
	return &fetchError{code: code, msg: msg, retryable: true}
}

// transportKind classifies a transport failure without any of its text:
// timeout, dns, tls, refused, reset, the net.OpError operation, or other.
func transportKind(err error) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var invalidErr x509.CertificateInvalidError
	var recErr tls.RecordHeaderError
	var opErr *net.OpError
	var ne net.Error
	switch {
	case errors.As(err, &dnsErr):
		return "dns"
	case errors.As(err, &certErr), errors.As(err, &hostErr), errors.As(err, &authErr),
		errors.As(err, &invalidErr), errors.As(err, &recErr):
		return "tls"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case errors.As(err, &opErr):
		return opErr.Op
	}
	return "other"
}

// retryAfter parses a Retry-After value (seconds or an HTTP date); 0 when
// absent or invalid.
func retryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// downloadCodes are the error codes a download reports, per source.
type downloadCodes struct {
	unavailable, sizeMismatch, noSpace, ioFailed string
}

// rangeDownload fetches one file body of a source with Range resume. The
// source supplies its request builder (token policy), its client (redirect
// policy), its status mapping and its error codes.
type rangeDownload struct {
	codes           downloadCodes
	newRequest      func(ctx context.Context, u string) (*http.Request, error)
	do              func(*http.Request) (*http.Response, error)
	status          func(*http.Response) *fetchError
	checkpointEvery int64
	idle            time.Duration
}

// fetch appends the rest of the size-byte file at u to dst, resuming at
// dst.Offset() with a Range request (206 continues, 200 starts over at 0). It
// never writes past size: a longer body is the size-mismatch code. dst is
// checkpointed every checkpointEvery bytes and at the end; progress gets
// dst's offset after every write (and after a reset). A stalled body (no
// bytes for the idle timeout) and a dropped connection are retryable
// fetchErrors; the caller resumes from dst.Offset().
func (d rangeDownload) fetch(ctx context.Context, u string, size int64, dst *resumable.File, progress func(int64)) error {
	reset := func() error { return resetDownload(dst, progress, d.codes) }
	rctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := d.newRequest(rctx, u)
	if err != nil {
		return err
	}
	offset := dst.Offset()
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	resp, err := d.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := d.accept(resp, offset, reset); err != nil {
		return err
	}
	remaining := size - dst.Offset()
	if resp.ContentLength >= 0 && resp.ContentLength != remaining {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, fetchDrainSize))
		return fetchFail(d.codes.sizeMismatch, "file size differs from its listed size")
	}
	idle := time.AfterFunc(d.idle, func() { cancel(errDownloadStalled) })
	defer idle.Stop()
	if err := d.copyBody(ctx, rctx, resp.Body, dst, size, progress, idle); err != nil {
		return err
	}
	// Exactly size bytes are on disk; anything more in the body is a lie
	// about the size, never written.
	var one [1]byte
	if n, _ := io.ReadFull(resp.Body, one[:]); n > 0 {
		return fetchFail(d.codes.sizeMismatch, "file is longer than its listed size")
	}
	if err := dst.Checkpoint(); err != nil {
		return writeFailure(err, d.codes)
	}
	return nil
}

// resetDownload truncates dst to empty and reports offset 0.
func resetDownload(dst *resumable.File, progress func(int64), codes downloadCodes) error {
	if err := dst.Reset(); err != nil {
		return writeFailure(err, codes)
	}
	progress(0)
	return nil
}

// accept checks the response status against the requested offset: a 206
// must start exactly there (else the file restarts and the attempt is
// retryable), a 200 starts the file over, a 416 means the file is shorter
// than listed, and anything else is the source's status error.
func (d rangeDownload) accept(resp *http.Response, offset int64, reset func() error) error {
	switch {
	case resp.StatusCode == http.StatusPartialContent && offset > 0:
		if start, ok := contentRangeStart(resp.Header.Get("Content-Range")); !ok || start != offset {
			// Not the range asked for: start over without a range.
			if err := reset(); err != nil {
				return err
			}
			return fetchRetryable(d.codes.unavailable, "unexpected partial response; restarting the file")
		}
	case resp.StatusCode == http.StatusOK:
		if offset > 0 {
			if err := reset(); err != nil {
				return err
			}
		}
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, fetchDrainSize))
		return fetchFail(d.codes.sizeMismatch, "file is shorter than its listed size")
	default:
		return d.status(resp)
	}
	return nil
}

// copyBody copies body into dst until dst holds size bytes, never past it,
// resetting the idle timer on every read that brings bytes and checkpointing
// every checkpointEvery bytes.
func (d rangeDownload) copyBody(ctx, rctx context.Context, body io.Reader, dst *resumable.File, size int64, progress func(int64), idle *time.Timer) error {
	buf := make([]byte, fetchCopyBufSize)
	var sinceCheckpoint int64
	for dst.Offset() < size {
		want := min(int64(len(buf)), size-dst.Offset())
		n, rerr := body.Read(buf[:want])
		if n > 0 {
			idle.Reset(d.idle)
			if err := d.writeChunk(dst, buf[:n], &sinceCheckpoint, progress); err != nil {
				return err
			}
		}
		if rerr != nil {
			return d.readEnd(ctx, rctx, rerr, dst.Offset() < size)
		}
	}
	return nil
}

// writeChunk appends p to dst, reports the new offset and checkpoints once
// sinceCheckpoint reaches checkpointEvery.
func (d rangeDownload) writeChunk(dst *resumable.File, p []byte, sinceCheckpoint *int64, progress func(int64)) error {
	if _, err := dst.Write(p); err != nil {
		return writeFailure(err, d.codes)
	}
	progress(dst.Offset())
	*sinceCheckpoint += int64(len(p))
	if *sinceCheckpoint >= d.checkpointEvery {
		if err := dst.Checkpoint(); err != nil {
			return writeFailure(err, d.codes)
		}
		*sinceCheckpoint = 0
	}
	return nil
}

// readEnd classifies the read error that ended a body copy: an EOF short of
// the listed size is the size-mismatch code, an EOF at it is no error, and
// anything else is the caller's cancellation or a retryable stall or drop.
func (d rangeDownload) readEnd(ctx, rctx context.Context, rerr error, short bool) error {
	if errors.Is(rerr, io.EOF) && short {
		return fetchFail(d.codes.sizeMismatch, "file is shorter than its listed size")
	}
	if errors.Is(rerr, io.EOF) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(context.Cause(rctx), errDownloadStalled) {
		return fetchRetryable(d.codes.unavailable, "download stalled")
	}
	return fetchRetryable(d.codes.unavailable, "download interrupted")
}

var errDownloadStalled = errors.New("storage: download stalled")

// writeFailure classifies a local write or checkpoint error.
func writeFailure(err error, codes downloadCodes) *fetchError {
	if isNoSpace(err) {
		return fetchFail(codes.noSpace, "the storage volume is full")
	}
	slog.Warn("storage: writing a download to staging failed", "error", logErr(err))
	return fetchFail(codes.ioFailed, "staging could not be written")
}

// contentRangeStart parses the first byte position of "bytes a-b/c".
func contentRangeStart(v string) (int64, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(v), "bytes ")
	if !ok {
		return 0, false
	}
	a, _, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
