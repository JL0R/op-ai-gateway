package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestLogTrustedProxyHopsNamesTheEffectiveCount pins the startup line that
// makes a wrong OP_AI_GATEWAY_TRUSTED_PROXY_HOPS visible: it carries the count
// client IPs are actually read with, so 0 or a negative value shows as 1.
func TestLogTrustedProxyHopsNamesTheEffectiveCount(t *testing.T) {
	for _, tc := range []struct {
		configured int
		want       string
	}{
		{configured: 2, want: "trusted_proxy_hops=2"},
		{configured: 1, want: "trusted_proxy_hops=1"},
		{configured: 0, want: "trusted_proxy_hops=1"},
		{configured: -3, want: "trusted_proxy_hops=1"},
	} {
		var buf bytes.Buffer
		logTrustedProxyHops(slog.New(slog.NewTextHandler(&buf, nil)), tc.configured)
		out := buf.String()
		if strings.Count(out, "\n") != 1 || !strings.Contains(out, "level=INFO") || !strings.Contains(out, tc.want) {
			t.Errorf("configured %d: log = %q, want one INFO line with %s", tc.configured, out, tc.want)
		}
	}
}
