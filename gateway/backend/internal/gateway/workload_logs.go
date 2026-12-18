// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"log/slog"
	"op-ai-gateway/internal/portal"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Container log streaming mirrors the managed-process log relay
// (runtime_logs.go) and carries the same safety rule: container output is held
// in volatile memory only for as long as it takes to hand it to a connected
// viewer. It is never stored, never written to disk, and no log line ever
// contains any part of it. The fan-out machinery is the same registry, keyed
// (server id, container id): a viewer arriving bumps the container's epoch and
// the agent is told the full watch set, so an unwatched container streams
// nothing.

// workloadLogMaxTextBytes clamps one entry's text. The agent's own line cap is
// far below it; this is a guard against a hostile or broken agent.
const workloadLogMaxTextBytes = 64 << 10

// Entry streams an agent may report.
const (
	workloadLogStreamStdout = "stdout"
	workloadLogStreamStderr = "stderr"
	workloadLogStreamEvent  = "event"
)

// workloadLogEvents is the closed set of markers on the event stream. A marker
// is typed: it carries no free text, so a container cannot make the portal
// show a gateway-authored-looking sentence.
var workloadLogEvents = map[string]bool{"started": true, "exited": true, "stopped": true, "dropped": true}

// workloadLogWatchFrame is the workload_log_config payload: the full set of
// containers whose output the agent should stream, and a snapshot epoch each
// (see runtimeLogWatchFrame for what the epoch means).
type workloadLogWatchFrame struct {
	ContainerIDs []string          `json:"container_ids"`
	Epochs       map[string]uint64 `json:"epochs,omitempty"`
}

// WorkloadLogEntryDTO is one unit of container output as a portal viewer sees
// it. ExitCode is set on an "exited" marker only, and only when the agent
// reported one (absent = unknown, never 0); DroppedBytes means "this many
// bytes are missing immediately before this entry".
type WorkloadLogEntryDTO struct {
	At           string `json:"at,omitempty"`
	Stream       string `json:"stream"`
	Text         string `json:"text,omitempty"`
	Event        string `json:"event,omitempty"`
	ExitCode     *int   `json:"exit_code,omitempty"`
	DroppedBytes int64  `json:"dropped_bytes,omitempty"`
}

// WorkloadLogBatchDTO is one SSE `log` frame.
type WorkloadLogBatchDTO struct {
	Entries    []WorkloadLogEntryDTO `json:"entries"`
	Scrollback bool                  `json:"scrollback,omitempty"`
}

type workloadLogEntryIn struct {
	At       string `json:"at"`
	Stream   string `json:"stream"`
	Text     string `json:"text"`
	Event    string `json:"event"`
	ExitCode *int   `json:"exit_code"`
}

type workloadLogFrameIn struct {
	ContainerID string               `json:"container_id"`
	Scrollback  bool                 `json:"scrollback"`
	More        bool                 `json:"more"`
	Entries     []workloadLogEntryIn `json:"entries"`
}

// workloadLogState answers "can this server's agent stream container logs
// right now": offline (no agent connection), unsupported (connected, but it
// does not declare workload_docker) or streaming. The connection check comes
// first for the reason given on runtimeLogState.
func (s *Server) workloadLogState(serverID string) string {
	if !s.AgentStreams.hasConn(serverID) {
		return runtimeLogStateOffline
	}
	if !s.AgentFeatures.Has(serverID, portal.AgentFeatureWorkloadDocker) {
		return runtimeLogStateUnsupported
	}
	return runtimeLogStateStreaming
}

// ingestWorkloadLog handles one workload_log frame: parse, clamp, sanitize,
// publish. Relay only: no store call, no error return, and nothing from the
// entries is ever logged.
func (s *Server) ingestWorkloadLog(serverID string, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var in workloadLogFrameIn
	if err := json.Unmarshal(raw, &in); err != nil {
		// The error text is not logged: a decode error can quote the input.
		slog.Debug("agent stream: invalid workload_log frame", "server_id", serverID)
		return
	}
	id := clampString(in.ContainerID, runtimeLogMaxSpecIDLen)
	if id == "" {
		return
	}
	if len(in.Entries) > runtimeLogMaxEntries {
		in.Entries = in.Entries[:runtimeLogMaxEntries]
	}
	batch := RuntimeLogBatchDTO{SpecID: id, Scrollback: in.Scrollback, More: in.More, Entries: make([]RuntimeLogEntryDTO, 0, len(in.Entries))}
	for _, e := range in.Entries {
		if entry, ok := sanitizeWorkloadLogEntry(e); ok {
			batch.Entries = append(batch.Entries, entry)
		}
	}
	s.WorkloadLogs.publish(serverID, batch)
}

// sanitizeWorkloadLogEntry clamps one entry of a workload_log frame; ok is
// false for an unknown stream or event, which is dropped.
func sanitizeWorkloadLogEntry(e workloadLogEntryIn) (RuntimeLogEntryDTO, bool) {
	entry := RuntimeLogEntryDTO{At: clampString(e.At, runtimeLogMaxAtLen), Stream: e.Stream}
	switch e.Stream {
	case workloadLogStreamStdout, workloadLogStreamStderr:
		entry.Text = clampText(e.Text, workloadLogMaxTextBytes)
	case workloadLogStreamEvent:
		if !workloadLogEvents[e.Event] {
			return entry, false
		}
		entry.Event = e.Event
		switch e.Event {
		case "exited":
			if e.ExitCode != nil {
				entry.ExitCode, entry.exitCodeKnown = *e.ExitCode, true
			}
		case "dropped":
			entry.DroppedBytes = workloadLogDroppedBytes(e.Text)
		}
	default:
		return entry, false
	}
	return entry, true
}

// workloadLogDroppedBytes reads the count of a "dropped" event: the agent
// words it ("N bytes dropped"); only a positive number is relayed, as a typed
// field (0 otherwise).
func workloadLogDroppedBytes(text string) int64 {
	if f := strings.Fields(text); len(f) > 0 {
		if n, err := strconv.ParseInt(f[0], 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// workloadBatchOf converts a fan-out batch to the portal shape.
func workloadBatchOf(b RuntimeLogBatchDTO) WorkloadLogBatchDTO {
	out := WorkloadLogBatchDTO{Scrollback: b.Scrollback, Entries: make([]WorkloadLogEntryDTO, 0, len(b.Entries))}
	for _, e := range b.Entries {
		entry := WorkloadLogEntryDTO{At: e.At, Stream: e.Stream, Text: e.Text, Event: e.Event, DroppedBytes: e.DroppedBytes}
		if e.Event == "exited" && e.exitCodeKnown {
			code := e.ExitCode
			entry.ExitCode = &code
		}
		out.Entries = append(out.Entries, entry)
	}
	return out
}

// clampText truncates s to at most n bytes without splitting a rune.
func clampText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
