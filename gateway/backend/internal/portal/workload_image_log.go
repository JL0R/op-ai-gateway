// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log/slog"
)

// imageLogFields are the attributes of one workload image log line. An empty
// field is left out. None of them holds a path, a registry URL, daemon text
// or a request value: Image is the catalog name, Version the catalog version
// (a switch line, which knows only the reference, carries its index digest),
// Server, Job, Switch and Definition are gateway ids, State the entry or
// switch state and Code a fixed code or reason class.
type imageLogFields struct {
	Image, Version, Server, Job, Switch, Definition, State, Code string
}

// ImageLogFields is imageLogFields for the gateway package's import lines.
type ImageLogFields = imageLogFields

// logImageStep writes the one structured log line of a workload image step at
// level: message "workload image: <step>", with the non-empty fields as
// attributes. step is a fixed phrase, never built from a request value, and
// the error behind a failed step is not logged (its text may carry a path or
// daemon text); the tracing span of the failing call records it.
func logImageStep(ctx context.Context, level slog.Level, step string, f imageLogFields) {
	attrs := make([]slog.Attr, 0, 8)
	for _, kv := range [...]struct{ k, v string }{
		{"image", f.Image},
		{"version", f.Version},
		{"server", f.Server},
		{"job", f.Job},
		{"switch", f.Switch},
		{"definition", f.Definition},
		{"state", f.State},
		{"code", f.Code},
	} {
		if kv.v != "" {
			attrs = append(attrs, slog.String(kv.k, kv.v))
		}
	}
	slog.LogAttrs(ctx, level, "workload image: "+step, attrs...)
}

// LogImageStep is logImageStep for the gateway package's import lines.
func LogImageStep(ctx context.Context, level slog.Level, step string, f ImageLogFields) {
	logImageStep(ctx, level, step, f)
}

// imageErrCode is the fixed code logged for a failed step: the cause's text
// stays out of the line.
func imageErrCode(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "failed"
	}
}
