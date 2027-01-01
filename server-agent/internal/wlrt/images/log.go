package images

import (
	"context"
	"log/slog"
)

// imageLogFields are the attributes of one image log line. An empty field is
// left out. None of them holds a path, a registry URL, daemon text or a
// request value: Image is the name, Version the catalog version, Job the job
// ids, State the entry state and Code a fixed code or reason class.
type imageLogFields struct {
	Image, Version, Job, State, Code string
}

// logImageStep writes the one structured log line of an image step: message
// "workload image: <step>", with the non-empty fields as attributes. step is
// a fixed phrase, never built from a request value.
func logImageStep(level slog.Level, step string, f imageLogFields) {
	attrs := make([]slog.Attr, 0, 5)
	for _, kv := range [...]struct{ k, v string }{
		{"image", f.Image}, {"version", f.Version}, {"job", f.Job}, {"state", f.State}, {"code", f.Code},
	} {
		if kv.v != "" {
			attrs = append(attrs, slog.String(kv.k, kv.v))
		}
	}
	slog.LogAttrs(context.Background(), level, "workload image: "+step, attrs...)
}
