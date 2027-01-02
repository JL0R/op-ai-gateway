// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/account"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/certissue"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/logbuffer"
	"op-ai-gateway/internal/mail"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/tracing"
	"op-ai-gateway/internal/usage"
	"op-ai-gateway/internal/vendorauth"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
)

var requestIDCounter uint64

const maxJSONBodyBytes int64 = 1 << 20

// defaultCaptureMaxBytes bounds each captured body when ServerDeps.CaptureMaxBytes
// is unset (0). Mirrors config default OP_AI_GATEWAY_CAPTURE_MAX_BYTES = 1 MB.
const defaultCaptureMaxBytes = 1 << 20

// DefaultMaxChatAudioBytes is the default total-audio cap for one chat run (#279)
// when ServerDeps.MaxChatAudioBytes is unset (<= 0): the most decoded PCM bytes
// (the audio itself, not its WAV headers) the run executor keeps across all of a
// run's audio blobs, each of which is still bounded by the per-blob cap. Mirrors config default
// OP_AI_GATEWAY_MAX_CHAT_AUDIO_BYTES = 256 MiB (config cannot import this package,
// so it holds the literal).
const DefaultMaxChatAudioBytes = 256 << 20

// msgUserNotFound is the shared 404 message below; the API *code* differs by
// call site (portal.user_not_found/admin.user_not_found/limit.user_not_found)
// and is intentionally NOT unified.
const msgUserNotFound = "user not found"

// healthzPath is the unauthenticated liveness path registered on both muxes
// and special-cased (bypasses the access log/tracing) below.
const healthzPath = "/healthz"

// CaptureStore persists an encrypted request/response capture blob (write side).
// It is optional and fail-closed: gateway.New must NOT auto-default it (unlike
// UsageEvents), so a nil Captures leaves the capture write path a no-op.
type CaptureStore interface {
	SaveCapture(ctx context.Context, capture store.Capture) error
}

// userLookup resolves a user id to a store.User for the internal trusted-
// loopback principal. Will be wired to the account/store lookup in a later
// task; a nil value disables the internal-auth branch (fail-closed).
type userLookup interface {
	UserByID(ctx context.Context, id string) (store.User, error)
}

type ServerDeps struct {
	// ListenAddrs are the host:port strings the gateway listens on (public and
	// agent listeners). web_fetch refuses them as destinations.
	ListenAddrs []string
	Tokens      auth.BearerStore
	Usage       usage.Store
	UsageEvents *usage.Broker
	Captures    CaptureStore
	Provider    provider.Client
	Routes      routing.Store
	Resolver    *routing.Resolver
	// LastUsedModelWriter persists the effective model of a token's last
	// SUCCESSFULLY routed request (see Server.resolveTarget, the single seam
	// that calls it). Wired in cmd/gateway/main.go to the driver's
	// SetTokenLastUsedModel (store.SQLStore or portal.MemoryDirectory). Nil
	// disables the marker entirely — resolveTarget is nil-safe.
	LastUsedModelWriter func(ctx context.Context, tokenID, model string) error
	Portal              portal.API
	Account             account.API
	CookieSecure        bool
	SessionMaxAge       time.Duration
	PublicURL           string
	// TrustedProxyHops is the number of trusted reverse proxies in front of the
	// gateway that append to X-Forwarded-For (OP_AI_GATEWAY_TRUSTED_PROXY_HOPS);
	// 0 reads as 1, the bundled nginx.
	TrustedProxyHops  int
	StreamIdleTimeout time.Duration
	// VoiceCoLoadTimeout bounds the Voice Chat co-load gate of POST
	// /api/portal/voice-chat-ticket, which can cold-start three models (config
	// OP_AI_GATEWAY_VOICE_COLOAD_TIMEOUT). <= 0 defaults in New to
	// DefaultVoiceCoLoadTimeout.
	VoiceCoLoadTimeout time.Duration
	// VoiceTiming is the Voice Chat state machine's turn-detection and half-duplex timing
	// (config OP_AI_GATEWAY_VOICE_*). Each zero field defaults in New to its Voice*Ms
	// default, so a bare ServerDeps gets the built-in timing.
	VoiceTiming VoiceTiming
	// VoicePrewarmEnabled turns on the Voice Chat session-open TTS pre-warm (#342, config
	// OP_AI_GATEWAY_VOICE_PREWARM, default on): the ticket endpoint fires one unbilled priming
	// synthesis for the session's voice once the co-load gate has passed. The zero value is OFF,
	// so a bare ServerDeps never primes; cmd/gateway carries the config's (default true) value.
	VoicePrewarmEnabled bool
	// RealtimeMaxSession is the longest one /v1/realtime session may run before the
	// gateway ends it with 1008 max_session_duration (config
	// OP_AI_GATEWAY_REALTIME_MAX_SESSION). <= 0 defaults in New to
	// DefaultRealtimeMaxSession, so a bare ServerDeps keeps the bound.
	RealtimeMaxSession time.Duration
	// RealtimeMaxSessionOff lifts the session lifetime entirely, whatever
	// RealtimeMaxSession says. It carries the operator's explicit 0, which
	// RealtimeMaxSession alone cannot: a zero duration there reads as "use the
	// default", like every other duration in ServerDeps.
	RealtimeMaxSessionOff bool
	// SwapProtectWindow is the recency window for routing swap-protection: a
	// server that served a request within this window is protected from eviction
	// by a request for a different model. <= 0 defaults to 30s in New.
	SwapProtectWindow time.Duration
	// SessionReservationWindow is how long a sticky session holds a reserved concurrency
	// slot on its server for the CP3 capacity cap. <= 0 disables reservation (effectiveCap
	// == max_concurrency).
	SessionReservationWindow time.Duration
	// Capacity-benchmark tuning (consumed by the CP2 capacity ramp engine).
	// CapacityVRAMSafetyMarginPercent is the percent of total VRAM kept free (the
	// ramp stops before crossing it, so it never OOMs); CapacityMaxConcurrency is
	// the ceiling the ramp probes up to; CapacitySettleSeconds is the settle time
	// between ramp steps. Each <= 0 defaults in New (10 / 64 / 5).
	CapacityVRAMSafetyMarginPercent int
	CapacityMaxConcurrency          int
	CapacitySettleSeconds           int
	// Audio-benchmark tuning (config OP_AI_GATEWAY_AUDIO_REALTIME_MIN_FACTOR and
	// OP_AI_GATEWAY_AUDIO_CONCURRENCY_MAX): the rate a concurrency ramp level's slowest
	// stream must reach to count as real-time, and the highest level the ramp measures.
	// Each <= 0 defaults in New (1.2 / 8).
	AudioRealtimeMinFactor float64
	AudioConcurrencyMax    int
	// InstanceScaleCooldown is how long the instance scaler leaves a server's spec
	// alone after its agent refused another instance for lack of room, or failed to
	// start one (config OP_AI_GATEWAY_INSTANCE_SCALE_COOLDOWN_SECONDS). <= 0 defaults
	// to 60 s.
	InstanceScaleCooldown time.Duration
	// AdmissionQueueMaxDepth bounds how many requests can park in the CP4 admission
	// queue at once -- unpinned ones, and pinned ones that need a free live slot on their
	// pinned server; the (maxDepth+1)-th waiter is rejected with a 503.
	// <= 0 defaults to 128 in newAdmissionQueue.
	AdmissionQueueMaxDepth int
	// NetbirdSyncInterval is the cadence of the background NetBird peer-sync loop
	// (defined here; consumed by the sync loop wired in a later task).
	NetbirdSyncInterval time.Duration
	// SelfBaseURL is the loopback base URL (e.g. "http://127.0.0.1:8080") the
	// gateway uses to call itself for background chat runs. See
	// loopbackBaseFromAddr in chat_runs.go.
	SelfBaseURL     string
	Cipher          *capture.Cipher
	CaptureMaxBytes int
	CaptureEnabled  func() bool
	CaptureOverride func() bool
	// MaxImageEditBodyBytes caps the multipart body POST /v1/images/edits reads
	// into memory (config OP_AI_GATEWAY_MAX_IMAGE_EDIT_BODY_BYTES). <= 0 defaults
	// in New to defaultMaxImageEditBodyBytes.
	MaxImageEditBodyBytes int
	// MaxAudioTranscriptionBodyBytes caps the multipart body POST
	// /v1/audio/transcriptions (and its /details twin) reads into memory (config
	// OP_AI_GATEWAY_MAX_AUDIO_TRANSCRIPTION_BODY_BYTES). <= 0 defaults in New to
	// defaultMaxAudioTranscriptionBodyBytes.
	MaxAudioTranscriptionBodyBytes int
	// MaxDecisionsBodyBytes caps the JSON body of POST /v1/systemone and POST
	// /v1/decisions, and a decisions answer the gateway buffers. A value <= 0
	// uses defaultDecisionsBodyBytes.
	MaxDecisionsBodyBytes int
	// BrokerMaxBytes caps one request body and one response body of the git and
	// HTTP brokers (config OP_AI_GATEWAY_BROKER_MAX_BYTES). <= 0 uses
	// defaultBrokerMaxBytes (2 GiB).
	BrokerMaxBytes int64
	// MaxChatAudioBytes is the total decoded PCM bytes (the audio itself, not its
	// WAV headers) one chat run may store across its audio blobs when a long
	// speech response is spread over several blobs (config
	// OP_AI_GATEWAY_MAX_CHAT_AUDIO_BYTES, #279). <= 0 defaults in New to
	// DefaultMaxChatAudioBytes.
	MaxChatAudioBytes int
	// MaxChatBlobBytes is the per-blob ceiling (decoded bytes) the portal enforces
	// on one stored chat blob (config OP_AI_GATEWAY_MAX_CHAT_BLOB_BYTES). The run
	// executor needs it too, to size the chunks it splits audio into so each fits
	// one blob; it is the same value the portal's ServiceDeps carries. <= 0
	// defaults in New to portal.DefaultMaxChatBlobBytes.
	MaxChatBlobBytes int
	// SettingsVolatile is true only for the memory driver (a RAM-only settings
	// store). It is the volatile flag the dispatch path passes to SealTokenSet
	// when it reseals a refreshed subscription OAuth token: with a cipher it
	// seals enc:, and on the keyless memory driver (volatile) it seals plain:
	// instead of failing. Mirrors portal.ServiceDeps.SettingsVolatile.
	SettingsVolatile bool
	// AppHealth is the per-application reachability registry, populated by the
	// background app-health probe loop and consumed by Phase 3 (routing + model
	// offering). gateway.New copies it; a nil value gets a fresh registry.
	AppHealth *AppHealthRegistry
	// AppImageOptions caches the image-generation options each external
	// stable-diffusion.cpp application's capability document states, populated
	// by the same app-health probe loop. gateway.New copies it; a nil value
	// gets a fresh registry.
	AppImageOptions *AppImageOptionsRegistry
	// InternalAuthSecret gates the internal trusted-loopback auth branch (see
	// authenticateWeb in auth.go). Empty disables it (fail-closed). Will be
	// wired in a later task.
	InternalAuthSecret string
	// Users resolves the user id carried on internal-auth requests to a
	// store.User so the loopback principal matches the browser cookie path.
	// Will be wired in a later task; nil disables the branch (fail-closed).
	Users userLookup
	// ChatRuns is the in-memory background chat-run registry. The executor
	// (chat_runs.go) registers runs here and evicts them after completion. Wired
	// into cmd/gateway/main.go in a later task.
	ChatRuns *chatRunRegistry
	// ServerPerf is the in-memory per-server telemetry-sample ring + live SSE
	// fan-out (server_perf.go). gateway.New defaults a nil value to a fresh
	// registry so every Server carries a usable one (the type is also nil-safe).
	// May be set explicitly in cmd/gateway/main.go in a later task.
	ServerPerf *serverPerfRegistry
	// LoadedModels tracks which upstream models are currently loaded per
	// application (loaded_models.go). The SAME instance MUST be shared with the
	// app-health probe loop (which writes the gateway-poll source) so this
	// server's agent-telemetry handler (which writes the agent-report source) and
	// the portal read side all see one registry. gateway.New defaults a nil value
	// to a fresh registry; the type is also nil-safe.
	LoadedModels *LoadedModelRegistry
	// AgentPresence tracks per-server ServerAgent telemetry recency
	// (agent_presence.go); nil-safe. Shared with the app-health probe loop.
	AgentPresence *AgentPresenceRegistry
	// AgentCertReports records what each ServerAgent says it has INSTALLED
	// (agent_cert_report.go); nil-safe. ONE shared registry: the agent-telemetry
	// ingest path writes it, the portal reads it (certificate "installed" column +
	// the CA-rotation propagation brake), and the app-health loop prunes it.
	AgentCertReports *AgentCertReportRegistry
	// AgentTransport records the hop (TLS vs. plaintext) of each successful
	// authenticated agent request on the MESH listener (agent_transport.go);
	// nil-safe. ONE shared registry: authenticateAgent stamps it (only when the
	// mesh listener context marker is set), the portal reads it (per-server
	// transport column + the mesh-gate arming precondition), and the app-health
	// loop prunes it.
	AgentTransport *AgentTransportRegistry
	// AgentProxyStatus records what each ServerAgent reports as ACTUALLY
	// running on its local TLS-terminating proxy routes (Certificates P4 Task 9,
	// agent_proxy_status.go); nil-safe. ONE shared registry: the agent-telemetry
	// ingest path writes it from the sample's proxy_routes, the Task 10 switch
	// reconcile reads it to gate a public-listener flip, and the app-health loop
	// prunes it to live servers.
	AgentProxyStatus *AgentProxyStatusRegistry
	// AgentStreams tracks open agent WebSocket connections per server so a
	// certificate reconcile pass can push a cert_update doorbell to every
	// currently-open connection for the server whose certificate just changed
	// (agent_stream_registry.go); nil-safe. gateway.New defaults a nil value to
	// a fresh registry so a bare test Server still carries a usable one. The
	// SAME instance MUST be handed to portal.ServiceDeps.OnCertificateIssued
	// (via a closure calling its NotifyCertUpdate) so the side that registers
	// connections (this field) and the side that pushes to them (the portal
	// hook) agree on which connections exist.
	AgentStreams *AgentStreamRegistry
	// AgentFeatures tracks each connected ServerAgent's last-declared
	// telemetry-capabilities feature set (agent_ingest.go's capabilities
	// parse writes it; Server.PushRuntimeConfig, agent_runtime.go, reads it
	// to gate the runtime_config WS push on the agent actually having
	// declared support -- runtime_registry.go); nil-safe. gateway.New
	// defaults a nil value to a fresh registry so a bare test Server still
	// carries a usable one, mirroring AgentStreams above. ONE shared
	// registry in production: cmd/gateway constructs it
	// (gateway.NewAgentFeaturesRegistry), hands it here, and hands the SAME
	// instance to the app-health loop's end-of-cycle pruning bundle -- if the
	// two diverged, the loop would prune an instance nothing writes to while
	// this one grew for every server ever deleted.
	AgentFeatures *agentFeaturesRegistry
	// RuntimeStatus holds per-server agent-managed-runtime status the
	// gateway gates its own behavior on (runtime_registry.go); nil-safe.
	// Task 8 populates only the file-mode flag Server.PushRuntimeConfig
	// consults; a later task extends the SAME type with the
	// snapshot+subscribe status stream. gateway.New defaults a nil value to
	// a fresh registry.
	RuntimeStatus *runtimeStatusRegistry
	// RuntimeLogs fans live managed-process output out to open portal log
	// views and, from the set of those views, derives what each agent is
	// asked to stream (runtime_logs.go); nil-safe. gateway.New defaults a nil
	// value to a fresh registry and wires its notify hook to AgentStreams.
	RuntimeLogs *runtimeLogRegistry
	// SetRuntimeConfigChangedHook, when non-nil, is called ONCE by
	// cmd/gateway's buildGatewayServer immediately after gateway.New returns,
	// with the just-built Server's PushRuntimeConfig bound as the argument --
	// i.e. it is portal.Service.SetRuntimeConfigChangedHook itself, handed
	// forward through ServerDeps by cmd/gateway's buildRuntime (which already
	// holds the concrete *portal.Service in scope where it builds the Portal
	// field above, before it is wrapped for the ServerDeps.Portal interface
	// value). This field exists ONLY to carry that setter across the
	// construction-order gap: the portal Service must exist before
	// ServerDeps.Portal can be built, but the callback it needs
	// (Server.PushRuntimeConfig) is a method on the Server, which does not
	// exist until gateway.New(deps) returns -- so neither side can wire the
	// other in directly at its own construction time. Server itself never
	// stores or reads this field, and it plays no role in New's construction
	// of *Server; it is read directly off the ServerDeps value still in
	// scope in buildGatewayServer, purely as a wiring conduit. nil is the
	// correct default for any Server built without cmd/gateway (e.g. a bare
	// test Server) -- there is nothing to wire in that case.
	SetRuntimeConfigChangedHook func(func(serverID string))
	// SetTransferDocumentChangedHook is the same wiring conduit for the transfer
	// document: portal.Service.SetTransferDocumentChangedHook, called once by
	// cmd/gateway with the Server's PushTransferDocument.
	SetTransferDocumentChangedHook func(func(serverID string))
	// SetWorkloadDocumentChangedHook is the same conduit for the workload
	// document: portal.Service.SetWorkloadContainerDocumentChangedHook, called
	// once by cmd/gateway with the Server's PushWorkloadDocument.
	SetWorkloadDocumentChangedHook func(func(serverID string))
	// SetStorageJobProgressLookup is portal.Service.SetStorageJobProgressLookup,
	// handed forward by cmd/gateway: New calls it with the Server's storage
	// progress registry, so the portal reads the live phase and bytes of a
	// running copy (the Workload images matrix). nil for a Server built
	// without cmd/gateway.
	SetStorageJobProgressLookup func(func(jobID string) (portal.StorageJobProgressDTO, bool))
	// SetAgentInstancesDroppedHook is the same conduit for a definition write
	// that drops an agent container's live instances:
	// portal.Service.SetAgentInstancesDroppedHook, called once by cmd/gateway
	// with the Server's EndAgentSessionsInstanceLost.
	SetAgentInstancesDroppedHook func(func(containerID string, deleted bool))
	// SetAgentIdleSwitchGate is the same conduit for the idle gate of an
	// agent definition's image switch: portal.Service.SetAgentIdleSwitchGate,
	// called once by cmd/gateway with the Server's AgentSwitchWhenIdle.
	SetAgentIdleSwitchGate func(func(containerID string, apply func() error) (bool, error))
	// SetWorkloadInstanceGoneHook is the same conduit for a workload
	// server's report that a container stopped running there:
	// portal.Service.SetWorkloadInstanceGoneHook, called once by cmd/gateway
	// with the Server's VolumeInstanceLost, which breaks the volume leases
	// the instance held.
	SetWorkloadInstanceGoneHook func(func(serverID, containerID string))
	// SetFileProjectInviteSender is the same conduit for the file-project invite
	// mail: portal.Service.SetFileProjectInviteSender, called once by cmd/gateway
	// with the Server's project-invite sender.
	SetFileProjectInviteSender func(portal.FileProjectInviteSender)
	// SetFileProjectMemberHook is the same conduit for a member's changed
	// access to a project (leaving it, its deletion, another role):
	// portal.Service.SetFileProjectMemberHook, called once by cmd/gateway with
	// the Server's EndProjectMemberAgentSessions.
	SetFileProjectMemberHook func(func(ctx context.Context, projectID, userID, reason string))
	// SetInstanceMasker is the same conduit for the vault release mask push:
	// portal.Service.SetInstanceMasker, called once by cmd/gateway with the
	// Server's InstanceMasker.
	SetInstanceMasker func(portal.InstanceMasker)
	// SetMcpChangedHook is the same conduit for MCP list changes:
	// portal.Service.SetMcpChangedHook, called once by cmd/gateway with the
	// Server's NotifyMcpChanged.
	SetMcpChangedHook func(func(portal.McpChange))
	// SetMcpProviderBlockedAt is the same conduit for the DuckDuckGo block time
	// the web search provider owns: portal.Service.SetMcpProviderBlockedAt,
	// called by New with websearch.DuckDuckGoLastBlock.
	SetMcpProviderBlockedAt func(func() time.Time)
	// SetBenchmarkReservationHook is the same wiring conduit for the other
	// direction of the same construction-order gap: it is
	// portal.Service.SetBenchmarkReservationHook itself, called ONCE by
	// cmd/gateway's buildGatewayServer with the just-built Server's
	// Benchmarks.ServerBusy bound as the argument, so the portal's launch-spec
	// write can refuse while a benchmark run holds that server (see that
	// setter's doc, and portal.Service.serverIsBenchmarking for why). The
	// BenchmarkRegistry belongs to the Server and does not exist until
	// gateway.New returns, so the portal Service cannot take it at its own
	// construction. Server never stores or reads this field. nil is correct
	// for any Server built without cmd/gateway.
	SetBenchmarkReservationHook func(func(serverID string) bool)
	// SetRuntimeSpecProcessLiveHook is the same wiring conduit once more: it
	// is portal.Service.SetRuntimeSpecProcessLiveHook itself, called ONCE by
	// cmd/gateway's buildGatewayServer with the just-built Server's
	// RuntimeSpecProcessLive bound as the argument, so the portal's
	// measurement reset can refuse while a process of the spec is live (its
	// next telemetry sample would write the values back). The runtime-status
	// registry belongs to the Server, which does not exist until gateway.New
	// returns. Server never stores or reads this field. nil is correct for any
	// Server built without cmd/gateway.
	SetRuntimeSpecProcessLiveHook func(func(serverID, specID string) bool)
	// SetVendorTokenRefresher is the same wiring conduit for the model discovery's
	// token refresh: it is portal.Service.SetVendorTokenRefresher itself, called
	// ONCE by cmd/gateway's buildGatewayServer with the just-built Server's
	// RefreshVendorSubscriptionTokens bound as the argument, so "refresh models" on
	// an expired subscription refreshes the token under the dispatch's own
	// per-account lock instead of racing it (see that method's doc). The Server
	// does not exist until gateway.New returns, so the portal Service cannot take
	// it at its own construction. Server never stores or reads this field. nil is
	// correct for any Server built without cmd/gateway.
	SetVendorTokenRefresher func(portal.VendorTokenRefresher)
	// SetVendorLimitCooldowns is the same wiring conduit for the vendor limit-cooldown
	// registry: it is portal.Service.SetVendorLimitCooldowns itself, called ONCE by
	// cmd/gateway's buildGatewayServer with the just-built Server's registry (the one
	// the resolver reads), so a group's member status shows the cooldowns routing
	// applies. The registry belongs to the Server, which does not exist until
	// gateway.New returns. Server never stores or reads this field. nil is correct
	// for any Server built without cmd/gateway (the group view then shows none).
	SetVendorLimitCooldowns func(*routing.VendorLimitCooldowns)
	// SetClusterStatusReader is the same wiring conduit for the cluster
	// orchestration's state: it is portal.Service.SetClusterStatusReader
	// itself, called ONCE by cmd/gateway's buildGatewayServer with the
	// just-built Server's ClusterStatusReader, so a cluster head's runtime
	// spec shows where its start stands. Server never stores or reads this
	// field. nil is correct for any Server built without cmd/gateway.
	SetClusterStatusReader func(portal.ClusterStatusReader)
	// SetAudioBenchmarkTrigger is the same wiring conduit for the app-health loop's
	// one-time automatic audio benchmark: cmd/gateway's buildGatewayServer calls it ONCE
	// with the just-built Server's TriggerAudioBenchmark, and until then the loop's
	// trigger answers AudioAutoRunDeferred (nothing started, ask again). Server never
	// stores or reads this field.
	// nil is correct for any Server built without cmd/gateway.
	SetAudioBenchmarkTrigger func(AudioBenchmarkTrigger)
	// SetSpeechRateTrigger is the same wiring conduit for the app-health loop: it
	// binds the trigger the loop starts the speech rate benchmark with (#263). The
	// loop is built together with the portal Service, before this Server exists, so
	// its handle on the Server's TriggerSpeechRateBenchmark is empty until
	// cmd/gateway's buildGatewayServer calls this ONCE with the just-built Server's
	// method as the argument. Until then the loop's trigger answers false (nothing
	// started) and the loop asks again on its next tick. Server never stores or reads
	// this field. nil is correct for any Server built without cmd/gateway.
	SetSpeechRateTrigger func(SpeechRateTrigger)
	// OnAgentReactivated, when set, is invoked with the server id when that server's
	// ServerAgent transitions inactive->active (see AgentPresenceRegistry.
	// ReportReactivated), computed against the server's EFFECTIVE presence window.
	// The gateway fires it from the telemetry ingest path, so the callback MUST be
	// non-blocking (wrap its work in a goroutine). nil = no trigger (the periodic
	// NetBird + app-health loops are the backstop). Wired in cmd/gateway/main.go.
	OnAgentReactivated func(serverID string)
	// TriggerCertReconcile, when set, requests an immediate extra certificate +
	// https-switch reconcile pass (the same pass the periodic loop runs). The
	// gateway fires it from the telemetry ingest hot path when an agent's proxy
	// route newly becomes TLS-active, so the https-auto-switch flips seconds
	// after the agent is TLS-ready instead of on the next timed pass (issue
	// #104). MUST be non-blocking (a coalescing send that drops when a pass is
	// already pending). nil = no trigger (the periodic loop is the backstop).
	// Wired in cmd/gateway/main.go to certReconcileTriggerFunc.
	TriggerCertReconcile func()
	// Benchmarks is the in-memory per-server benchmark-run registry
	// (benchmark.go). gateway.New defaults a nil value to a fresh registry and
	// wires it as the resolver's ServerBusyChecker so a running benchmark
	// excludes the server from new routing. The type is nil-safe.
	Benchmarks *BenchmarkRegistry
	// Groups is the store-backed model-group registry (group_registry.go). The
	// SAME instance MUST be shared with the portal Service (as its GroupCache) so a
	// group / model-setting CRUD refresh updates the very snapshot the resolver
	// reads on the hot path. gateway.New defaults a nil value to a fresh registry
	// and wires it as the resolver's GroupResolver; the type is nil-safe.
	Groups *GroupRegistry
	// NewMailer builds a Mailer from a mail.Config at send time (so config edits
	// take effect without a restart). nil installs the real net/smtp mailer;
	// tests inject a recording/loopback factory. See smtp.go.
	NewMailer func(mail.Config) Mailer
	// Logs is the in-memory log ring + SSE fan-out + runtime level backing the
	// system "Logs" portal view (logs_endpoints.go). Wired in cmd/gateway/main.go
	// alongside slog.SetDefault/log.SetOutput; nil-safe (a bare test Server leaves
	// it unset and the endpoints nil-guard).
	Logs *logbuffer.Buffer
	// Tracing is the OTel provider handle (tracing_endpoints.go). nil-safe: a nil
	// provider makes the tracing endpoint report disabled and the toggle a no-op.
	Tracing *tracing.Provider
	// TracingOTLPSet reports whether an OTLP endpoint was configured at startup
	// (cosmetic status field). Set from cfg in main.go (a later task).
	TracingOTLPSet bool
	// EnergySettleSeconds/EnergyBackfillWindow/EnergyIdleWindowSeconds tune the
	// energy reconciler (energy_reconciler.go) and its idle tracker
	// (energy_idle.go). Each <=0 defaults in New (10s settle / 168h backfill /
	// 3600s idle window).
	EnergySettleSeconds int
	// EnergyBackfillWindow bounds how far back a persistently-unpriceable usage
	// event is retried; cmd/gateway sets it to the same window as the telemetry
	// retention period (a usage event outside it has no telemetry left anyway).
	EnergyBackfillWindow    time.Duration
	EnergyIdleWindowSeconds int
	// AgentBinaryDir is the directory containing the ServerAgent release
	// manifest.json + platform binaries served by the agent-binary download
	// endpoints (wired in a later task). Empty disables the feature the same way
	// an unreadable manifest at a non-empty path does (see loadAgentManifest).
	AgentBinaryDir string
	// Limiter is the principal (service/user) rate/quota/budget admission gate
	// (principal_limits.go, design spec Phase 2 §6). Consulted at the same
	// pre-Resolve choke point as the service-account model allowlist
	// (admitPrincipal, called exactly once per request from inferencePreflight
	// -- the single gate shared by the three inference handlers and
	// tryProxyNative) and updated post-response from recordUsage. gateway.New
	// defaults a nil value to a fresh limiter backed by deps.Routes, so a bare
	// test Server (or one built before this field existed) still carries a
	// usable, nil-safe one; cmd/gateway builds ONE instance per driver and
	// passes it here explicitly, mirroring Benchmarks/Groups/LoadedModels.
	Limiter *PrincipalLimiter
	// ACMEChallenges is the process-local ACME HTTP-01 challenge store backing
	// GET /.well-known/acme-challenge/{token} on the PUBLIC listener
	// (certificates.go). A nil value makes the challenge route always answer
	// 404 (fail-closed) -- it never panics. Wired to the SAME instance the
	// certissue.ACMEClient uses in a later task.
	ACMEChallenges certissue.ChallengeStore
	// CertEdgeRequireHTTPSDisable is plan B's plaintext-refusal KILL SWITCH
	// (config.Config.CertEdgeRequireHTTPSDisable, from
	// OP_AI_GATEWAY_CERT_EDGE_REQUIRE_HTTPS_DISABLE). It is set here, on
	// ServerDeps, rather than threaded through portal.ServiceDeps, because
	// its consumer -- the plaintext-refusal gate in the serveWith path (a
	// later task) -- lives entirely in this package and must be able to
	// check it as a plain in-process bool on *Server, with NO dependency on
	// s.Portal, the settings store, or anything else that gate might itself
	// be blocking. When true it overrides the stored cert_edge_require_https
	// setting and the gate never refuses plaintext. Default false: an unset
	// kill switch is not engaged.
	CertEdgeRequireHTTPSDisable bool
	// CertMeshRequireTLSDisable is P3's env-only KILL SWITCH for the mesh
	// listener's plaintext-refusal gate (config.Config.CertMeshRequireTLSDisable,
	// from OP_AI_GATEWAY_CERT_MESH_REQUIRE_TLS_DISABLE). When true the mesh gate
	// never refuses plaintext, regardless of the stored cert_mesh_require_tls; it
	// is the only recovery path for an operator who armed a fleet-wide lockout, so
	// like the edge kill switch it is a plain bool, never read through s.Portal.
	CertMeshRequireTLSDisable bool
}

type Server struct {
	Tokens      auth.BearerStore
	Usage       usage.Store
	UsageEvents *usage.Broker
	Captures    CaptureStore
	Provider    provider.Client
	Routes      routing.Store
	Resolver    *routing.Resolver
	// LastUsedModelWriter mirrors ServerDeps.LastUsedModelWriter — see its doc.
	LastUsedModelWriter func(ctx context.Context, tokenID, model string) error
	Portal              portal.API
	// Areas reads and writes the encrypted file areas on storage servers.
	// New builds it when a portal is set (nil otherwise); its resolver is
	// Portal.AreaAccess and its transport areaHTTPClient. Close it at
	// shutdown to stop its subscriptions.
	Areas *areas.Client
	// filePanel replaces Areas for the panel's file routes; tests only.
	filePanel panelFS
	// volumeFS replaces Areas for the workload volume areas' admin routes and
	// the instance-gone lease break; tests only.
	volumeFS volumeAreaFS
	// agentSyncStates replaces agentRelay.AreaStates for the chat sync route;
	// tests only.
	agentSyncStates   func(ctx context.Context, containerID, instanceKey string) ([]mcpgw.AreaSyncState, error)
	agentBinaryDir    string
	Account           account.API
	CookieSecure      bool
	SessionMaxAge     time.Duration
	PublicURL         string
	trustedProxyHops  int
	streamIdleTimeout time.Duration
	// pushRuntimeConfigTimeout bounds the store read of each push pass
	// (pushRuntimeConfigPass). A per-instance field, not a package var, so a
	// `-race` test can shrink its own without writing memory a push worker
	// reads (issue #53). Defaulted in New; a bare &Server{} leaves it zero and
	// pushRuntimeConfigPass falls back to defaultPushRuntimeConfigTimeout.
	pushRuntimeConfigTimeout time.Duration
	// pushRuntimeConfigSpacing is how long a server's push worker waits after
	// a pass that enqueued a frame before its next pass for that server
	// (defaultPushRuntimeConfigSpacing says why). Per instance like
	// pushRuntimeConfigTimeout, and defaulted in New. A bare &Server{} leaves
	// it zero, which means no spacing; unlike the timeout there is no
	// fallback, because 0 is a valid value.
	pushRuntimeConfigSpacing time.Duration
	selfBaseURL              string
	Cipher                   *capture.Cipher
	captureMaxBytes          int
	maxImageEditBodyBytes    int64 // multipart read cap of POST /v1/images/edits, defaulted in New; a bare &Server{} leaves it 0, which imageEditBodyLimit reads as the default
	// imageEditResponseBytes is the read cap of a 2xx edit answer the drop-first
	// workaround rewrites (relayImageEditDropFirst). It is no setting: 0 -- every
	// Server New builds -- reads as imageEditDropFirstMaxResponseBytes, and only a
	// test lowers it, to reach the over-cap branch without a 256 MiB body.
	imageEditResponseBytes int64
	// mcp is the MCP gateway core behind /mcp and /mcp/<slug>, nil without a
	// portal (the routes then answer 404). mcpDirectory is the module switch and
	// effective-set source handleMCP and its re-check read (the portal; a test
	// swaps a fake together with mcp). mcpRecheckInterval replaces
	// mcpRecheckEvery when > 0 (tests).
	mcp          *mcpgw.Gateway
	mcpDirectory mcpgw.Directory
	// mcpMinter mints the per-server JWTs of identity jwt container servers
	// (built with ServerDeps.PublicURL, the value main also hands the portal's
	// SetMcpPublicURL).
	mcpMinter *mcpMinter
	// mcpSealer seals and opens the encrypted_content of hosted web search
	// results (the portal, like the MCP image ids; a test swaps a fake).
	mcpSealer mcpBlobSealer
	// mcpSearchTest runs the test search of POST /api/portal/mcp-servers/{id}/test.
	mcpSearchTest      func(context.Context, mcpconf.WebSearchSettings) error
	mcpRecheckInterval time.Duration
	// acpRecheckAfter replaces time.After for the /acp re-check cadence (tests).
	acpRecheckAfter func(time.Duration) <-chan time.Time
	// acpMaxInflight replaces the per-connection in-flight request cap (tests).
	acpMaxInflight int
	// acpOnClose is called after an /acp connection has detached everything (tests).
	acpOnClose      func(*acpConn)
	CaptureEnabled  func() bool
	CaptureOverride func() bool
	Active          *activeRegistry
	AppHealth       *AppHealthRegistry
	AppImageOptions *AppImageOptionsRegistry
	// maxAudioTranscriptionBodyBytes is the multipart read cap of POST
	// /v1/audio/transcriptions and of its /details twin, defaulted in New; a bare
	// &Server{} leaves it 0, which transcriptionBodyLimit reads as the default.
	maxAudioTranscriptionBodyBytes int64
	// maxDecisionsBodyBytes is the JSON read cap of the decision endpoints; a bare
	// &Server{} leaves it 0, which decisionsBodyLimit reads as the default.
	maxDecisionsBodyBytes int64
	// maxChatAudioBytes is the total decoded PCM bytes (the audio itself, not its
	// WAV headers) one chat run may store across its audio blobs, and
	// maxChatBlobBytes the per-blob ceiling each blob must fit (see
	// ServerDeps.MaxChatAudioBytes / MaxChatBlobBytes), both defaulted in New. A
	// bare &Server{} leaves them 0, so a reader that can run on one must treat 0
	// as the default: chatAudioCaps does.
	maxChatAudioBytes int
	maxChatBlobBytes  int
	// liveTickets mints and redeems the live-transcription tickets
	// (live_transcription_ticket.go): the authenticated, CSRF-protected ticket POST
	// mints one, the WebSocket upgrade redeems it. Built in New with a fresh
	// per-process key; a bare &Server{} leaves it nil, which the ticket endpoint
	// answers as a failed mint rather than a panic.
	liveTickets *liveTicketStore
	// liveSessions enforces one live-transcription session per instance
	// (live_session_registry.go): the live relay acquires the selected instance's
	// slot before relaying and releases it once. Built in New, which also hands it
	// to the resolver as its routing.LiveSlotChecker; a bare &Server{} leaves it
	// nil, which acquire treats as fail-closed (every session rejected busy), so
	// the handler must be wired with a constructed registry.
	liveSessions *liveSessionRegistry
	// realtimeIdle overrides a /v1/realtime session's idle bound
	// (realtime_ws.go: realtimeIdleTimeout) when positive. Zero, the default and
	// every production value, keeps the constant; only tests set it.
	realtimeIdle time.Duration
	// realtimeMaxSession is a /v1/realtime session's maximum lifetime
	// (realtime_ws.go: relayRealtime), resolved in New from
	// ServerDeps.RealtimeMaxSession and RealtimeMaxSessionOff. Zero is no bound,
	// which is also what a bare &Server{} gets. Tests set it directly to a short
	// bound.
	realtimeMaxSession time.Duration
	// realtimeRecheck overrides the interval at which a /v1/realtime session
	// re-checks its principal (realtime_ws.go: realtimeRecheckInterval) when
	// positive. Zero, the default and every production value, keeps the constant;
	// only tests set it.
	realtimeRecheck time.Duration
	// realtimeSessions counts the open /v1/realtime sessions so the shutdown can
	// wait for them (WaitRealtimeSessions): a session runs on a hijacked
	// connection, which http.Server.Shutdown neither tracks nor waits for. The
	// zero value is ready to use.
	realtimeSessions realtimeSessionSet
	// instanceScaler starts another instance of a replicable spec when requests
	// park because every instance of their model is busy (instance_scaler.go).
	// New builds it whenever it builds the resolver's instance source and installs
	// it as the resolver's demand sink; nil otherwise, and on a bare &Server{}.
	instanceScaler *instanceScaler
	// instanceClaims is the instance index claim set the scaler and the portal's
	// manual start share (instance_claims.go), so the two never ask an agent for
	// one instance index at the same time. Built in New; a bare &Server{} leaves
	// it nil, which holds nothing.
	instanceClaims *instanceClaims
	// switchMemo remembers, per client session, target and flavor, the opaque
	// reasoning blobs a native passthrough target rejected as foreign
	// (switch_history_memo.go), so a follow-up request is filtered before its
	// first send. Built in New; a bare &Server{} leaves it nil, which is no memo.
	switchMemo *rejectedBlobMemo
	// clusters is the llama.cpp RPC cluster orchestration
	// (cluster_orchestrator.go): the members-first start of a cluster head,
	// its stop, and the reconciler that keeps pinned and force_running heads
	// up. New builds it whenever a portal is wired; nil otherwise, which every
	// method treats as no orchestration.
	clusters *clusterOrchestrator
	// clusterUsage keeps the cluster members' measured usage and session
	// records (cluster_usage.go), fed by the telemetry ingest and told of
	// every run by the orchestration. New builds it whenever a route store is
	// wired; nil otherwise, which every method treats as nothing to keep.
	clusterUsage *clusterUsage
	// clusterHeads tells recordUsage which mappings are llama.cpp RPC cluster
	// heads, from the instance source's spec cache (knownClusterHead), so a
	// completed cluster request lists its member hosts for energy attribution. New sets it
	// with the resolver's instance source; nil lists nothing.
	clusterHeads completedClusterHeadSource
	// runtimeStarts counts the portal's manual starts whose ensure runs in the
	// background (runtime_actions.go); cancelling the server's lifetime
	// (baseCtx) ends each one's ensure. Only tests join them
	// (waitRuntimeStarts): the shutdown does not wait for them, as it does not
	// for the scaler's scale-ups. runtimeStartWindow and runtimeStartVisibleWait
	// are the start's early-answer window and how long a started instance's
	// index stays claimed waiting for the agent to report it; 0 (a bare
	// &Server{}, and New) means the defaults, and a test shortens them.
	runtimeStarts           sync.WaitGroup
	runtimeStartWindow      time.Duration
	runtimeStartVisibleWait time.Duration
	// voiceTickets mints and redeems the Voice Chat tickets (voice_chat_ticket.go): the
	// authenticated, CSRF-protected ticket POST mints one after the co-load gate, the
	// WebSocket upgrade redeems it. Built in New with a fresh per-process key; a bare
	// &Server{} leaves it nil, which the ticket endpoint answers as a failed mint rather
	// than a panic.
	voiceTickets *voiceTicketStore
	// voiceCoLoadTimeout is the deadline of the Voice Chat co-load gate (see
	// ServerDeps.VoiceCoLoadTimeout), defaulted in New. A bare &Server{} leaves it 0,
	// which voiceCoLoadBound reads as the default.
	voiceCoLoadTimeout time.Duration
	// voiceTiming is the Voice Chat state machine's resolved turn-detection and
	// half-duplex timing (see ServerDeps.VoiceTiming), defaults filled in New. A bare
	// &Server{} leaves it the zero voiceTiming, which newVoiceMachine reads as the
	// built-in defaults. A test may set it directly to drive the timers fast.
	voiceTiming voiceTiming
	// voicePrewarm gates the Voice Chat session-open TTS pre-warm (see
	// ServerDeps.VoicePrewarmEnabled and voicePrewarmEnabled). A bare &Server{} leaves it
	// off, so no test that mints a voice ticket primes the TTS unless it asks to.
	voicePrewarm bool
	// voicePrewarmDone, when non-nil, is called by the pre-warm's goroutine
	// (startVoicePrewarm) once its priming synthesis has returned, its in-flight request
	// already removed. It is a TEST SEAM only: it lets a test run a turn after the
	// pre-warm has finished, without sleeping; production leaves it nil.
	voicePrewarmDone func()
	// voiceOnPending, when non-nil, is called by the Voice Chat state machine after each
	// chunk is appended to the session's pendingText, with the buffer's new value. It is a
	// TEST SEAM only (pendingText is not otherwise on the wire); production leaves it nil.
	voiceOnPending func(pending string)
	// voiceBeforeCommitClaim, when non-nil, is called by executeVoiceRun immediately before
	// it claims its commit (the running->committing CAS). It is a TEST SEAM only: it lets a
	// test land a cancel in exactly the window between the run finishing its TTS leg and its
	// commit claim, deterministically. Production leaves it nil.
	voiceBeforeCommitClaim func(run *ChatRun)
	// audioRealtimeMinFactor and audioConcurrencyMax tune the audio benchmark's
	// concurrency ramp (see ServerDeps.AudioRealtimeMinFactor), defaulted in New. A
	// bare &Server{} leaves them 0, which the ramp reads as their defaults
	// (audioRealtimeThreshold, audioRampCap).
	audioRealtimeMinFactor float64
	audioConcurrencyMax    int
	// audioMeasureSeam, when non-nil, takes every audio benchmark measurement in place
	// of the real ones (takeAudioMeasurement). It is a TEST SEAM only: it lets a test
	// script the exact figures a run stores. Production leaves it nil.
	audioMeasureSeam func(ctx context.Context, call audioMeasureCall) (audioMeasurement, error)
	// audioAutoRuns remembers the mappings the health loop's one-time automatic audio
	// benchmark was started for in this process (TriggerAudioBenchmark). The refusals the
	// trigger settles are remembered by the loop, not here. Its zero value is ready.
	audioAutoRuns audioAutoRunMarker
	// capacity* tune the CP2 capacity ramp engine (set from ServerDeps in New,
	// each defaulted from a non-positive value).
	capacityVRAMMarginPct  int
	capacityMaxConcurrency int
	capacitySettleSeconds  int
	// capacitySettle is the derived settle duration (capacitySettleSeconds seconds)
	// the ramp waits for a fresh telemetry sample between levels. Set in New; a test
	// may override it directly for a sub-second settle (production is always seconds).
	capacitySettle time.Duration
	mux            *http.ServeMux
	// agentMux serves the NetBird agent listener (the second http.Server bound to
	// the gateway's NetBird IP): the UNGATED agent-telemetry route + /healthz. The
	// agent route on the main mux is gated (see routes) so netbird_only can reject
	// the public agent path at runtime; the agent listener always serves it.
	agentMux *http.ServeMux
	// baseCtx is the server shutdown context. handleAgentStream (agent_stream.go)
	// derives each open agent WebSocket's lifetime from it: a shutdown watcher sends
	// 1001 GoingAway when baseCtx is cancelled (SIGTERM), so http.Server.Shutdown
	// finishes promptly and the agent reconnects via the fast clean-close path.
	// Unset it reads as context.Background() (lifetime); cmd/gateway installs
	// it via SetBaseContext before serving, after the background loops built
	// with the server started -- which read it meanwhile, hence the atomic.
	baseCtx atomic.Pointer[context.Context]
	// agentMu guards agentListenerActive/agentListenerAddr below: main() sets them
	// once before serving starts, but the upcoming live-rebind manager (Task 4)
	// updates them at runtime while request handlers (the netbird_only gate) and
	// the status endpoint read them concurrently.
	agentMu sync.RWMutex
	// agentListenerActive is true once the PLAINTEXT agent listener has been
	// successfully bound (in separate mode the dedicated TLS bind tracks its own
	// state in agentListenerTLS below); agentListenerAddr is that plaintext
	// bind's host:port for the status panel. In combined mode the single
	// sniffing bind writes both this plaintext slot and the TLS slot. The
	// public-listener agent reject gates on AgentListenerActive() which is true
	// when EITHER slot is up (the fail-safe: only a total absence of any agent
	// listener leaves the public path open regardless of netbird_only). Access
	// via AgentListenerActive/AgentListenerAddr/AgentListenerStates and
	// SetAgentListener/SetAgentPlainListener — never read/write directly.
	agentListenerActive bool
	agentListenerAddr   string
	agentListenerTLS    AgentListenerTLSState
	// agentDNSMu guards agentDNSVal/agentDNSExp: cachedGatewayPeerDNS (agent_binaries.go)
	// TTL-caches the gateway peer's NetBird DNS resolution (a live NetBird GetPeer call,
	// up to ~15s) so a portal agent-binaries list GET never blocks on it per request.
	//
	// Deliberately NOT on settingCache (ttlcache.go): cachedGatewayPeerDNS holds
	// this mutex ACROSS the resolve call so concurrent misses single-flight into
	// one NetBird round trip, whereas settingCache always releases its lock during
	// load (so a slow load never serialises concurrent readers behind it) --
	// moving this cache onto settingCache would let concurrent misses each fire
	// their own NetBird call instead of coalescing into one.
	agentDNSMu  sync.Mutex
	agentDNSVal string
	agentDNSExp time.Time
	// internalAuthSecret and users back the internal trusted-loopback auth
	// branch. The branch itself lives in ONE place, loopbackPrincipal
	// (auth.go); its two callers are authenticateWeb (auth.go, for
	// /v1/chat/completions and every Portal/Admin/System route) and
	// authenticateInternalOrBearer (auth_internal_or_bearer.go, for
	// /v1/images/generations, /v1/images/edits, /v1/audio/speech,
	// /v1/audio/transcriptions, /v1/audio/transcriptions/details and
	// /v1/audio/voices only), which
	// differ in what they fall back to and in nothing else. internalAuthSecret
	// empty disables the branch entirely (fail-closed) for both, because the
	// check is the same code.
	internalAuthSecret string
	users              userLookup
	// ChatRuns is the in-memory background chat-run registry (chat_runs.go).
	ChatRuns *chatRunRegistry
	// AgentHub owns the live agent sessions (internal/acphub); nil on a
	// server without the portal and the routing store. agentRuns are the
	// portal agent chat runs (agent_hub.go).
	AgentHub  *acphub.Hub
	agentRuns *agentRunRegistry
	// ServerPerf is the in-memory per-server telemetry ring + SSE fan-out
	// (server_perf.go); nil-safe.
	ServerPerf *serverPerfRegistry
	// LoadedModels tracks currently-loaded upstream models per app/server
	// (loaded_models.go); nil-safe. Shared with the app-health probe loop.
	LoadedModels *LoadedModelRegistry
	// AgentPresence tracks per-server ServerAgent telemetry recency
	// (agent_presence.go); nil-safe. Shared with the app-health probe loop.
	AgentPresence *AgentPresenceRegistry
	// AgentCertReports records what each ServerAgent says it has INSTALLED
	// (agent_cert_report.go); nil-safe. Shared with the portal + the app-health
	// probe loop (which prunes it).
	AgentCertReports *AgentCertReportRegistry
	// AgentTransport records the hop (TLS vs. plaintext) of each successful
	// authenticated agent request on the MESH listener (agent_transport.go);
	// nil-safe. Shared with the portal + the app-health probe loop (which prunes it).
	AgentTransport *AgentTransportRegistry
	// AgentProxyStatus records what each ServerAgent reports as ACTUALLY
	// running on its local TLS-terminating proxy routes (agent_proxy_status.go);
	// nil-safe. ingestTelemetrySample writes it; the app-health probe loop
	// prunes it.
	AgentProxyStatus *AgentProxyStatusRegistry
	// AgentStreams tracks open agent WebSocket connections per server
	// (agent_stream_registry.go); nil-safe. handleAgentStream registers and
	// deregisters each connection here; NotifyCertUpdate is the ONLY way
	// anything pushes a frame to an agent.
	AgentStreams *AgentStreamRegistry
	// AgentFeatures tracks each connected ServerAgent's last-declared
	// feature set (runtime_registry.go); nil-safe. Written by
	// ingestTelemetrySample, read by PushRuntimeConfig.
	AgentFeatures *agentFeaturesRegistry
	// RuntimeStatus holds per-server agent-managed-runtime status
	// (runtime_registry.go); nil-safe. PushRuntimeConfig consults its
	// file-mode flag.
	RuntimeStatus *runtimeStatusRegistry
	// RuntimeLogs relays live managed-process output to portal log views
	// (runtime_logs.go); nil-safe. Volatile only -- nothing on that path is
	// ever persisted.
	RuntimeLogs *runtimeLogRegistry
	// WorkloadLogs is the same relay for workload container output, keyed
	// (server id, container id) (workload_logs.go). gateway.New builds it and
	// wires its notify hook to AgentStreams.
	WorkloadLogs *runtimeLogRegistry
	// onAgentReactivated fires on an inactive->active ServerAgent edge; see
	// ServerDeps.OnAgentReactivated. nil-safe (unset -> no trigger).
	onAgentReactivated func(serverID string)
	// triggerCertReconcile pokes an immediate cert + https-switch reconcile
	// pass on a tls_active edge; see ServerDeps.TriggerCertReconcile. nil-safe.
	triggerCertReconcile func()
	// agentPresenceDefault memoizes the system-wide agent-presence-timeout default
	// (a system_settings read) for agentPresenceDefaultTTL (settingCache, TTL-only
	// mode -- ttlcache.go) so the per-telemetry-ingest reactivation-edge check does
	// not query settings on every agent report. Only the fleet-wide default is
	// cached; the per-server override stays exact (read from the server record). A
	// system-default change takes effect within the TTL.
	agentPresenceDefault settingCache[int]
	// agentConcurrencyMode memoizes agent_concurrency_mode the same way for
	// agentPresenceDefaultTTL: it is read on every telemetry sample and
	// every agent request carrying a boot id (agent_concurrency.go).
	agentConcurrencyMode settingCache[string]
	// Benchmarks is the in-memory per-server benchmark-run registry
	// (benchmark.go); nil-safe. Also installed as the resolver's
	// ServerBusyChecker so a running benchmark excludes the server from routing.
	Benchmarks *BenchmarkRegistry
	// Groups is the store-backed model-group registry (group_registry.go); nil-safe.
	// Installed as the resolver's GroupResolver and shared with the portal Service as
	// its GroupCache (one instance, so a CRUD refresh updates what the resolver reads).
	Groups *GroupRegistry
	// newMailer builds a Mailer per send from the current saved config.
	newMailer func(mail.Config) Mailer
	// Logs is the in-memory log ring + SSE fan-out + runtime level (logbuffer);
	// nil-safe. Backs the system Logs endpoints (logs_endpoints.go).
	Logs *logbuffer.Buffer
	// Tracing is the OTel provider handle (tracing_endpoints.go); nil-safe. Backs
	// the system Tracing toggle endpoint.
	Tracing *tracing.Provider
	// tracingOTLPSet reports whether an OTLP endpoint was configured at startup
	// (cosmetic status field only).
	tracingOTLPSet bool
	// EnergyIdle tracks, per server, a rolling minimum of observed power draw
	// (energy_idle.go) -- an emergent idle-wattage estimate used by the energy
	// reconciler (energy_reconciler.go) when a server has no operator-set
	// IdleWatts override. Fed by ingestTelemetrySample on every agent
	// telemetry report; nil-safe (a nil tracker's Idle always returns 0 =
	// unknown), so a bare test Server that never touches this field is safe.
	EnergyIdle *idleTracker
	// energySettleDelay/energyBackfillWindow tune the energy reconciler
	// (energy_reconciler.go): settleDelay lets a request's telemetry samples
	// and concurrent siblings land before it is priced; backfillWindow bounds
	// how far back a persistently-unpriceable event is retried. Both default
	// (<=0) inside reconcileEnergyOnce itself (10s / 168h), so a Server built
	// directly (bypassing New, e.g. in a test) still behaves sanely.
	energySettleDelay    time.Duration
	energyBackfillWindow time.Duration
	// energyPueDefault memoizes the system-wide energy_default_pue setting for
	// energyPueDefaultTTL (energy_reconciler.go; settingCache, TTL-only mode --
	// ttlcache.go), mirroring agentPresenceDefault above -- so the
	// per-telemetry-ingest idle-tracker Observe hook does not read system_settings
	// on every agent report.
	energyPueDefault settingCache[float64]
	// workloadCPU turns the agents' cumulative container CPU counters into
	// per-minute bucket deltas (workload_energy.go); in memory only, and the
	// zero value is ready, so a Server built directly needs nothing here.
	workloadCPU workloadCPUAccumulator
	// workloadEnergyCursor is where the next reconciler pass resumes walking
	// the unpriced container buckets of the backfill window.
	workloadEnergyCursor workloadEnergyCursor
	// Limiter is the principal rate/quota/budget admission gate; see
	// ServerDeps.Limiter. Nil-safe (Admit/Record on a nil *PrincipalLimiter
	// always allow/no-op), so a bare &Server{} built without New still works.
	Limiter *PrincipalLimiter
	// acmeChallenges backs the public ACME HTTP-01 challenge route
	// (handleACMEChallenge, certificates.go); see ServerDeps.ACMEChallenges. A
	// nil value makes the route 404 rather than panic.
	acmeChallenges certissue.ChallengeStore
	// edgeScheme records whether encrypted (vs plaintext) traffic is actually
	// arriving from the fronting reverse proxy, via the $scheme hop header nginx
	// sets in every one of its header-setting blocks (edge_scheme.go). This is
	// the precondition the plaintext-refusal switch needs before it can be armed:
	// with an upstream proxy, this is the only way to know whether that proxy
	// speaks TLS to the gateway. Written by noteEdgeScheme on every public
	// request (serveWith) and read by edgeGateVerdict/ArmEdgeRequireHTTPS.
	// Nil-safe (its Note/Seen are no-ops/zero-value on a nil receiver), so a bare
	// &Server{} built without New still works, mirroring Benchmarks/Limiter above.
	edgeScheme *edgeSchemeTracker
	// certEdgeRequireHTTPSDisable is a straight copy of ServerDeps.
	// CertEdgeRequireHTTPSDisable -- see that field's doc comment for why it
	// is a plain bool here rather than something read through s.Portal.
	certEdgeRequireHTTPSDisable bool
	// edgeSwitch is the TTL cache (settingCache, invalidatable mode -- ttlcache.go)
	// edgeRequireHTTPSOn (edge_scheme.go) uses so the plaintext gate does not issue
	// a system_settings store read on EVERY public request. Invalidated explicitly
	// by handleSystemSettings after a PUT that carried the switch, via
	// edgeSwitch.Invalidate() (invalidateEdgeRequireHTTPSCache).
	//
	// settingCache's generation counter is bumped by every Invalidate() and
	// captured by a reader before it leaves the lock, so a read that STARTED
	// before a disarming PUT cannot write its now-stale value back with a fresh
	// TTL afterwards -- see edgeRequireHTTPSOn.
	edgeSwitch settingCache[bool]
	// edgeWarn is the per-path throttle (warnThrottle -- ttlcache.go) for the
	// plaintext gate's refusal log line (shouldLogEdgeGateRefusal, edge_scheme.go).
	// One Warn per refused REQUEST would let a retrying client evict the
	// 2000-entry log ring the locked-out operator needs to read.
	edgeWarn warnThrottle

	// certMeshRequireTLSDisable is a straight copy of ServerDeps.
	// CertMeshRequireTLSDisable -- P3's env-only kill switch for the mesh
	// listener's plaintext-refusal gate (agent_mesh_gate.go).
	certMeshRequireTLSDisable bool
	// meshSwitch is the TTL cache (settingCache, invalidatable mode -- ttlcache.go)
	// meshRequireTLSOn uses so the mesh gate does not read system_settings on EVERY
	// mesh request; shares the same generation-based disarm-race guard as
	// edgeSwitch above.
	meshSwitch settingCache[bool]
	// meshWarn is the per-path throttle (warnThrottle -- ttlcache.go) for the mesh
	// gate's refusal log line (shouldLogMeshGateRefusal).
	meshWarn warnThrottle
	// vendorLimitsWarn is the per-account throttle (warnThrottle -- ttlcache.go)
	// for the vendor cost gate's "limits could not be read" Warn
	// (shouldLogVendorLimitsReadFailure, vendor_cost_gate.go).
	vendorLimitsWarn warnThrottle

	// sourcePeerIP is the TTL cache (settingCache, TTL-only mode via GetTTL --
	// ttlcache.go) cachedGatewayPeerIP (agent_netbird_gate.go) uses for the
	// resolved gateway NetBird peer IP, so the netbird_only agent SOURCE check does
	// not call the live ResolveGatewayPeerIP (a NetBird management-API round trip)
	// on every agent-telemetry/stream request. Unlike the mesh/edge switches,
	// nothing ever calls Invalidate() on this one -- a short TTL alone bounds
	// staleness after an operator changes the selected gateway peer -- and that TTL
	// varies per call (GetTTL), shorter for an error-derived miss so a transient
	// NetBird blip self-heals fast.
	sourcePeerIP settingCache[string]
	// rateLimitEntitlements caches the portal's per-principal, per-account answer
	// behind rateLimitFiguresEntitled (ratelimit_headers.go); zero value ready.
	rateLimitEntitlements rateLimitEntitlementCache
	// rateLimitWindows remembers each principal's last subscription rate-limit
	// windows so they can ride along on /v1/messages responses from other providers
	// (ratelimit_window_cache.go). Nil in a bare &Server{}; the helpers tolerate that.
	rateLimitWindows *rateLimitWindowCache
	// vendorCooldowns is the process-local registry of vendor limit cooldowns,
	// shared with the resolver so a group skips a member that just hit a limit, and
	// with the portal service so the group view shows the cooldowns.
	vendorCooldowns *routing.VendorLimitCooldowns
	// codexRateLimitWindows is the Codex-family counterpart on /v1/responses, kept
	// apart so one principal using both clients never has one family evict the other.
	codexRateLimitWindows *rateLimitWindowCache
	// vendorEnabledCache / vendorRoutingModeCache are the TTL caches
	// (settingCache, invalidatable mode -- ttlcache.go) backing the resolver's
	// injected vendor-account accessors (SetVendorAccountAccessors), so the
	// per-user vendor branch does not issue a system_settings read on EVERY
	// resolve of the inference hot path. Both are invalidated explicitly by
	// handleSystemSettings after a PUT that carried the vendor flag / mode
	// (invalidateVendorSettingsCache), so an operator toggling either in the
	// portal sees the effect on the next request rather than after the TTL; they
	// share edgeSwitch's generation-based disarm-race guard.
	vendorEnabledCache     settingCache[bool]
	vendorRoutingModeCache settingCache[string]
	// vendorSubscriptionsEnabledCache is the same kind of cache for the
	// vendor_subscriptions_enabled switch (subscription-type accounts only) that
	// the resolver's third injected accessor reads; invalidateVendorSettingsCache
	// drops it after a PUT that carried the switch.
	vendorSubscriptionsEnabledCache settingCache[bool]
	// anthropicPromptCachingCache is the TTL cache (settingCache, invalidatable
	// mode) behind anthropicPromptCachingEnabledCached, so the Anthropic
	// prompt-cache policy (applyAnthropicCachePolicy) does not issue a
	// system_settings read on every translate dispatch. handleSystemSettings
	// invalidates it after a PUT that carried anthropic_prompt_caching_enabled
	// (invalidateAnthropicPromptCachingCache), so a toggle applies on the next
	// request rather than after the TTL.
	anthropicPromptCachingCache settingCache[bool]
	// speculationSeenMu guards speculationSeen: the set of mapping ids whose
	// routing.CapabilitySpeculationObserved verdict this PROCESS has already
	// claimed, consulted by claimSpeculationObserved (inference_complete.go) on
	// every completion whose upstream reported drafted tokens.
	//
	// A plain mutex rather than a sync.Map (which this repository uses nowhere)
	// because the operation is a single atomic CLAIM -- test-and-set in one
	// critical section -- and that is exactly what makes concurrent first
	// sightings of the same mapping produce ONE store write instead of several.
	// Lazily created inside the claim so a Server built directly (bypassing New,
	// as many tests do) works from its zero value, mirroring the nil-safe
	// registries above.
	//
	// It needs no eviction and must not grow one: it is bounded by the number of
	// model mappings that have ever served a speculating completion in this
	// process, holds one map key each, and is deliberately forgotten on restart
	// (a fresh process re-observes the fact from the next completion it relays).
	speculationSeenMu sync.Mutex
	speculationSeen   map[string]struct{}

	// runtimePush runs PushRuntimeConfig as at most one worker per server
	// (runtimeConfigPusher). By value and usable at its zero value, like
	// speculationSeenMu above, so a Server built directly (bypassing New)
	// pushes through it too.
	runtimePush runtimeConfigPusher

	// transferPush runs PushTransferDocument, one worker per server, like
	// runtimePush; storageProgress keeps the live progress of storage jobs.
	// Both are usable at their zero value.
	transferPush    runtimeConfigPusher
	storageProgress storageProgressRegistry
	// workloadPush runs PushWorkloadDocument, one worker per server.
	workloadPush runtimeConfigPusher

	// storageListener relays upload chunks to storage listeners; built on
	// first use (storageListenerClient), or set beforehand by a test.
	storageListenerOnce sync.Once
	storageListener     *storageListenerClient
	// refImages is the reference image manifest poller and its one running
	// import (workload_image_import.go); usable at its zero value.
	refImages referenceImagePoller

	// The brokers (git_broker.go, http_broker.go). brokerMaxBytes caps one
	// request body and one response body (0 = defaultBrokerMaxBytes);
	// brokerDenyAddrs are the gateway's own listener addresses, refused even
	// when an entry allows private addresses. The last three are test seams,
	// nil in production: a resolver for the upstream dialer, a rewrite of the
	// safefetch options (a loopback test server) and of the built upstream URL.
	brokerMaxBytes   int64
	brokerDenyAddrs  []netip.Addr
	brokerResolver   safefetch.Resolver
	brokerTransform  func(safefetch.Options) safefetch.Options
	brokerRewriteURL func(*url.URL)
	// containerRouter proxies container URLs to agent workload routers;
	// built on first use (containerRouterClient), or set by a test.
	// containerHeaderTimeout and containerRecheckInterval replace the header
	// budget rule and the 60 s session re-check in tests.
	containerRouterOnce      sync.Once
	containerRouter          *storageListenerClient
	containerHeaderTimeout   func(startupSeconds int) time.Duration
	containerRecheckInterval time.Duration

	// settingsVolatile mirrors ServerDeps.SettingsVolatile — the volatile flag the
	// subscription dispatch path passes to vendorauth.SealTokenSet when it reseals
	// a refreshed OAuth token (enc: with a cipher, plain: on the keyless memory
	// driver). Zero value (false) is the disk-driver default.
	settingsVolatile bool

	// vendorRefreshMu guards vendorRefreshLocks, the per-account mutex map that
	// SERIALIZES OAuth-token refresh for one subscription account across concurrent
	// dispatches (subscriptionAuthCtx). Without it two near-simultaneous requests
	// for the same account could both refresh — burning the (often single-use)
	// refresh token and racing the reseal. A short-lived map guarded by this mutex,
	// lazily created, usable at the zero value like speculationSeenMu above so a
	// Server built directly (bypassing New) still locks. The per-account mutexes
	// are never deleted: they are bounded by the number of distinct subscription
	// accounts this process has dispatched (small) and each holds one map key.
	vendorRefreshMu    sync.Mutex
	vendorRefreshLocks map[string]*sync.Mutex

	// installedWrites serializes the installed-package inventory write of one
	// AI server (replace, then note with the portal) and remembers the time of
	// the newest one, so an older report (an HTTP sample racing a WebSocket
	// frame, or the old connection during a reconnect) never lands behind a
	// newer one (writeBackInstalledPackages). Guarded by installedWritesMu,
	// lazily created like vendorRefreshLocks; one small entry per AI server
	// that reported an inventory to this process.
	installedWritesMu sync.Mutex
	installedWrites   map[string]*installedWrite

	// copilotExchangeFailed is the per-account negative cache of the last failed
	// (non-terminal) Copilot token exchange: each key (the account id, or
	// copilotProxyBackoffKey) maps to the end of its backoff window. Guarded by
	// copilotExchangeFailedMu and lazily created. Entries are written and read
	// only while the account's lockVendorAccount is held, so the check and the
	// exchange are one step.
	copilotExchangeFailedMu sync.Mutex
	copilotExchangeFailed   map[string]time.Time

	// vendorLimitLogLast is the per-account time of the last Copilot limit-answer
	// Info line (claimVendorLimitLog), guarded by vendorLimitLogMu, lazily created.
	vendorLimitLogMu   sync.Mutex
	vendorLimitLogLast map[string]time.Time

	// now is the clock of the Copilot exchange backoff window only (nil means
	// time.Now); token expiry in vendorauth always uses wall time. The
	// copilotExchangeFailed map is bounded by the number of Copilot accounts and
	// prunes an entry when it is touched after expiring or on a success.
	now func() time.Time

	// vendorAnthropicEndpoints are the OAuth endpoints used to refresh an Anthropic
	// subscription account's access token at dispatch. Left zero it falls back to
	// vendorauth.DefaultAnthropicEndpoints() (anthropicRefreshEndpoints); a test
	// overrides TokenURL to an httptest server.
	vendorAnthropicEndpoints vendorauth.Endpoints

	// vendorOpenAIEndpoints are the OAuth endpoints used to refresh an OpenAI
	// (Codex ChatGPT-subscription) account's access token at dispatch (Milestone
	// 5b). Left zero it falls back to vendorauth.DefaultOpenAIEndpoints()
	// (openAIRefreshEndpoints); a test overrides TokenURL to an httptest server.
	// Kept separate from vendorAnthropicEndpoints so an OpenAI refresh token is
	// NEVER sent to the Anthropic token endpoint, and vice versa.
	vendorOpenAIEndpoints vendorauth.Endpoints

	// vendorCopilotEndpoints are the GitHub endpoints a GitHub Copilot account's
	// bearer is re-exchanged against at dispatch. Left zero it falls back to
	// vendorauth.DefaultCopilotEndpoints() (copilotRefreshEndpoints); a test
	// overrides TokenExchangeURL to an httptest server. The GitHub token goes only
	// to these endpoints.
	vendorCopilotEndpoints vendorauth.CopilotEndpoints
}

// portalProvisioningGate adapts portal.API's AllowedServerIDs onto the
// routing.ProvisioningGate seam (Resource Groups Phase 2, spec
// 2026-08-12-resource-groups-phase-2-provisioning) so the resolver can filter
// candidate servers by resource-group provisioning without importing
// internal/portal directly into internal/routing.
type portalProvisioningGate struct{ api portal.API }

func (g portalProvisioningGate) AllowedServerIDs(ctx context.Context, p auth.Token, ids []string) (map[string]bool, error) {
	return g.api.AllowedServerIDs(ctx, p, ids)
}

// portalVendorAccountEnumerator adapts portal.API's VendorAccountsForRouting onto the
// routing.VendorAccountEnumerator seam (shared vendor accounts, #183, spec
// 2026-10-15 section 8) so the resolver can ask which vendor accounts a principal
// may route to -- its own, then the live-shared ones in a resource group it is
// provisioned into -- without importing internal/portal into internal/routing.
// Unlike portalProvisioningGate, an UNWIRED seam must fail closed to owner-only;
// see the wiring in New.
type portalVendorAccountEnumerator struct{ api portal.API }

func (e portalVendorAccountEnumerator) VendorAccountsForRouting(ctx context.Context, p auth.Token) ([]routing.VendorAccount, error) {
	return e.api.VendorAccountsForRouting(ctx, p)
}

// EffectiveTrustedProxyHops is the hop count clientIP reads X-Forwarded-For
// with for a configured OP_AI_GATEWAY_TRUSTED_PROXY_HOPS of n: a value below 1
// reads as defaultTrustedProxyHops, the bundled nginx alone.
func EffectiveTrustedProxyHops(n int) int {
	if n < 1 {
		return defaultTrustedProxyHops
	}
	return n
}

func New(deps ServerDeps) *Server {
	providerClient := deps.Provider
	if providerClient == nil {
		providerClient = provider.NewMock()
	}
	broker := deps.UsageEvents
	if broker == nil {
		broker = usage.NewBroker()
	}
	appHealth := deps.AppHealth
	if appHealth == nil {
		appHealth = NewAppHealthRegistry(broker)
	}
	appImageOptions := deps.AppImageOptions
	if appImageOptions == nil {
		appImageOptions = NewAppImageOptionsRegistry()
	}
	resolver := deps.Resolver
	if resolver == nil && deps.Routes != nil {
		// The app-health registry gates routing on reachability; it satisfies
		// routing.ReachabilityChecker via its Reachable method (unknown → true,
		// lenient). A pre-built deps.Resolver keeps its own checker.
		resolver = routing.NewResolver(deps.Routes, nil, appHealth)
	}
	captureMaxBytes := deps.CaptureMaxBytes
	if captureMaxBytes <= 0 {
		captureMaxBytes = defaultCaptureMaxBytes
	}
	maxImageEditBodyBytes := int64(deps.MaxImageEditBodyBytes)
	if maxImageEditBodyBytes <= 0 {
		maxImageEditBodyBytes = defaultMaxImageEditBodyBytes
	}
	maxDecisionsBodyBytes := int64(deps.MaxDecisionsBodyBytes)
	if maxDecisionsBodyBytes <= 0 {
		maxDecisionsBodyBytes = defaultDecisionsBodyBytes
	}
	maxAudioTranscriptionBodyBytes := int64(deps.MaxAudioTranscriptionBodyBytes)
	if maxAudioTranscriptionBodyBytes <= 0 {
		maxAudioTranscriptionBodyBytes = defaultMaxAudioTranscriptionBodyBytes
	}
	maxChatAudioBytes := deps.MaxChatAudioBytes
	if maxChatAudioBytes <= 0 {
		maxChatAudioBytes = DefaultMaxChatAudioBytes
	}
	maxChatBlobBytes := deps.MaxChatBlobBytes
	if maxChatBlobBytes <= 0 {
		maxChatBlobBytes = portal.DefaultMaxChatBlobBytes
	}
	voiceCoLoadTimeout := deps.VoiceCoLoadTimeout
	if voiceCoLoadTimeout <= 0 {
		voiceCoLoadTimeout = DefaultVoiceCoLoadTimeout
	}
	voiceTiming := resolveVoiceTiming(deps.VoiceTiming)
	realtimeMaxSession := deps.RealtimeMaxSession
	switch {
	case deps.RealtimeMaxSessionOff:
		realtimeMaxSession = 0
	case realtimeMaxSession <= 0:
		realtimeMaxSession = DefaultRealtimeMaxSession
	}
	serverPerf := deps.ServerPerf
	if serverPerf == nil {
		serverPerf = NewServerPerfRegistry()
	}
	loadedModels := deps.LoadedModels
	if loadedModels == nil {
		loadedModels = NewLoadedModelRegistry()
	}
	agentPresence := deps.AgentPresence
	if agentPresence == nil {
		agentPresence = NewAgentPresenceRegistry(0)
	}
	agentCertReports := deps.AgentCertReports
	if agentCertReports == nil {
		agentCertReports = NewAgentCertReportRegistry()
	}
	agentTransport := deps.AgentTransport
	if agentTransport == nil {
		agentTransport = NewAgentTransportRegistry()
	}
	agentProxyStatus := deps.AgentProxyStatus
	if agentProxyStatus == nil {
		agentProxyStatus = NewAgentProxyStatusRegistry()
	}
	agentStreams := deps.AgentStreams
	if agentStreams == nil {
		agentStreams = NewAgentStreamRegistry()
	}
	agentFeatures := deps.AgentFeatures
	if agentFeatures == nil {
		agentFeatures = newAgentFeaturesRegistry()
	}
	runtimeStatus := deps.RuntimeStatus
	if runtimeStatus == nil {
		runtimeStatus = newRuntimeStatusRegistry()
	}
	runtimeLogs := deps.RuntimeLogs
	if runtimeLogs == nil {
		runtimeLogs = newRuntimeLogRegistry()
	}
	// The one place that holds both registries, which is why the "tell the
	// agent what to stream" hook is bound here rather than in either of them:
	// the log registry knows WHICH specs are being watched, the agent-stream
	// registry knows HOW to reach the agent, and neither should have to know
	// the other's type.
	runtimeLogs.setNotify(agentStreams.NotifyRuntimeLogWatch)
	workloadLogs := newRuntimeLogRegistry()
	workloadLogs.setNotify(agentStreams.NotifyWorkloadLogWatch)
	benchmarks := deps.Benchmarks
	if benchmarks == nil {
		benchmarks = NewBenchmarkRegistry()
	}
	// edgeScheme is purely in-process, volatile state (two timestamps) with no
	// external dependency to inject, so -- unlike the registries above -- there
	// is no ServerDeps override for it; New always allocates a fresh one.
	edgeScheme := &edgeSchemeTracker{}
	// The model-group registry feeds the resolver's GroupResolver (group failover) and,
	// as the portal's GroupCache, is refreshed after every group / model-setting write.
	// A nil deps.Groups gets a fresh store-backed registry so a bare test Server still
	// carries a usable one (the type is nil-safe either way).
	groups := deps.Groups
	if groups == nil {
		groups = NewGroupRegistry(deps.Routes)
	}
	// limiter: a nil deps.Limiter gets a fresh instance backed by deps.Routes
	// (routing.Store structurally satisfies the limiter's narrow
	// PrincipalLimitStore via PrincipalLimits/UsageAggregateSince), so a bare
	// test Server still carries a usable, nil-safe limiter (and NewPrincipalLimiter
	// itself tolerates a nil deps.Routes -- see its doc comment).
	limiter := deps.Limiter
	if limiter == nil {
		limiter = NewPrincipalLimiter(deps.Routes, PrincipalLimiterOptions{})
	}
	// The active-request registry is both the Server's in-flight tracker AND the
	// resolver's ServerActivityChecker (swap-protection): the SAME instance so the
	// two views stay consistent. Its Add/Remove feed per-server in-flight + last-
	// completion, which the resolver consults to protect an actively-used loaded
	// model from eviction.
	active := newActiveRegistry(broker)
	// CP4 admission queue: an unpinned request whose every candidate is at its
	// effective concurrency cap parks here until a slot frees, and so does a pinned one
	// that needs a free live slot on its pinned server. active.Remove feeds
	// the slot-free signal (release) via the attached queue.
	admission := newAdmissionQueue(deps.AdmissionQueueMaxDepth)
	active.setAdmission(admission)
	liveSessions := newLiveSessionRegistry()
	swapProtectWindow := deps.SwapProtectWindow
	if swapProtectWindow <= 0 {
		swapProtectWindow = 30 * time.Second
	}
	sessionReservationWindow := deps.SessionReservationWindow
	if sessionReservationWindow <= 0 {
		sessionReservationWindow = 60 * time.Second
	}
	capacityVRAMMarginPct := deps.CapacityVRAMSafetyMarginPercent
	if capacityVRAMMarginPct <= 0 {
		capacityVRAMMarginPct = 10
	}
	capacityMaxConcurrency := deps.CapacityMaxConcurrency
	if capacityMaxConcurrency <= 0 {
		capacityMaxConcurrency = 64
	}
	capacitySettleSeconds := deps.CapacitySettleSeconds
	if capacitySettleSeconds <= 0 {
		capacitySettleSeconds = 5
	}
	energySettleDelay := time.Duration(deps.EnergySettleSeconds) * time.Second
	if energySettleDelay <= 0 {
		energySettleDelay = defaultEnergySettleDelay
	}
	energyBackfillWindow := deps.EnergyBackfillWindow
	if energyBackfillWindow <= 0 {
		energyBackfillWindow = defaultEnergyBackfillWindow
	}
	energyIdleWindow := time.Duration(deps.EnergyIdleWindowSeconds) * time.Second
	if energyIdleWindow <= 0 {
		energyIdleWindow = time.Hour
	}
	energyIdle := newIdleTracker(energyIdleWindow)
	// The instance source the resolver expands candidates with; the instance
	// scaler (wired below, once s exists) counts instances through the same one.
	var instances *instanceSource
	// A running benchmark reserves its server in this registry; wiring it as the
	// resolver's ServerBusyChecker excludes that server from new routing while a
	// run is in flight. SetServerBusyChecker accepts the same instance the
	// Server holds so the two views stay consistent.
	//
	// The loaded-model registry is wired as the resolver's LoadedModelChecker so
	// selection can prefer a server that already has the requested model resident
	// (avoiding a cold load/swap). *LoadedModelRegistry satisfies
	// routing.LoadedModelChecker via its LoadedAppModels method; it is the SAME
	// instance the Server holds so the two views stay consistent.
	if resolver != nil {
		resolver.SetServerBusyChecker(benchmarks)
		resolver.SetLoadedModelChecker(loadedModels)
		resolver.SetServerActivityChecker(active, swapProtectWindow)
		// The same registry counts in-flight requests per instance key, which caps
		// each instance of a replicable spec at its instance_parallelism.
		resolver.SetInstanceActivityChecker(active)
		// A live session's resolve passes over an instance whose one live slot the
		// SAME registry the live relay acquires from already holds.
		resolver.SetLiveSlotChecker(liveSessions)
		// The runtime-status registry (Task 13) is wired as the resolver's
		// RuntimeModelStateChecker so scoring uses live PER-MODEL active/queue counts
		// (not just the whole server's telemetry) and selection can prefer an
		// already-starting instance of the requested model over cold-starting another.
		// runtimeModelStateChecker wraps the SAME registry instance the Server publishes
		// agent telemetry into, so the resolver's view stays consistent with it.
		resolver.SetRuntimeModelStateChecker(newRuntimeModelStateChecker(runtimeStatus, agentFeatures))
		// The same two registries feed the resolver's InstanceSource, which expands a
		// replicable spec's mapping into the instances its agent reports running. It
		// reads the spec through deps.Routes, so without a store nothing is expanded
		// and every candidate stays its mapping's instance 0.
		if deps.Routes != nil {
			instances = newInstanceSource(deps.Routes, agentFeatures, runtimeStatus)
			resolver.SetInstanceSource(instances)
		}
		resolver.SetSessionReservation(sessionReservationWindow)
		resolver.SetAdmissionController(admission)
		resolver.SetGroupResolver(groups)
		// The resource-group provisioning gate (Resource Groups Phase 2) is wired
		// only when a real portal.API is available: deps.Portal is optional, and a
		// portalProvisioningGate wrapping a nil api would make r.provisioning
		// non-nil while every call panics (nil-interface method call) -- the
		// resolver's "nil gate = no-op" invariant requires a genuinely nil gate,
		// not a non-nil gate around a nil api.
		if deps.Portal != nil {
			resolver.SetProvisioningGate(portalProvisioningGate{api: deps.Portal})
			// The shared-vendor-account grant, wired under the same rule (a
			// genuinely nil seam, never a non-nil adapter around a nil api) but with
			// the OPPOSITE meaning of nil: without a portal the resolver falls back
			// to OWNER-ONLY vendor accounts, never allow-all.
			resolver.SetVendorAccountEnumerator(portalVendorAccountEnumerator{api: deps.Portal})
			// The group failover's on-demand usage pull: the portal service throttles
			// it and runs it off the resolve path. A genuinely nil seam without a
			// portal, like the two above.
			resolver.SetVendorUsagePuller(deps.Portal)
		}
		// SetModelWarmer is deferred until after s is built (the warmer needs the fully-
		// assembled Server for its provider/routes/upstream-auth); see below.
	}
	s := &Server{
		rateLimitWindows:            newRateLimitWindowCache(10000),
		codexRateLimitWindows:       newRateLimitWindowCache(10000),
		Tokens:                      deps.Tokens,
		Usage:                       deps.Usage,
		UsageEvents:                 broker,
		Captures:                    deps.Captures,
		Provider:                    providerClient,
		Routes:                      deps.Routes,
		Resolver:                    resolver,
		LastUsedModelWriter:         deps.LastUsedModelWriter,
		Portal:                      deps.Portal,
		agentBinaryDir:              deps.AgentBinaryDir,
		Account:                     deps.Account,
		CookieSecure:                deps.CookieSecure,
		SessionMaxAge:               deps.SessionMaxAge,
		PublicURL:                   deps.PublicURL,
		trustedProxyHops:            deps.TrustedProxyHops,
		brokerMaxBytes:              deps.BrokerMaxBytes,
		brokerDenyAddrs:             safefetch.OwnAddrs(deps.ListenAddrs),
		streamIdleTimeout:           deps.StreamIdleTimeout,
		realtimeMaxSession:          realtimeMaxSession,
		pushRuntimeConfigTimeout:    defaultPushRuntimeConfigTimeout,
		pushRuntimeConfigSpacing:    defaultPushRuntimeConfigSpacing,
		selfBaseURL:                 deps.SelfBaseURL,
		Cipher:                      deps.Cipher,
		settingsVolatile:            deps.SettingsVolatile,
		captureMaxBytes:             captureMaxBytes,
		maxImageEditBodyBytes:       maxImageEditBodyBytes,
		CaptureEnabled:              deps.CaptureEnabled,
		CaptureOverride:             deps.CaptureOverride,
		Active:                      active,
		AppHealth:                   appHealth,
		AppImageOptions:             appImageOptions,
		capacityVRAMMarginPct:       capacityVRAMMarginPct,
		capacityMaxConcurrency:      capacityMaxConcurrency,
		capacitySettleSeconds:       capacitySettleSeconds,
		capacitySettle:              time.Duration(capacitySettleSeconds) * time.Second,
		audioRealtimeMinFactor:      positiveOr(deps.AudioRealtimeMinFactor, defaultAudioRealtimeMinFactor),
		audioConcurrencyMax:         positiveOr(deps.AudioConcurrencyMax, defaultAudioConcurrencyMax),
		mux:                         http.NewServeMux(),
		agentMux:                    http.NewServeMux(),
		internalAuthSecret:          deps.InternalAuthSecret,
		users:                       deps.Users,
		ChatRuns:                    deps.ChatRuns,
		ServerPerf:                  serverPerf,
		LoadedModels:                loadedModels,
		AgentPresence:               agentPresence,
		AgentCertReports:            agentCertReports,
		AgentTransport:              agentTransport,
		AgentProxyStatus:            agentProxyStatus,
		AgentStreams:                agentStreams,
		AgentFeatures:               agentFeatures,
		RuntimeStatus:               runtimeStatus,
		RuntimeLogs:                 runtimeLogs,
		WorkloadLogs:                workloadLogs,
		onAgentReactivated:          deps.OnAgentReactivated,
		triggerCertReconcile:        deps.TriggerCertReconcile,
		Benchmarks:                  benchmarks,
		Groups:                      groups,
		newMailer:                   deps.NewMailer,
		Logs:                        deps.Logs,
		Tracing:                     deps.Tracing,
		tracingOTLPSet:              deps.TracingOTLPSet,
		EnergyIdle:                  energyIdle,
		energySettleDelay:           energySettleDelay,
		energyBackfillWindow:        energyBackfillWindow,
		Limiter:                     limiter,
		acmeChallenges:              deps.ACMEChallenges,
		edgeScheme:                  edgeScheme,
		certEdgeRequireHTTPSDisable: deps.CertEdgeRequireHTTPSDisable,
		certMeshRequireTLSDisable:   deps.CertMeshRequireTLSDisable,
		// multipart read cap of POST /v1/audio/transcriptions and /details (defaulted above)
		maxAudioTranscriptionBodyBytes: maxAudioTranscriptionBodyBytes,
		maxDecisionsBodyBytes:          maxDecisionsBodyBytes,
		maxChatAudioBytes:              maxChatAudioBytes,
		maxChatBlobBytes:               maxChatBlobBytes,
		liveTickets:                    newLiveTicketStore(),
		liveSessions:                   liveSessions,
		voiceTickets:                   newVoiceTicketStore(),
		voiceCoLoadTimeout:             voiceCoLoadTimeout,
		voiceTiming:                    voiceTiming,
		voicePrewarm:                   deps.VoicePrewarmEnabled,
		vendorCooldowns:                routing.NewVendorLimitCooldowns(),
	}
	if s.newMailer == nil {
		s.newMailer = func(cfg mail.Config) Mailer { return mail.New(cfg) }
	}
	// The climb_up load-ahead warmer needs the fully-built Server (provider, routes,
	// upstream-auth), so it is wired here rather than in the pre-s resolver-checker block.
	if resolver != nil {
		resolver.SetModelWarmer(newModelWarmer(s))
		resolver.SetVendorLimitCooldowns(s.vendorCooldowns)
		// The per-user vendor-account branch reads the vendor_accounts_enabled
		// master flag and the vendor_account_routing_mode through these cached
		// accessors (invalidated on a settings PUT), so it never hits the
		// system_settings store on the resolve hot path. Closed over s so they read
		// the SAME caches handleSystemSettings invalidates. A resolver with no
		// portal leaves the branch off (the accessors fail closed to disabled /
		// vendor_first); the subscriptions switch is the one default-ON accessor,
		// so without a portal it stays allowed (the branch is off anyway).
		resolver.SetVendorAccountAccessors(
			func() bool { return s.vendorAccountsEnabledCached(context.Background()) },
			func() string { return s.vendorAccountRoutingModeCached(context.Background()) },
			func() bool { return s.vendorSubscriptionsEnabledCached(context.Background()) },
		)
		// A voice chat's speech and transcription legs are gated by the real-time factor
		// the audio benchmark judges a ramp level by, so "real time" means one thing.
		resolver.SetAudioRealtimeMinFactor(s.audioRealtimeMinFactor)
	}
	// The instance scaler takes the resolver's instance demand: a request about to
	// park because every instance of its model is busy asks it for another. It needs
	// the built Server for the provider (read at each signal, so a provider without
	// the ensure route starts nothing), the upstream credential and the shutdown
	// context, and it counts instances through the resolver's own instance source.
	s.instanceClaims = newInstanceClaims()
	s.switchMemo = newRejectedBlobMemo(time.Now)
	if resolver != nil && instances != nil {
		s.instanceScaler = newInstanceScaler(instanceScalerDeps{
			store:     deps.Routes,
			routing:   resolver,
			instances: instances,
			statuses:  runtimeStatus,
			ensurer: func() provider.RuntimeEnsurer {
				ensurer, _ := s.Provider.(provider.RuntimeEnsurer)
				return ensurer
			},
			authCtx: s.upstreamAuthCtx,
			wake:    admission.release,
			base:    s.lifetime,
			now:     time.Now,
			claims:  s.instanceClaims,
		}, deps.InstanceScaleCooldown)
		// The resolver's one demand sink fans out: a request parked for a cold
		// llama.cpp RPC cluster head asks the cluster orchestration to form it,
		// every other demand goes to the instance scaler. The cluster gate reads
		// a mapping's spec through the instance source's cache, so a mapping that
		// is no head costs nothing beyond the read instance expansion makes. Both
		// read s.clusters at each call: it is built below.
		clusters := func() *clusterOrchestrator { return s.clusters }
		resolver.SetDemandSink(demandFanout{scaler: s.instanceScaler, clusters: clusters})
		resolver.SetClusterGate(&clusterRoutingGate{heads: instances, clusters: clusters, busy: benchmarks})
		s.clusterHeads = instances
	}
	if deps.Routes != nil {
		// Session bounds are compared with usage event times, which are UTC.
		s.clusterUsage = newClusterUsage(deps.Routes, s.PushRuntimeConfig, func() time.Time { return time.Now().UTC() })
		routes := deps.Routes
		s.clusterUsage.lastSeen = func(ctx context.Context, serverID string) (time.Time, bool) {
			srv, err := routes.AIServerByID(ctx, serverID)
			if err != nil || srv.LastSeenAt == nil {
				return time.Time{}, false
			}
			return *srv.LastSeenAt, true
		}
	}
	if s.Portal != nil {
		var runs clusterRunObserver
		if s.clusterUsage != nil {
			runs = s.clusterUsage
		}
		s.clusters = newClusterOrchestrator(clusterOrchestratorDeps{
			portal: s.Portal,
			agents: func() clusterAgentClient {
				agents, _ := s.Provider.(clusterAgentClient)
				return agents
			},
			statuses: runtimeStatus,
			authCtx:  s.upstreamAuthCtx,
			base:     s.lifetime,
			now:      time.Now,
			// A start's end wakes every request parked for the head's server.
			wake: admission.releaseAll,
			runs: runs,
			// Step one sends an agent the document it waits for when the
			// agent applied another one (checkConfigGate).
			push: s.PushRuntimeConfig,
		}, defaultClusterTimings())
	}
	s.routes()
	if deps.SetStorageJobProgressLookup != nil {
		deps.SetStorageJobProgressLookup(s.storageProgress.Get)
	}
	if deps.Portal != nil {
		s.mcpDirectory = deps.Portal
		s.mcpSealer = deps.Portal
		client := newMCPProviderClient()
		s.mcpSearchTest = mcpSearchTester(client)
		if deps.SetMcpProviderBlockedAt != nil {
			deps.SetMcpProviderBlockedAt(websearch.DuckDuckGoLastBlock)
		}
		if deps.Routes != nil {
			s.mcpMinter = newMcpMinter(deps.Portal, deps.PublicURL, nil)
			fileBackend := &fileService{s: s}
			s.mcp = newMCPGateway(mcpgw.Options{
				Directory: deps.Portal,
				Calls:     deps.Routes,
				Builtins: newMCPBuiltins(deps.Cipher, client, deps.ListenAddrs, s.mcpImageOptions(deps.Routes, deps.Portal),
					fileBackend, &fileSources{files: fileBackend}),
				MaxRequestBodyBytes: s.imageEditBodyLimit(),
				Now:                 time.Now,
				Remote:              s.mcpRemoteOptions(deps.Routes, s.mcpMinter),
				Approval:            s.approveAgentToolCall,
				KeepFile:            s.keepAgentToolFile,
			})
		}
	}
	if deps.Portal != nil {
		s.Areas = areas.New(areas.Options{Resolve: s.resolveArea, HTTP: s.areaHTTPClient})
	}
	s.agentRuns = newAgentRunRegistry()
	if deps.Portal != nil && deps.Routes != nil {
		s.AgentHub = acphub.New(s.newAgentHubDeps())
	}
	return s
}

// ClusterStatusReader is the cluster orchestration's state as the portal
// reads it (portal.ClusterStatusReader), nil on a server without one.
func (s *Server) ClusterStatusReader() portal.ClusterStatusReader {
	if s.clusters == nil {
		return nil
	}
	return s.clusters
}

// clusterReconcileInterval is how often the cluster reconciler runs a pass
// without a trigger: it picks up a kept-up head whose cooldown ended.
const clusterReconcileInterval = 30 * time.Second

// ClusterReconcileInterval is the cluster reconciler's tick period.
func (s *Server) ClusterReconcileInterval() time.Duration { return clusterReconcileInterval }

// ClusterReconcileTrigger is the channel that wakes the cluster reconciler
// beside its tick: a pushed runtime document, an exited head. nil (never
// fires) on a server without an orchestration.
func (s *Server) ClusterReconcileTrigger() <-chan struct{} { return s.clusters.TriggerChannel() }

// ReconcileClusters is one cluster reconciler pass
// (clusterOrchestrator.Reconcile): at boot, on every pushed runtime document,
// when a head exits and on the tick, it starts the pinned and force_running
// cluster heads members first. cmd/gateway runs it through startCancellable.
func (s *Server) ReconcileClusters(ctx context.Context) { s.clusters.Reconcile(ctx) }

// WaitClusterStarts returns once every cluster start and reconciler-spawned
// start has ended. cmd/gateway calls it in its cleanup, after the server's
// lifetime was cancelled (which ends each start) and before the store
// closes, so no start reads a closed store.
func (s *Server) WaitClusterStarts() { s.clusters.wait() }

// chatAudioCaps is the pair of caps the run executors bound a speech turn's audio by: the
// most decoded PCM bytes the whole turn may keep (maxChatAudioBytes) and the per-blob
// ceiling (maxChatBlobBytes) each part must fit, which sizes the parts (speechPartBytes).
// New has already defaulted both, so a Server built by it returns what it holds; a bare
// &Server{} holds 0 for each, and a value <= 0 is read here as the default New would have
// applied rather than as a cap of nothing (every clip over the audio cap, a part per sample).
func (s *Server) chatAudioCaps() (audioCap int64, blobCap int) {
	audioCap, blobCap = int64(s.maxChatAudioBytes), s.maxChatBlobBytes
	if audioCap <= 0 {
		audioCap = DefaultMaxChatAudioBytes
	}
	if blobCap <= 0 {
		blobCap = portal.DefaultMaxChatBlobBytes
	}
	return audioCap, blobCap
}

// AgentListenerActive reports whether ANY NetBird agent listener is currently
// bound — the plaintext bind OR the dedicated TLS bind (separate mode). It stays
// true while either is up so the public-mux netbird_only reject is armed unless
// no agent listener exists at all. Runtime-safe: the reconcile loop may update it
// (SetAgentPlainListener/SetAgentListenerTLSState) while request handlers read it
// (the netbird_only gate).
func (s *Server) AgentListenerActive() bool {
	s.agentMu.RLock()
	defer s.agentMu.RUnlock()
	return s.agentListenerActive || s.agentListenerTLS.Active
}

// AgentListenerAddr returns the bound plaintext agent-listener host:port ("" when
// inactive). The dedicated TLS bind's address (separate mode) is on
// AgentListenerTLSState().Address / AgentListenerStates().
func (s *Server) AgentListenerAddr() string {
	s.agentMu.RLock()
	defer s.agentMu.RUnlock()
	return s.agentListenerAddr
}

// AgentListenerState is one atomic snapshot of the plaintext agent bind, mirroring
// AgentListenerTLSState for the TLS bind. Exposed via AgentListenerStates for the
// portal status panel.
type AgentListenerState struct {
	Active  bool
	Address string
}

// AgentListenerStates returns both observable agent-listener slots at once (the
// plaintext bind and the TLS-carrying bind) under a single read lock, so the
// status panel sees a coherent pair rather than two independently-locked reads.
func (s *Server) AgentListenerStates() (AgentListenerState, AgentListenerTLSState) {
	s.agentMu.RLock()
	defer s.agentMu.RUnlock()
	return AgentListenerState{Active: s.agentListenerActive, Address: s.agentListenerAddr}, s.agentListenerTLS
}

// SetAgentPlainListener updates ONLY the plaintext agent-listener slot, leaving
// the TLS slot untouched — the separate-mode plaintext bind owns the plain slot
// while the dedicated TLS bind owns the TLS slot independently. Mutex-guarded,
// mirroring SetAgentListener.
func (s *Server) SetAgentPlainListener(active bool, addr string) {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	s.agentListenerActive = active
	s.agentListenerAddr = addr
}

// SetAgentListener updates the plaintext slot and, when going inactive, also
// clears the TLS slot. It is the combined-mode convenience (one socket owns both
// slots) and is retained for callers/tests that drive a single listener; the
// separate-mode binds use SetAgentPlainListener + SetAgentListenerTLSState so the
// two slots move independently.
func (s *Server) SetAgentListener(active bool, addr string) {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	s.agentListenerActive = active
	s.agentListenerAddr = addr
	if !active {
		s.agentListenerTLS = AgentListenerTLSState{}
	}
}

// AgentListenerTLSState is one atomic snapshot of the certificate the running
// mesh listener can actually serve. It is intentionally runtime state, not a
// projection of a certificate database row.
type AgentListenerTLSState struct {
	Active      bool
	Address     string
	Fingerprint string
	NotAfter    time.Time
}

func (s *Server) AgentListenerTLSState() AgentListenerTLSState {
	s.agentMu.RLock()
	defer s.agentMu.RUnlock()
	return s.agentListenerTLS
}

func (s *Server) SetAgentListenerTLSState(state AgentListenerTLSState) {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	s.agentListenerTLS = state
}

// SetBaseContext installs the server shutdown context. cmd/gateway calls it with a
// context cancelled on SIGTERM so open agent WebSocket handlers close cleanly.
func (s *Server) SetBaseContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.baseCtx.Store(&ctx)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// public=true: this is the listener the fronting reverse proxy talks to, so
	// it is the only one the plaintext gate guards.
	s.serveWith(w, r, s.mux, true)
}

// AgentHandler is the handler for the SECOND (NetBird) listener main() starts when
// an agent bind address is configured. It routes through the agent mux (the
// ungated agent-telemetry route + /healthz) with the SAME access-log wrapping as
// the main listener, so the agent path gets identical logging/flush behavior.
func (s *Server) AgentHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// public=false: the NetBird agent listener is NOT behind the fronting
		// reverse proxy (it binds the mesh IP directly and carries no hop header),
		// and gating it would be the agent lockout that is explicitly deferred to a
		// later phase.
		s.serveWith(w, r, s.agentMux, false)
	})
}

// serveWith applies the shared access-log wrapping and dispatches to the given mux
// (the main mux for the public listener, the agent mux for the NetBird listener).
//
// public says which listener called: it is an explicit parameter rather than a
// pointer comparison against s.mux so that every call site has to state it (a new
// caller cannot compile without deciding) and so wrapping a mux in middleware can
// never silently disengage the plaintext gate.
func (s *Server) serveWith(w http.ResponseWriter, r *http.Request, mux http.Handler, public bool) {
	// /healthz is polled every few seconds by the frontend connection gate — logging
	// it would drown the Logs view, so it bypasses the access log AND tracing. It is
	// also one of the plaintext gate's four unconditionally-open paths, so returning
	// here is consistent with (and belt-and-braces on top of) edgeGateOpenPath.
	if r.URL.Path == healthzPath {
		mux.ServeHTTP(w, r)
		return
	}
	// The plaintext gate. Its verdict is computed here -- BEFORE authentication, so
	// an unauthenticated attempt to POST credentials to /api/auth/login in the clear
	// is refused too -- but it is APPLIED at the dispatch point below instead of
	// returning early, so a refusal still gets a span and an access-log line. An
	// operator who has locked themselves out needs to see that in the Logs view.
	gateRedirect, gateRefuse := false, false
	meshRefuse, sourceRefuse := false, false
	if public {
		// Record the hop BEFORE the verdict, so a refused plaintext request still
		// counts as plaintext evidence for the operator's "last unencrypted request"
		// display. countsAsObservation decides what may count at all.
		s.noteEdgeScheme(r, time.Now())
		gateRedirect, gateRefuse = s.edgeGateVerdict(r)
	} else {
		// The mesh plaintext-refusal gate guards ONLY the agent listener. Like the
		// edge gate the verdict is computed here (before auth) but applied at dispatch
		// so a refusal still gets a span and an access-log line.
		meshRefuse = s.meshGateRefuses(r)
		// The netbird_only SOURCE gate (agent_netbird_gate.go) refuses a
		// host-published agent bind (plain or TLS) whose connection did not arrive
		// over the NetBird mesh: the request's LOCAL address must equal the
		// gateway's own mesh peer IP. A mesh-bound listener's local address IS the
		// mesh peer IP, so this is a no-op there. Verdict computed here (before
		// auth) but applied at dispatch, like the mesh gate above, so a refusal
		// still gets a span and an access-log line.
		sourceRefuse = s.agentSourceRefused(r)
	}
	// The MCP source marker is the gateway's own: only a request carrying the
	// internal secret keeps it.
	if !s.presentsInternalSecret(r) {
		r.Header.Del(mcpSourceHeaderName)
	}
	start := time.Now()

	// Open a request span. When tracing is disabled this is a cheap non-recording
	// span; ctx flows down so every ctx-carrying call joins the same trace. The
	// span is renamed to the matched route pattern after dispatch (r.Pattern is
	// populated by ServeMux on the same *Request).
	ctx, span := tracing.Start(r.Context(), r.Method)
	defer span.End()
	if !public {
		ctx = withAgentListenerContext(ctx)
	}
	r = r.WithContext(ctx)

	// Surface the trace id to inference clients (before any body is written) so a
	// Codex/Claude client can correlate its request — only when the span is real.
	if span.SpanContext().IsSampled() && isInferencePath(r.URL.Path) {
		w.Header().Set("X-Trace-Id", span.SpanContext().TraceID().String())
	}

	base := &accessLogResponseWriter{ResponseWriter: w, status: http.StatusOK}
	// Preserve the underlying writer's http.Flusher capability EXACTLY: streaming
	// code (completeStream et al.) does `w.(http.Flusher)` both to stream SSE and to
	// choose its no-flusher fallback. A wrapper that unconditionally implements
	// Flush would mask a non-flushing writer and break that fallback, so we only
	// expose Flush when the underlying writer actually has it. SetWriteDeadline is
	// reached separately via Unwrap + http.NewResponseController.
	var handler http.ResponseWriter = base
	if _, ok := w.(http.Flusher); ok {
		handler = flushingAccessLogResponseWriter{base}
	}
	switch {
	case gateRedirect || gateRefuse:
		// Make the reason visible at the default log level (the access-log line below
		// is Debug), but THROTTLED to one line per path per interval: a retrying
		// client would otherwise evict the 2000-entry log ring this record exists for.
		// The first refusal of any path is always logged immediately. Method, path and
		// remote only -- never a header value, so no bearer token or hop secret can
		// reach the log.
		if s.shouldLogEdgeGateRefusal(r.URL.Path, start) {
			slog.WarnContext(ctx, "plaintext request refused by the edge https gate",
				"method", r.Method,
				"path", r.URL.Path,
				"remote_addr", r.RemoteAddr,
				"redirect", gateRedirect)
		}
		writeEdgeGateRefusal(handler, r, gateRedirect)
	case meshRefuse:
		// Same throttle discipline as the edge gate: one Warn per path per interval,
		// method/path/remote only -- never a header value, so no bearer token leaks.
		if s.shouldLogMeshGateRefusal(r.URL.Path, start) {
			slog.WarnContext(ctx, "plaintext request refused by the mesh tls gate",
				"method", r.Method,
				"path", r.URL.Path,
				"remote_addr", r.RemoteAddr)
		}
		writeJSON(handler, http.StatusForbidden, apierror.Response("certificate.mesh_tls_required",
			"the mesh agent listener requires TLS; set the ServerAgent's gateway_url to https", ""))
	case sourceRefuse:
		// Same code/shape as the public-mux netbird_only gates (routes()): a
		// host-published agent bind refuses a request that did not arrive over the
		// NetBird mesh when netbird_only is on.
		writeJSON(handler, http.StatusForbidden, apierror.Response("netbird.only",
			"agent endpoint is restricted to the NetBird network", ""))
	case public && strings.HasPrefix(r.URL.Path, pathGitBroker):
		// Like the container URL: the remainder is checked by the broker itself
		// (400 broker.bad_path), so ServeMux must not clean or redirect it first.
		r.Pattern = pathGitBroker
		s.handleGitBroker(handler, r)
	case public && strings.HasPrefix(r.URL.Path, pathHTTPBroker):
		r.Pattern = pathHTTPBroker
		s.handleHTTPBroker(handler, r)
	case public && strings.HasPrefix(r.URL.Path, containerPathPrefix):
		// The container URL's remainder is forwarded verbatim ("//", "." and
		// ".." included; the slug is validated, so nothing escapes
		// /containers/<slug>), so ServeMux's path cleaning is bypassed.
		r.Pattern = containerPathPrefix
		s.handleContainerProxy(handler, r)
	default:
		mux.ServeHTTP(handler, r)
	}

	// r.Pattern is now the matched route (Go 1.22+ ServeMux sets it on r); rename
	// the span so it reads "POST /v1/chat/completions" not just "POST". Guarded by
	// IsRecording so the route-name string + attribute slice aren't built on the
	// disabled (default) path (SetName/SetAttributes are no-ops there anyway).
	if span.IsRecording() {
		routeName := r.Method
		if r.Pattern != "" {
			routeName = r.Method + " " + r.Pattern
		}
		span.SetName(routeName)
		span.SetAttributes(
			attribute.String("http.request.method", r.Method),
			attribute.String("http.route", r.Pattern),
			attribute.Int("http.response.status_code", base.status),
		)
	}

	// One line per request so ANY client↔gateway exchange leaves a trace in the
	// portal Logs view; DebugContext carries the trace id via the ctx.
	slog.DebugContext(ctx, "http request",
		"method", r.Method,
		"path", r.URL.Path,
		"status", base.status,
		"bytes", base.bytes,
		"duration_ms", time.Since(start).Milliseconds(),
		"remote_addr", r.RemoteAddr)
}

// isInferencePath reports whether p is one of the client-facing inference paths
// (where an X-Trace-Id response header helps a client correlate its request).
func isInferencePath(p string) bool {
	return strings.HasPrefix(p, "/v1/") ||
		strings.HasPrefix(p, "/openai/") ||
		strings.HasPrefix(p, "/anthropic/")
}

// accessLogResponseWriter records the final status code and byte count for the
// access log (an interim 1xx is forwarded but never recorded as the status). It
// exposes the underlying writer via Unwrap so http.NewResponseController
// can still reach SetWriteDeadline on the real connection. It deliberately does NOT
// implement http.Flusher — see flushingAccessLogResponseWriter and ServeHTTP.
//
// Known, benign trade-off: net/http's MaxBytesReader probes the ResponseWriter for
// its UNEXPORTED requestTooLarge() hook by a direct type assertion (no Unwrap
// traversal). Because that method's identifier is package-private to net/http, no
// wrapper in another package can satisfy it — so on an oversized body to a
// body-limited (control-plane) endpoint the early "close this keep-alive
// connection" optimization is skipped. The request is still correctly rejected
// (413 via *http.MaxBytesError) and net/http still closes the connection when it
// can't drain the body, so this is a lost micro-optimization, not a correctness
// bug. Inference/streaming endpoints read the body unlimited and never hit it.
type accessLogResponseWriter struct {
	http.ResponseWriter
	status int
	bytes  int
	wrote  bool
}

func (w *accessLogResponseWriter) WriteHeader(code int) {
	// An interim response (100 Continue, 102 Processing, 103 Early Hints) is not THE response:
	// net/http lets a handler send any number of them ahead of the final one. Forward it
	// without recording it, so the log and the span keep the real status. 101 Switching
	// Protocols is terminal (the connection leaves HTTP), so it is recorded like a final one.
	if isInterimStatus(code) {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

// isInterimStatus reports whether code is an informational 1xx that precedes the final
// response, i.e. every 1xx except 101 Switching Protocols (net/http's own split).
func isInterimStatus(code int) bool {
	return code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols
}

func (w *accessLogResponseWriter) Write(b []byte) (int, error) {
	w.wrote = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

func (w *accessLogResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// flushingAccessLogResponseWriter is the variant used only when the underlying
// writer is itself an http.Flusher, so the wrapper advertises Flusher iff the real
// writer does (preserving streaming capability detection).
type flushingAccessLogResponseWriter struct {
	*accessLogResponseWriter
}

func (w flushingAccessLogResponseWriter) Flush() {
	if f, ok := w.accessLogResponseWriter.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("/openai/v1/chat/completions", s.handleOpenAIChat)
	s.mux.HandleFunc("/v1/chat/completions", s.handleOpenAIChat)
	s.mux.HandleFunc("/openai/v1/responses", s.handleOpenAIResponses)
	s.mux.HandleFunc("/v1/responses", s.handleOpenAIResponses)
	s.mux.HandleFunc("/v1/codex/features", s.handleCodexFeatures)
	s.mux.HandleFunc("/openai/v1/codex/features", s.handleCodexFeatures)
	s.mux.HandleFunc("/openai/v1/alpha/search", s.handleCodexAlphaSearch)
	s.mux.HandleFunc("/v1/alpha/search", s.handleCodexAlphaSearch)
	s.mux.HandleFunc("/openai/v1/images/generations", s.handleOpenAIImages)
	s.mux.HandleFunc("/v1/images/generations", s.handleOpenAIImages)
	s.mux.HandleFunc("/openai/v1/images/edits", s.handleOpenAIImagesEdit)
	s.mux.HandleFunc("/v1/images/edits", s.handleOpenAIImagesEdit)
	s.mux.HandleFunc("/openai/v1/completions", s.handleOpenAICompletions)
	s.mux.HandleFunc("/v1/completions", s.handleOpenAICompletions)
	s.mux.HandleFunc("/openai/v1/audio/speech", s.handleOpenAISpeech)
	s.mux.HandleFunc("/v1/audio/speech", s.handleOpenAISpeech)
	s.mux.HandleFunc("/v1/systemone", s.handleSystemOne)
	s.mux.HandleFunc("/v1/systemone/models", s.handleSystemOneModels)
	s.mux.HandleFunc("/openai/v1/decisions", s.handleOpenAIDecisions)
	s.mux.HandleFunc("/v1/decisions", s.handleOpenAIDecisions)
	s.mux.HandleFunc("/openai/v1/audio/transcriptions", s.handleOpenAITranscription)
	s.mux.HandleFunc("/v1/audio/transcriptions", s.handleOpenAITranscription)
	s.mux.HandleFunc("/openai/v1/audio/transcriptions/details", s.handleOpenAITranscriptionDetails)
	s.mux.HandleFunc("/v1/audio/transcriptions/details", s.handleOpenAITranscriptionDetails)
	s.mux.HandleFunc("/openai/v1/audio/transcriptions/live", s.handleBearerLiveTranscription)
	s.mux.HandleFunc("/v1/audio/transcriptions/live", s.handleBearerLiveTranscription)
	s.mux.HandleFunc("/openai/v1/realtime", s.handleRealtime)
	s.mux.HandleFunc("/v1/realtime", s.handleRealtime)
	s.mux.HandleFunc("/openai/v1/audio/voices", s.handleAudioVoices)
	s.mux.HandleFunc("/v1/audio/voices", s.handleAudioVoices)
	s.mux.HandleFunc("/openai/v1/models", s.handleOpenAIModels)
	s.mux.HandleFunc("/v1/models", s.handleOpenAIModels)
	s.mux.HandleFunc("/openai/api/v1/models", s.handleLMStudioV1Models)
	s.mux.HandleFunc("/api/v1/models", s.handleLMStudioV1Models)
	s.mux.HandleFunc("/anthropic/v1/messages", s.handleAnthropicMessages)
	s.mux.HandleFunc("/v1/messages", s.handleAnthropicMessages)
	s.mux.HandleFunc("/anthropic/v1/messages/count_tokens", s.handleAnthropicCountTokens)
	s.mux.HandleFunc("/v1/messages/count_tokens", s.handleAnthropicCountTokens)
	s.mux.HandleFunc("/anthropic/v1/models", s.handleAnthropicModels)
	s.mux.HandleFunc("/api/auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("/api/auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("/api/auth/set-password", s.handleAuthSetPassword)
	s.mux.HandleFunc("/api/auth/session", s.handleAuthSession)
	s.mux.HandleFunc("/api/portal/password", s.handlePortalPassword)
	s.mux.HandleFunc("/api/portal/system-admin-mode", s.handleSystemAdminMode)
	s.mux.HandleFunc("/api/portal/language", s.handlePortalLanguage)
	s.mux.HandleFunc("/api/portal/chat-settings", s.handlePortalChatSettings)
	s.mux.HandleFunc("/api/portal/preferences", s.handlePortalPreferences)
	s.mux.HandleFunc("/api/portal/preferences/", s.handlePortalPreferenceItem)
	s.mux.HandleFunc("/api/usage", s.handleUsage)
	s.mux.HandleFunc("/api/portal/me", s.handlePortalMe)
	s.mux.HandleFunc("/api/portal/tokens", s.handlePortalTokens)
	s.mux.HandleFunc("/api/portal/tokens/", s.handlePortalTokenItem)
	s.mux.HandleFunc("/api/portal/chats", s.handlePortalChats)
	s.mux.HandleFunc("/api/portal/chats/", s.handlePortalChatItem)
	s.mux.HandleFunc(chatBlobRoutePrefix, s.handlePortalChatBlob)
	s.mux.HandleFunc("/api/portal/usage", s.handlePortalUsage)
	s.mux.HandleFunc("/api/portal/usage/stats", s.handlePortalUsageStats)
	s.mux.HandleFunc("/api/portal/usage/groups", s.handlePortalUsageGroups)
	s.mux.HandleFunc("/api/portal/pricing/models", s.handlePortalPricingModels)
	s.mux.HandleFunc("/api/portal/usage/timeseries", s.handlePortalUsageTimeSeries)
	s.mux.HandleFunc("/api/portal/usage/events", s.handlePortalUsageEvents)
	s.mux.HandleFunc("/api/portal/usage/active", s.handlePortalUsageActive)
	s.mux.HandleFunc("/api/portal/benchmarks/active", s.handlePortalBenchmarksActive)
	s.mux.HandleFunc("/api/portal/usage/captures/", s.handlePortalUsageCapture)
	s.mux.HandleFunc("/api/portal/dashboard", s.handlePortalDashboard)
	s.mux.HandleFunc("/api/portal/models", s.handlePortalModels)
	s.mux.HandleFunc("/api/portal/model-servers", s.handlePortalModelServers)
	s.mux.HandleFunc("/api/portal/model-servers/events", s.handlePortalModelServersEvents)
	s.mux.HandleFunc("/api/portal/model-image-options", s.handlePortalModelImageOptions)
	s.mux.HandleFunc("/api/portal/model-voices", s.handlePortalModelVoices)
	s.mux.HandleFunc("/api/portal/model-speech-streaming", s.handlePortalModelSpeechStreaming)
	s.mux.HandleFunc("/api/portal/model-speech-language", s.handlePortalModelSpeechLanguage)
	s.mux.HandleFunc("/api/portal/model-transcription-streaming", s.handlePortalModelTranscriptionStreaming)
	s.mux.HandleFunc("/api/portal/transcription-live-ticket", s.handlePortalLiveTranscriptionTicket)
	s.mux.HandleFunc("/api/portal/transcription-live", s.handleLiveTranscription)
	s.mux.HandleFunc("/api/portal/voice-chat-ticket", s.handlePortalVoiceChatTicket)
	s.mux.HandleFunc("/api/portal/voice-chat-synth", s.handlePortalVoiceChatSynth)
	s.mux.HandleFunc("/api/portal/chat-suggest", s.handlePortalChatSuggest)
	s.mux.HandleFunc("/api/portal/voice-chat", s.handleVoiceChat)
	s.mux.HandleFunc("/api/portal/model-group-servers", s.handlePortalModelGroupServers)
	s.mux.HandleFunc("/api/portal/servers", s.handlePortalServers)
	s.mux.HandleFunc("/api/portal/storage/enabled", s.handlePortalStorageModuleEnabled)
	s.mux.HandleFunc("/api/portal/files/enabled", s.handlePortalFilesModuleEnabled)
	s.mux.HandleFunc(pathPortalFilesAreas, s.handlePortalFilesAreas)
	s.registerPortalFileRoutes()
	s.mux.HandleFunc(pathPortalChatGroups, s.handlePortalChatGroups)
	s.mux.HandleFunc(pathPortalChatGroups+"/", s.handlePortalChatGroupItem)
	s.mux.HandleFunc(pathPortalFileProjects, s.handlePortalFileProjects)
	s.mux.HandleFunc(pathPortalFileProjects+"/", s.handlePortalFileProjectItem)
	s.mux.HandleFunc(pathPortalFileProjectInvites, s.handlePortalFileProjectInviteAccept)
	s.mux.HandleFunc(pathAdminFilesAreas, s.handleAdminFileAreas)
	s.mux.HandleFunc(pathAdminFilesAreas+"/", s.handleAdminFileAreaItem)
	s.mux.HandleFunc("/api/portal/workload/enabled", s.handlePortalWorkloadModuleEnabled)
	s.mux.HandleFunc("/api/portal/mcp/enabled", s.handlePortalMcpModuleEnabled)
	s.mux.HandleFunc("/api/portal/agents/enabled", s.handlePortalAgentsModuleEnabled)
	s.mux.HandleFunc(pathPortalAgents, s.handlePortalAgents)
	s.mux.HandleFunc(pathPortalAgents+"/", s.handlePortalAgentItem)
	// Registered explicitly so the longer pattern wins over /agents/{id}.
	s.mux.HandleFunc(pathPortalAgentSessions, s.handlePortalAgentSessions)
	s.mux.HandleFunc(pathPortalAgentSessions+"/", s.handlePortalAgentSessionItem)
	s.mux.HandleFunc("/api/portal/mcp-servers", s.handlePortalMcpServers)
	s.mux.HandleFunc("/api/portal/mcp-servers/", s.handlePortalMcpServerItem)
	s.mux.HandleFunc("/api/portal/me/mcp-servers", s.handlePortalMyMcpServers)
	s.mux.HandleFunc("/api/portal/me/vault-entries", s.handlePortalMyVaultEntries)
	s.mux.HandleFunc("/api/portal/me/agent-servers", s.handlePortalMyAgentServers)
	s.mux.HandleFunc(pathPortalMyVault, s.handlePortalMyVault)
	s.mux.HandleFunc(pathPortalMyVault+"/", s.handlePortalMyVaultItem)
	s.mux.HandleFunc(pathPortalVault, s.handlePortalSharedVault)
	s.mux.HandleFunc(pathPortalVault+"/", s.handlePortalSharedVaultItem)
	s.mux.HandleFunc(pathVaultEntries, s.handleVaultRelease)
	s.mux.HandleFunc(pathPortalMyMcpConnections, s.handlePortalMyMcpConnections)
	s.mux.HandleFunc(pathPortalMyMcpConnections+"/", s.handlePortalMyMcpConnection)
	// Public requests reach the container proxy straight from serveWith,
	// before ServeMux would clean (301) a path with "//", "." or "..".
	s.mux.HandleFunc(containerPathPrefix, s.handleContainerProxy)
	// The JWKS the container MCP servers verify their JWTs with: public and
	// unauthenticated by design (it holds public keys only).
	s.mux.HandleFunc(pathJWKS, s.handleJWKS)
	// The OAuth discovery documents and client registration of the MCP
	// authorization server: public and unauthenticated by design.
	s.mux.HandleFunc(pathOAuthProtectedResource, s.handleOAuthProtectedResource)
	s.mux.HandleFunc(pathOAuthProtectedResourceMcp, s.handleOAuthProtectedResource)
	s.mux.HandleFunc(strings.TrimSuffix(pathOAuthProtectedResourceMcp, "/"), s.handleOAuthProtectedResource)
	s.mux.HandleFunc(pathOAuthAuthorizationServer, s.handleOAuthAuthorizationServer)
	s.mux.HandleFunc(pathOAuthRegister, s.handleOAuthRegister)
	// The authorization, token and revocation endpoints (unauthenticated: the
	// code, its PKCE verifier or the refresh token authenticate) and the
	// portal's consent and connected-application routes (session).
	s.mux.HandleFunc(pathOAuthAuthorize, s.handleOAuthAuthorize)
	s.mux.HandleFunc(pathOAuthToken, s.handleOAuthToken)
	s.mux.HandleFunc(pathOAuthRevoke, s.handleOAuthRevoke)
	s.mux.HandleFunc(pathPortalOAuthRequests, s.handlePortalOAuthRequest)
	s.mux.HandleFunc(pathPortalMyOAuthGrants, s.handlePortalMyOAuthGrants)
	s.mux.HandleFunc(pathPortalMyOAuthGrants+"/", s.handlePortalMyOAuthGrants)
	s.mux.HandleFunc(pathPortalMcpSigningKeys, s.handlePortalMcpSigningKeys)
	s.mux.HandleFunc(pathPortalMcpSigningKeys+"/rotate", s.handlePortalMcpSigningKeysRotate)
	// The MCP gateway: bearer-only, on the public mux alone (the agent mux has
	// no route for it). handleMCP lifts the write deadlines itself.
	s.mux.HandleFunc("/mcp", s.handleMCP)
	s.mux.HandleFunc("/mcp/", s.handleMCP)
	// The external ACP endpoint: a WebSocket, bearer-only, public mux alone.
	s.mux.HandleFunc(acpPathPrefix, s.handleACP)
	s.mux.HandleFunc("/api/portal/storage-servers", s.handlePortalStorageServers)
	s.mux.HandleFunc("/api/portal/workload-servers", s.handlePortalWorkloadServers)
	s.mux.HandleFunc(pathPortalWorkloadContainers, s.handlePortalWorkloadContainers)
	s.mux.HandleFunc(pathPortalWorkloadContainers+"/", s.handlePortalWorkloadContainerItem)
	s.mux.HandleFunc(pathPortalWorkloadImages, s.handlePortalWorkloadImages)
	s.mux.HandleFunc(pathPortalWorkloadImages+"/", s.handlePortalWorkloadImageItem)
	s.mux.HandleFunc(pathPortalWorkloadImageChoices, s.handlePortalWorkloadImageChoices)
	s.mux.HandleFunc(pathPortalWorkloadImageImports, s.handlePortalWorkloadImageImports)
	s.mux.HandleFunc(pathPortalWorkloadImageProblems, s.handlePortalWorkloadImageProblems)
	s.mux.HandleFunc(pathPortalWorkloadImageProblems+"/", s.handlePortalWorkloadImageProblemAction)
	s.mux.HandleFunc("/api/portal/storage-servers/", s.handlePortalStorageServerItem)
	s.mux.HandleFunc("/api/portal/mirror/", s.handlePortalMirror)
	s.mux.HandleFunc("/api/portal/storage-jobs/", s.handlePortalStorageJobItem)
	s.mux.HandleFunc("/api/portal/servers/", s.handlePortalServerItem)
	s.mux.HandleFunc("/api/portal/vendor-accounts", s.handlePortalVendorAccounts)
	s.mux.HandleFunc("/api/portal/me/vendor-limits", s.handlePortalMyVendorLimits)
	s.mux.HandleFunc("/api/portal/vendor-accounts/enabled", s.handlePortalVendorAccountsEnabled)
	s.mux.HandleFunc("/api/portal/vendor-accounts/usable", s.handlePortalUsableVendorAccounts)
	s.mux.HandleFunc("/api/portal/vendor-accounts/", s.handlePortalVendorAccountItem)
	s.mux.HandleFunc(pathPortalVendorGroups, s.handlePortalVendorGroups)
	s.mux.HandleFunc(pathPortalVendorGroups+"/", s.handlePortalVendorGroupItem)
	s.mux.HandleFunc("/api/portal/vendor-account-admin-group-candidates", s.handleVendorAccountAdminGroupCandidates)
	s.mux.HandleFunc("/api/portal/server-admin-group-candidates", s.handleServerAdminGroupCandidates)
	s.mux.HandleFunc("/api/portal/service-admin-group-candidates", s.handleServiceAdminGroupCandidates)
	s.mux.HandleFunc("/api/portal/resource-group-admin-group-candidates", s.handleResourceGroupAdminGroupCandidates)
	s.mux.HandleFunc("/api/portal/resource-groups", s.handlePortalResourceGroups)
	s.mux.HandleFunc("/api/portal/resource-groups/", s.handlePortalResourceGroupItem)
	s.mux.HandleFunc("/api/portal/services", s.handlePortalServices)
	s.mux.HandleFunc("/api/portal/services/", s.handlePortalServiceItem)
	s.mux.HandleFunc("/api/portal/applications/", s.handlePortalApplicationItem)
	s.mux.HandleFunc("/api/portal/mappings/", s.handlePortalMappingItem)
	s.mux.HandleFunc("/api/portal/model-groups", s.handlePortalModelGroups)
	s.mux.HandleFunc("/api/portal/model-groups/", s.handlePortalModelGroupItem)
	s.mux.HandleFunc("/api/portal/model-settings/", s.handlePortalModelSettingItem)
	s.mux.HandleFunc("/api/portal/admin/users/", s.handlePortalAdminUserLimits)
	s.mux.HandleFunc("/api/portal/groups", s.handlePortalGroups)
	s.mux.HandleFunc("/api/portal/groups/invitations", s.handlePortalGroupInvitations)
	s.mux.HandleFunc("/api/portal/groups/", s.handlePortalGroupItem)
	s.mux.HandleFunc("/api/portal/admin-owner-candidates", s.handleAdminOwnerCandidates)
	s.mux.HandleFunc("/api/portal/projects", s.handlePortalProjects)
	s.mux.HandleFunc("/api/portal/projects/mine", s.handlePortalProjectsMine)
	s.mux.HandleFunc("/api/portal/projects/", s.handlePortalProjectItem)
	s.mux.HandleFunc("/api/admin/users", s.handleAdminUsers)
	s.mux.HandleFunc("/api/admin/users/", s.handleAdminUserItem)
	s.mux.HandleFunc("/api/system/theme", s.handleSystemTheme)
	s.mux.HandleFunc("/api/system/themes/", s.handleSystemThemeAsset)
	s.mux.HandleFunc("/api/system/settings", s.handleSystemSettings)
	s.mux.HandleFunc("/api/system/price-list", s.handlePriceList)
	s.mux.HandleFunc("/api/system/price-list/models", s.handlePriceListModels)
	s.mux.HandleFunc("/api/system/price-list/load", s.handlePriceListLoad)
	s.mux.HandleFunc("/api/system/price-list/upload", s.handlePriceListUpload)
	s.mux.HandleFunc("/api/system/smtp/test", s.handleSystemSMTPTest)
	s.mux.HandleFunc("/api/system/netbird/test", s.handleSystemNetbirdTest)
	s.mux.HandleFunc("/api/system/netbird/network", s.handleSystemNetbirdNetwork)
	s.mux.HandleFunc("/api/system/netbird/groups", s.handleSystemNetbirdGroups)
	s.mux.HandleFunc("/api/system/netbird/peers", s.handleSystemNetbirdPeers)
	s.mux.HandleFunc("/api/system/netbird/gateway-setup-key", s.handleSystemNetbirdGatewaySetupKey)
	s.mux.HandleFunc("/api/system/netbird/enroll-sidecar", s.handleSystemNetbirdEnrollSidecar)
	s.mux.HandleFunc("/api/system/servers/", s.handleSystemServerNetbird)
	s.mux.HandleFunc("/api/system/netbird/status", s.handleSystemNetbirdStatus)
	s.mux.HandleFunc("/api/system/netbird/token-status", s.handleSystemNetbirdTokenStatus)
	s.mux.HandleFunc("/api/system/netbird/rotate-token", s.handleSystemNetbirdRotateToken)
	s.mux.HandleFunc("/api/portal/netbird/enabled", s.handlePortalNetbirdEnabled)
	s.mux.HandleFunc("/api/portal/health-check-interval", s.handlePortalHealthCheckInterval)
	s.mux.HandleFunc("/api/portal/agent-presence-timeout", s.handlePortalAgentPresenceTimeout)
	s.mux.HandleFunc("/api/portal/currency", s.handlePortalCurrency)
	s.mux.HandleFunc("/api/system/logs", s.handleSystemLogs)
	s.mux.HandleFunc("/api/system/logs/events", s.handleSystemLogEvents)
	s.mux.HandleFunc("/api/system/logs/level", s.handleSystemLogLevel)
	s.mux.HandleFunc("/api/system/tracing", s.handleSystemTracing)
	s.mux.HandleFunc("/api/portal/totp", s.handlePortalTOTP)
	s.mux.HandleFunc("/api/portal/totp/", s.handlePortalTOTPItem)
	s.mux.HandleFunc("/api/portal/agent-binaries", s.handlePortalAgentBinaries)
	s.mux.HandleFunc("/api/portal/agent-binaries/", s.handlePortalAgentBinaryDownload)
	s.mux.HandleFunc("/api/portal/connect-binaries", s.handlePortalConnectBinaries)
	s.mux.HandleFunc("/api/portal/connect-binaries/", s.handlePortalConnectBinaryDownload)
	// Token-authenticated gateway-connect download: main mux only, deliberately
	// NOT behind the NetBird agent gate (workstations are not on the mesh).
	s.mux.HandleFunc("/api/connect/v1/download/", s.handleConnectDownload)
	// The ACME challenge route is PUBLIC + unauthenticated (Let's Encrypt
	// validates anonymously) and deliberately NOT gated by netbird_only --
	// public reachability is this feature's precondition, so it must stay
	// reachable regardless of the NetBird-only transport toggle. It lives ONLY
	// on the public mux, never on agentMux.
	s.mux.HandleFunc("/.well-known/acme-challenge/", s.handleACMEChallenge)
	s.mux.HandleFunc("/api/portal/certificates/enabled", s.handlePortalCertificatesEnabled)
	s.mux.HandleFunc("/api/system/certificates", s.handleSystemCertificates)
	s.mux.HandleFunc("/api/system/certificates/renew", s.handleSystemCertificateRenew)
	s.mux.HandleFunc("/api/system/certificates/ca", s.handleSystemCertificateCA)
	s.mux.HandleFunc("/api/system/certificates/ca/rotate", s.handleSystemCertificateCARotate)
	s.mux.HandleFunc("/api/system/certificates/reissue-all", s.handleSystemCertificateReissueAll)
	s.mux.HandleFunc("/api/system/certificates/edge", s.handleSystemEdgeCertificate)
	s.mux.HandleFunc("/api/system/certificates/edge/reissue", s.handleSystemEdgeCertificateReissue)
	s.mux.HandleFunc("/api/system/certificates/edge/bundle", s.handleSystemEdgeCertificateBundle)
	s.mux.HandleFunc("/api/system/certificates/edge/key", s.handleSystemEdgeCertificateKey)
	s.mux.HandleFunc("/api/system/certificates/edge/proxy-config", s.handleSystemEdgeProxyConfig)
	s.mux.HandleFunc("/api/system/certificates/edge/probe", s.handleSystemEdgeCertificateProbe)
	// P3 public-domain export: a {domain} wildcard is a single path segment, so a
	// slash/traversal can never reach the handler (the service applies the
	// managed + kind=public gates).
	s.mux.HandleFunc("/api/system/certificates/public/{domain}/bundle", s.handleSystemPublicCertificateBundle)
	s.mux.HandleFunc("/api/system/certificates/public/{domain}/key", s.handleSystemPublicCertificateKey)
	// Every agent endpoint below is registered on BOTH muxes: bare on s.agentMux
	// (the NetBird listener -- reaching it already means the request came over
	// the mesh, so no gate is needed there) and gated on s.mux (the PUBLIC
	// listener), via gatedAgentRoute. The public-listener gate is runtime: when a
	// NetBird agent listener actually exists AND the relevant setting is ON, it
	// rejects with 403 netbird.only so agents must use the NetBird listener
	// instead. The gate runs BEFORE the handler's own auth, so an unauthenticated
	// probe on the public path is also rejected when isolated. The fail-safe is
	// AgentListenerActive: with no agent listener the public path always serves
	// (a UI toggle can never cut off ALL agent reporting). Every row uses the
	// netbird_only setting/message except the binary download, which is gated on
	// the dedicated netbird_agent_download_only setting (agents fetch their own
	// binary over the mesh) with its own rejection message.
	const agentGateMessage = "agent endpoint is restricted to the NetBird network"
	agentRoutes := []struct {
		path    string
		handler http.HandlerFunc
		gate    func(context.Context) bool
		message string
	}{
		{"/api/agent/v1/telemetry", s.handleAgentTelemetry, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/stream", s.handleAgentStream, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/system-report", s.handleAgentSystemReport, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/download/", s.handleAgentDownload, func(ctx context.Context) bool { return s.Portal.NetbirdAgentDownloadOnly(ctx) }, "agent download is restricted to the NetBird network"},
		{"/api/agent/v1/certificate", s.handleAgentCertificate, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/ca", s.handleAgentCA, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/proxy-routes", s.handleAgentProxyRoutes, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/features", s.handleAgentFeatures, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/runtime-config", s.handleAgentRuntimeConfig, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/runtime-report", s.handleAgentRuntimeReport, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/transfers", s.handleAgentTransfers, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/transfer-report", s.handleAgentTransferReport, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		{"/api/agent/v1/workload-config", s.handleAgentWorkloadConfig, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
		// Authenticated by the area bearer alone (handleAreaRelay), not by a
		// ServerAgent token.
		{areaRelayRoot, s.handleAreaRelay, func(ctx context.Context) bool { return s.Portal.NetbirdOnly(ctx) }, agentGateMessage},
	}
	for _, rt := range agentRoutes {
		s.mux.HandleFunc(rt.path, s.gatedAgentRoute(rt.handler, rt.gate, rt.message))
		s.agentMux.HandleFunc(rt.path, rt.handler)
	}
	s.mux.HandleFunc(healthzPath, s.handleHealthz)
	s.mux.HandleFunc("/", s.handleNotFound)

	// /healthz also needs to answer directly on the agent mux (the SECOND,
	// NetBird, listener) so an orchestrator can health-check that listener too.
	s.agentMux.HandleFunc(healthzPath, s.handleHealthz)
}

// gatedAgentRoute wraps an agent handler for registration on the PUBLIC mux:
// it applies the shared AgentListenerActive/Portal-nil-check guard and, only
// once that passes, consults gate to decide whether the request must be
// rejected with the netbird.only 403 (message) instead of reaching h. gate is
// evaluated per request (not captured at registration time) so it always
// reads the live s.Portal, matching the closures this replaces.
func (s *Server) gatedAgentRoute(h http.HandlerFunc, gate func(context.Context) bool, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.AgentListenerActive() && s.Portal != nil && gate(r.Context()) {
			writeJSON(w, http.StatusForbidden, apierror.Response("netbird.only", message, ""))
			return
		}
		h(w, r)
	}
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (auth.Token, bool) {
	return s.authenticateCredential(w, r, r.Header.Get("Authorization"))
}

// authenticateCredential resolves credential, an Authorization header value, to
// its token through the one token-resolution path (Tokens.LookupBearer), or
// answers 401 auth.invalid_token. A run token (opagt_...) resolves to its
// parent token through resolveRunBearer, which also holds the path gate and
// the address binding; every refusal there is the same 401 as an unknown bearer.
func (s *Server) authenticateCredential(w http.ResponseWriter, r *http.Request, credential string) (auth.Token, bool) {
	if s.Tokens == nil {
		writeJSON(w, http.StatusUnauthorized, apierror.Response("auth.invalid_token", "invalid bearer token", ""))
		return auth.Token{}, false
	}
	if token, handled, err := s.resolveRunBearer(r.Context(), r, credential); handled {
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, apierror.Response("auth.invalid_token", "invalid bearer token", ""))
			return auth.Token{}, false
		}
		return token, true
	}
	token, ok := s.Tokens.LookupBearer(credential)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, apierror.Response("auth.invalid_token", "invalid bearer token", ""))
		return auth.Token{}, false
	}
	return token, true
}

// anthropicCredential is the Authorization value the Anthropic-protocol routes
// (/v1/messages, /v1/messages/count_tokens, their /anthropic/ twins and
// /anthropic/v1/models) authenticate. VS Code's Copilot Chat BYOK sends a
// Messages-wire model's key as x-api-key and never as Authorization, so these
// routes, and only these, also accept the gateway token there:
//
//   - a request with an Authorization header (whatever its value, empty
//     included) is authenticated by that header alone, exactly as every other
//     route: x-api-key is then ignored, so a refused Authorization is never
//     rescued by it. A present-but-empty Authorization counts as present and
//     so fails closed; this differs on purpose from realtimeAuthRequest, which
//     treats an empty Authorization (Get == "") as absent;
//   - otherwise a non-blank x-api-key is the token secret and is presented as a
//     bearer, so it takes the same lookup (hash, active, expiry, service) and the
//     same scopes as one. A "Bearer " prefix inside x-api-key is not special-cased:
//     it becomes part of the secret and misses;
//   - otherwise the answer is "", which no store resolves.
//
// The inbound x-api-key is read for authentication only: no upstream request is
// built from the inbound header set (the upstream credential is the target's own,
// applied by provider.applyUpstreamAuth), and a capture redacts x-api-key.
func anthropicCredential(h http.Header) string {
	if _, present := h["Authorization"]; present {
		return h.Get("Authorization")
	}
	key := strings.TrimSpace(h.Get("X-Api-Key"))
	if key == "" {
		return ""
	}
	return "Bearer " + key
}

// requireAnthropicAnyScope is requireAnyScope for the Anthropic-protocol routes:
// the principal is resolved from anthropicCredential (bearer, or x-api-key when
// the request has no Authorization header) and must carry at least one of scopes.
func (s *Server) requireAnthropicAnyScope(w http.ResponseWriter, r *http.Request, scopes ...string) (auth.Token, bool) {
	token, ok := s.authenticateCredential(w, r, anthropicCredential(r.Header))
	if !ok {
		return auth.Token{}, false
	}
	return requireTokenAnyScope(w, token, scopes)
}

func (s *Server) requireScope(w http.ResponseWriter, r *http.Request, scope string) (auth.Token, bool) {
	token, ok := s.authenticate(w, r)
	if !ok {
		return auth.Token{}, false
	}
	if !token.HasScope(scope) {
		writeJSON(w, http.StatusForbidden, apierror.Response("auth.insufficient_scope", "insufficient token scope", ""))
		return auth.Token{}, false
	}
	return token, true
}

// requireAnyScope resolves a bearer-only principal (see authenticate) and
// requires it to carry AT LEAST ONE of the given scopes. Used by /v1/responses
// and /v1/messages (service accounts, Phase 1 §5.2), which must accept EITHER a
// normal gateway:use token OR a service token's sole llm:invoke scope.
func (s *Server) requireAnyScope(w http.ResponseWriter, r *http.Request, scopes ...string) (auth.Token, bool) {
	token, ok := s.authenticate(w, r)
	if !ok {
		return auth.Token{}, false
	}
	return requireTokenAnyScope(w, token, scopes)
}

// requireTokenAnyScope passes an authenticated token on when it carries at least
// one of scopes, and otherwise answers 403 auth.insufficient_scope.
func requireTokenAnyScope(w http.ResponseWriter, token auth.Token, scopes []string) (auth.Token, bool) {
	if !hasAnyScope(token, scopes) {
		writeJSON(w, http.StatusForbidden, apierror.Response("auth.insufficient_scope", "insufficient token scope", ""))
		return auth.Token{}, false
	}
	return token, true
}

func (s *Server) handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	// Model discovery is reachable to a service token too (scope llm:invoke) —
	// per spec §13 the allowlist restricts invocation, not discovery, and the
	// list below is intentionally UNFILTERED by the service's allowlist (v1) —
	// it IS filtered by resource-group provisioning visibility (Phase 2 T4).
	token, ok := s.requireAnyScope(w, r, scopeGatewayUse, scopeLLMInvoke)
	if !ok {
		return
	}
	// The rows are the portal's Models() narrowed to the openai flavor, which
	// openAIModelDTOs documents as exactly the names ModelsForFlavor lists (a
	// test pins it); unlike that ids-only list they carry each model's context
	// window.
	resp := s.Portal.Models(r.Context(), token)
	// ?flavors=all widens the row set to every chat-capable row (openai or
	// anthropic flavor, generated Claude aliases left out) for the Copilot
	// clients, followed by the vendor completion rows (kind completion, only
	// POST /v1/completions serves them), which the VS Code extension reads;
	// any other value, or none, keeps the openai-flavor rows.
	var models []portal.ModelDTO
	if r.URL.Query().Get("flavors") == "all" {
		models = append(allChatFlavorDTOs(resp.Data), resp.Completions...)
	} else {
		models = openAIModelDTOs(resp.Data)
	}
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		data = append(data, openAIModelItem(m))
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// openAIModelItem is one /v1/models entry.
func openAIModelItem(m portal.ModelDTO) map[string]any {
	// capabilities is the object /api/v1/models carries plus reasoning (whether
	// the row has reasoning levels, exactly when addReasoningMetadata adds the
	// reasoning key); it is always present (unlike context_length, which is
	// omitted when the window is unknown).
	caps := modelCapabilities(m)
	caps["reasoning"] = m.Reasoning != nil && len(m.Reasoning.Levels) > 0
	// fim is /v1/models only (modelCapabilities is shared with the LM Studio
	// listing, which must not carry it) and always present.
	caps["fim"] = m.FIM
	apis := modelAPIs(m)
	item := map[string]any{
		"id":           m.ID,
		"object":       "model",
		"owned_by":     "op-ai-gateway",
		"capabilities": caps,
		"api":          apis,
		"kind":         modelKind(m),
	}
	// native_api is the wire the gateway forwards the model on untranslated.
	// Clients send on it, so it is emitted only when it is an endpoint the
	// gateway accepts for this name (it is in api); otherwise it is left out and
	// clients prefer chat_completions when api offers it (the gateway then
	// translates), else they use the first api entry. Every such row carries it
	// whatever its kind, which is why kind exists.
	if m.NativeAPI != "" && slices.Contains(apis, m.NativeAPI) {
		item["native_api"] = m.NativeAPI
	}
	// context_length is the usable window in tokens, the standard location
	// clients read a model's context from (no released opencode is known to
	// read it yet, per issue #171's reading); it is left out, not zero, when no
	// mapping of the model knows it.
	if m.ContextSize > 0 {
		item["context_length"] = m.ContextSize
	}
	addReasoningMetadata(item, m)
	addClaudeAliasMetadata(item, m)
	return item
}

// modelAPIs lists the wires a row can be called on: messages (anthropic
// flavor), chat_completions (openai flavor) and responses (openai flavor, only
// when it is the native wire), in that order with the native wire moved
// first. A native wire the flavors do not offer is not listed.
func modelAPIs(m portal.ModelDTO) []string {
	out := make([]string, 0, 3)
	if slices.Contains(m.Flavors, routing.APIFlavorAnthropic) {
		out = append(out, portal.WireMessages)
	}
	if slices.Contains(m.Flavors, routing.APIFlavorOpenAI) {
		out = append(out, portal.WireChatCompletions)
	}
	if m.NativeAPI == portal.WireResponses && slices.Contains(m.Flavors, routing.APIFlavorOpenAI) {
		out = append(out, portal.WireResponses)
	}
	if i := slices.Index(out, m.NativeAPI); i > 0 {
		out = slices.Insert(slices.Delete(out, i, i+1), 0, m.NativeAPI)
	}
	// completions is appended last, after the native-wire reorder, so the first
	// entry stays the native wire; only fim rows carry it.
	if m.FIM {
		out = append(out, portal.NativeAPICompletions)
	}
	return out
}

// modelKind names what a row is for: completion for a vendor completion row
// (ModelDTO.CompletionOnly), else the first matching specialised capability,
// else chat.
func modelKind(m portal.ModelDTO) string {
	switch {
	case m.CompletionOnly:
		return "completion"
	case m.Embedding:
		return "embedding"
	case m.Rerank:
		return "rerank"
	case m.Transcription:
		return "transcription"
	case m.Speech:
		return "speech"
	case m.Image:
		return "image"
	case m.Decision:
		return "decision"
	}
	return "chat"
}

// allChatFlavorDTOs keeps, in order, the rows with the openai or anthropic
// flavor, dropping generated Claude alias rows (OriginalModelID set): the
// Copilot clients list real models only.
func allChatFlavorDTOs(models []portal.ModelDTO) []portal.ModelDTO {
	return filterModelDTOs(models, func(m portal.ModelDTO) bool {
		return m.OriginalModelID == "" &&
			(slices.Contains(m.Flavors, routing.APIFlavorOpenAI) || slices.Contains(m.Flavors, routing.APIFlavorAnthropic))
	})
}

// modelCapabilities is the capability object both /v1/models and the LM Studio
// v2 /api/v1/models carry per model, built by one function so the two listings
// share it; /v1/models adds a reasoning flag on top (openAIModelItem). vision
// (accepts image input), image (generates images) and image_edit (edits
// images) are the fail-closed AND-folds the portal row already carries.
// trained_for_tool_use is a CONSTANT true: the gateway tracks no per-model
// tool-support verdict (see #219), so every chat model it lists is advertised
// tool-capable. vision and trained_for_tool_use are the two keys the LM Studio
// v2 shape / opencode read (per issue #171's reading of opencode's source);
// image and image_edit are gateway extensions beyond those two keys.
func modelCapabilities(m portal.ModelDTO) map[string]any {
	return map[string]any{
		"vision":               m.Vision,
		"image":                m.Image,
		"image_edit":           m.ImageEdit,
		"trained_for_tool_use": true,
	}
}

// addClaudeAliasMetadata adds the two keys that mark a GENERATED Claude alias
// row (issue #225) to one listing item: original_model_id, the real gateway
// model/group id the alias resolves to, and display_name, the honest label
// (the target's own label, never a Claude model name). They are top-level
// siblings of capabilities -- not nested and not under a vendor namespace -- and
// every listing that serves the alias row uses this one function so the three
// stay in lockstep. A row without OriginalModelID gets nothing: only generated
// alias rows carry it (a manual override alias may intentionally hide its
// target, so it never says what it points to), and a row that is not an alias
// keeps whatever display_name its listing already gives it.
func addClaudeAliasMetadata(item map[string]any, m portal.ModelDTO) {
	if m.OriginalModelID == "" {
		return
	}
	item["original_model_id"] = m.OriginalModelID
	item["display_name"] = m.DisplayName
}

// lmStudioV1ModelsFromDTOs maps portal model rows into the item shape of LM
// Studio's native v2 GET /api/v1/models listing, which is where an LM Studio
// client (a current opencode, per issue #171's reading of its source) learns
// each model's context window. Chat still flows over the OpenAI-compatible
// /v1/chat/completions path; only the metadata is emulated. It maps every row
// it is given; handleLMStudioV1Models passes only the rows openAIModelDTOs
// keeps.
//
// max_context_length is ALWAYS present, even at 0 (an unknown window): LM
// Studio's v2 contract requires it and a client keeps its own default for 0.
// That is deliberately unlike /v1/models, which omits context_length when the
// window is unknown -- the two endpoints have different contracts, so do not
// harmonise them. loaded_instances holds one instance when the model is loaded
// and is an empty slice, never nil, when it is not, and the result itself is
// non-nil even for no rows, so both encode as [] rather than null. capabilities
// is the shared modelCapabilities object (vision/image/image_edit +
// trained_for_tool_use); opencode reads vision and trained_for_tool_use and
// ignores the image/image_edit extensions. A generated Claude alias row also
// carries original_model_id (addClaudeAliasMetadata); no other row does.
func lmStudioV1ModelsFromDTOs(models []portal.ModelDTO) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		loaded := make([]map[string]any, 0, 1)
		if m.Loaded {
			loaded = append(loaded, map[string]any{"config": map[string]any{"context_length": m.ContextSize}})
		}
		item := map[string]any{
			"type":               "llm",
			"key":                m.ID,
			"display_name":       m.DisplayName,
			"max_context_length": m.ContextSize,
			"loaded_instances":   loaded,
			"capabilities":       modelCapabilities(m),
		}
		addReasoningMetadata(item, m)
		addClaudeAliasMetadata(item, m)
		out = append(out, item)
	}
	return out
}

// addReasoningMetadata adds the model's aggregated reasoning levels to a
// listing item as reasoning: {levels, default}. A model without levels gets no
// key at all.
func addReasoningMetadata(item map[string]any, m portal.ModelDTO) {
	if m.Reasoning == nil || len(m.Reasoning.Levels) == 0 {
		return
	}
	item["reasoning"] = m.Reasoning
}

// openAIModelDTOs keeps the portal model rows whose flavors carry openai: the
// names /v1/chat/completions serves. /v1/models and the LM Studio-shaped
// /api/v1/models both list from these rows, and their clients chat over that
// endpoint, so a row without openai -- an anthropic-only or images-only model,
// a model offered under no API at all, or a group or offered alias of only
// such models -- would be offered as a chat model that every chat request to it
// fails. Models() applies the same views, group overlay, suppression and
// override aliases as ModelsForFlavor, so the rows kept are exactly the names
// /v1/models lists.
func openAIModelDTOs(models []portal.ModelDTO) []portal.ModelDTO {
	return portal.OpenAIFlavorModels(models)
}

// anthropicModelDTOs is openAIModelDTOs for the Anthropic Messages flavor: the
// portal model rows whose flavors carry anthropic, which are exactly the names
// ModelsForFlavor(anthropic) lists (a test pins it). /anthropic/v1/models lists
// from these rows rather than from that ids-only list so a generated Claude
// alias row keeps the metadata (original_model_id, the honest label) its
// ModelDTO carries.
func anthropicModelDTOs(models []portal.ModelDTO) []portal.ModelDTO {
	return modelDTOsOnFlavor(models, routing.APIFlavorAnthropic)
}

// modelDTOsOnFlavor keeps, in order, the rows whose flavors carry flavor. The
// result is non-nil even when no row qualifies.
func modelDTOsOnFlavor(models []portal.ModelDTO, flavor string) []portal.ModelDTO {
	return filterModelDTOs(models, func(m portal.ModelDTO) bool { return slices.Contains(m.Flavors, flavor) })
}

// filterModelDTOs keeps, in order, the rows keep accepts; the result is non-nil.
func filterModelDTOs(models []portal.ModelDTO, keep func(portal.ModelDTO) bool) []portal.ModelDTO {
	return portal.FilterModels(models, keep)
}

// handleLMStudioV1Models serves LM Studio's native v2 model listing
// (GET /api/v1/models, also under /openai/api/v1/models), the endpoint an LM
// Studio client (a current opencode, per issue #171) reads each model's context
// window from. Like /v1/models it is bearer-only and reachable to a service
// token (llm:invoke) as well as a normal gateway:use token: discovery is not
// invocation. It lists exactly the names /v1/models lists.
func (s *Server) handleLMStudioV1Models(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	token, ok := s.requireAnyScope(w, r, scopeGatewayUse, scopeLLMInvoke)
	if !ok {
		return
	}
	models := openAIModelDTOs(s.Portal.Models(r.Context(), token).Data)
	writeJSON(w, http.StatusOK, map[string]any{"models": lmStudioV1ModelsFromDTOs(models)})
}

func (s *Server) handleAnthropicModels(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	token, ok := s.requireAnthropicAnyScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	// The rows are the portal's Models() narrowed to the anthropic flavor, which
	// anthropicModelDTOs documents as exactly the names ModelsForFlavor lists;
	// unlike that ids-only list they carry the metadata of a generated Claude
	// alias row. A row's display_name stays its id, except for an alias row,
	// whose id is an opaque hash: addClaudeAliasMetadata gives it the honest
	// label and the original_model_id.
	models := anthropicModelDTOs(s.Portal.Models(r.Context(), token).Data)
	// created_at is a fixed placeholder: model mappings carry no per-model
	// creation time, and the Anthropic models contract only requires the field.
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		item := map[string]any{"id": m.ID, "type": "model", "display_name": m.ID, "created_at": "2026-07-09T00:00:00Z"}
		addClaudeAliasMetadata(item, m)
		data = append(data, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (s *Server) handlePortalMe(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	user, err := s.Portal.CurrentUser(r.Context(), token)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, apierror.Response("portal.user_not_found", msgUserNotFound, ""))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apierror.Response("portal.user_lookup_failed", "user lookup failed", ""))
		return
	}
	// System-Admin step-up: portal.CurrentUser cannot see the session, so
	// overlay the elevation state here exactly like handleAuthSession, or a
	// loadPortalData refetch would revert the client's elevated view.
	user.SystemAdminModeRequirePassword = s.Portal.SystemAdminModeRequirePassword(r.Context())
	if cookie, cerr := r.Cookie(sessionCookieName); s.Account != nil && cerr == nil && strings.TrimSpace(cookie.Value) != "" {
		if _, session, serr := s.Account.ResolveSessionDetail(r.Context(), cookie.Value); serr == nil && sessionElevated(session) {
			user.SystemAdminMode = true
			user.SystemAdminModeExpiresAt = session.ElevatedUntil.UTC().Format(time.RFC3339)
		}
	}
	writeJSON(w, http.StatusOK, user)
}

// handlePortalHealthCheckInterval reports the effective system-wide app-health
// probe cadence to any portal user (gateway:use scope, GET-only) so the
// application form can display the live "Standard" interval without the
// system-scoped settings endpoint. Returns only the non-secret integer.
func (s *Server) handlePortalHealthCheckInterval(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"health_check_interval_seconds": s.Portal.HealthCheckIntervalSeconds(r.Context()),
	})
}

// handlePortalAgentPresenceTimeout reports the effective system-wide
// agent-presence-timeout default to any portal user (gateway:use scope,
// GET-only) so the per-server "Default" field can display the live value
// without the system-scoped settings endpoint. Returns only the non-secret
// integer. Mirrors handlePortalHealthCheckInterval.
func (s *Server) handlePortalAgentPresenceTimeout(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"seconds": s.Portal.ActiveAgentPresenceTimeoutSeconds(r.Context()),
	})
}

// handlePortalCurrency reports the system-wide EUR->USD conversion factor
// (usd_per_eur; 0 = unset) so any portal user's client can derive a USD
// display value from an internally-stored EUR cost.
func (s *Server) handlePortalCurrency(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"usd_per_eur": s.Portal.CurrencyUsdPerEur(r.Context())})
}

func (s *Server) handlePortalDashboard(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.Portal.Dashboard(r.Context(), token))
}

// handlePortalAdminUserLimits backs GET/PUT /api/portal/admin/users/{id}/limits
// (design spec §7.2): a user's rate/quota/budget limits, admin-only. The gate
// is here, at the HTTP layer (requireWebScope(..., "admin")) — there is
// deliberately NO self-service path: this is the ONLY route that reaches
// portal.Service.UserLimits/SetUserLimits, and it always requires the admin
// scope regardless of whose {id} is addressed, so a normal user can never
// view or change even their OWN limits through this endpoint. A non-`system`
// caller is additionally scoped to ManageableUserIDs (Task 3 fix-round 1,
// per-Admin-Group co-manager permissions, spec 2026-08-10) -- mirrors the
// identical gate in handleAdminUserItem (admin_users.go): checked ONCE,
// before the method switch, so both GET and PUT 404-no-leak identically on a
// target outside the caller's manageable set. A `system`-scope caller (who
// manages everyone) skips this entirely.
func (s *Server) handlePortalAdminUserLimits(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, "admin")
	if !ok {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/portal/admin/users/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "limits" {
		writeJSON(w, http.StatusNotFound, apierror.Response("admin.user_not_found", msgUserNotFound, ""))
		return
	}
	userID := parts[0]
	if !token.HasScope("system") {
		manageable, err := s.Portal.ManageableUserIDs(r.Context(), token)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apierror.Response("admin.user_list_failed", "user list failed", ""))
			return
		}
		if !manageable[userID] {
			writeJSON(w, http.StatusNotFound, apierror.Response("admin.user_not_found", msgUserNotFound, ""))
			return
		}
	}
	switch r.Method {
	case http.MethodGet:
		dto, err := s.Portal.UserLimits(r.Context(), userID)
		if err != nil {
			writePortalLimitError(w, err, "limit.user_limits_failed")
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodPut:
		raw, ok := readRawJSON(w, r)
		if !ok {
			return
		}
		var req portal.LimitConfigDTO
		if err := json.Unmarshal(raw, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
			return
		}
		dto, err := s.Portal.SetUserLimits(r.Context(), token, userID, req)
		if err != nil {
			writePortalLimitError(w, err, "limit.set_user_limits_failed")
			return
		}
		writeJSON(w, http.StatusOK, dto)
	default:
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodPut)
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// writePortalLimitError maps portal.Service's rate/quota/budget limit
// sentinels (design spec §7) to their HTTP status: ErrLimitValidation -> 400,
// ErrLimitUserNotFound -> 404, else the generic 500 defaultCode. Used by
// handlePortalAdminUserLimits (§7.2's user-limits route); §7.1's Service
// limits ride the existing writePortalServiceError, which already maps
// ErrLimitValidation.
// portalLimitErrRows is writePortalLimitError's one mapper-specific row;
// portal.ErrLimitValidation maps identically in writePortalServiceError and
// lives in sharedErrorMap instead.
var portalLimitErrRows = []errRow{
	{err: portal.ErrLimitUserNotFound, status: http.StatusNotFound, code: "limit.user_not_found", msg: msgUserNotFound},
}

func writePortalLimitError(w http.ResponseWriter, err error, defaultCode string) {
	writeMappedError(w, err, portalLimitErrRows, http.StatusInternalServerError, defaultCode, "limit request failed")
}

func pathID(path string, prefix string) string {
	id := strings.Trim(strings.TrimPrefix(path, prefix), "/")
	if strings.Contains(id, "/") {
		return ""
	}
	return id
}

// usageErrorReader is the optional soft interface a usage.Store may satisfy to
// expose its last recorded DB error (currently only *store.SQLiteStore, via
// the lastUsageError side-channel setLastUsageError maintains). Checked via a
// type assertion rather than added to usage.Store itself, so this stays purely
// additive: no usage.Store implementer (including test doubles) is required to
// grow this method.
type usageErrorReader interface {
	LastUsageError() error
}

// handleHealthz always reports HTTP 200 with "ok": true — the Docker
// HEALTHCHECK (runHealthcheck) and orchestrator probes key off the STATUS
// CODE only, so a usage-store hiccup (a failed insert/query is not the
// gateway being down) must never flip this to a non-200/non-ok response and
// trigger a restart. When the usage store exposes a LastUsageError (see
// usageErrorReader), a non-nil value is surfaced as ADDITIONAL fields so an
// operator polling /healthz (or a script/monitor parsing the body) can see a
// degraded usage store — a failed usage_events insert or a failed Query/
// Stats/TimeSeries read otherwise has no operator-visible signal at all (see
// setLastUsageError in internal/store/sqlite_usage.go for the underlying
// error log).
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	resp := map[string]any{"ok": true}
	if reader, ok := s.Usage.(usageErrorReader); ok {
		if err := reader.LastUsageError(); err != nil {
			resp["usage_store_degraded"] = true
			resp["usage_store_error"] = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, apierror.Response("request.not_found", "not found", ""))
}

// upstreamAuthCtx decorates ctx with the per-request upstream credential + any
// static extra headers so the provider layer attaches them to the upstream call.
// Two shapes:
//
//   - A SUBSCRIPTION target (target.Subscription) carries no APIToken; its OAuth
//     bearer is resolved — and refreshed when stale — at dispatch from the named
//     account's sealed tokens (subscriptionAuthCtx). The trigger is the explicit
//     Subscription flag, NOT target.VendorAccountID: every vendor target now
//     carries an account id (for usage attribution), but only a subscription
//     target resolves an OAuth bearer. An API-KEY vendor target carries both a
//     VendorAccountID and a sealed APIToken and takes the credential path below,
//     exactly as it did before the id was added.
//   - Every other target carries its credential sealed in target.APIToken
//     (enc:/plain:), decrypted here, plus any target.ExtraHeaders.
//
// Fail-open throughout: an empty/undecryptable token logs at Debug and proceeds
// without a credential (the upstream 401s on a real misconfiguration; we never
// crash or refuse the request over it). The CLIENT bearer token is never
// involved — this is a separate gateway-held credential.
func (s *Server) upstreamAuthCtx(ctx context.Context, target routing.Target) context.Context {
	if target.Subscription {
		return s.subscriptionAuthCtx(ctx, target)
	}
	token := ""
	if target.APIToken != "" {
		opened, err := capture.OpenSecret(s.Cipher, target.APIToken)
		if err != nil {
			slog.Debug("upstream api token decrypt failed; proceeding without auth", "route", target.RouteID, "err", err)
		} else {
			token = opened
		}
	}
	// WithUpstreamAuthHeaders returns ctx unchanged when there is nothing to
	// attach (empty token AND no extra headers), preserving the no-op for an
	// unauthenticated app.
	return provider.WithUpstreamAuthHeaders(ctx, target.APITokenHeader, token, target.ExtraHeaders)
}

// upstreamAuthCtxWithHeaders is upstreamAuthCtx plus per-request upstream header
// overrides (header name -> value), layered over the target's static ExtraHeaders
// with the override winning. It is how a header that depends on the INBOUND request
// (the client's anthropic-beta on an Anthropic passthrough) reaches the upstream
// call, for both credential shapes: it decorates a local COPY of the target
// (target is passed by value) with a merged COPY of its ExtraHeaders and hands that
// to upstreamAuthCtx, so the api-key path (WithUpstreamAuthHeaders) and the
// subscription path (subscriptionAuthCtx: bearer, account-id) are both used
// unchanged and see the overrides as part of the target's static headers. The
// resolved Target -- and its ExtraHeaders map -- is shared across requests and is
// never written to. An empty overrides map is exactly upstreamAuthCtx.
func (s *Server) upstreamAuthCtxWithHeaders(ctx context.Context, target routing.Target, overrides map[string]string) context.Context {
	if len(overrides) > 0 {
		target.ExtraHeaders = overlayHeaders(target.ExtraHeaders, overrides)
	}
	return s.upstreamAuthCtx(ctx, target)
}

// overlayHeaders returns a fresh map holding base's entries with overrides applied
// on top. A base entry whose name matches an override's ignoring case is replaced
// rather than kept beside it: applyUpstreamAuth Sets every entry in map order, so
// two spellings of one header would race and the upstream would see whichever came
// last. base is never written to.
func overlayHeaders(base, overrides map[string]string) map[string]string {
	out := copyStringMap(base)
	for name, value := range overrides {
		for k := range out {
			if strings.EqualFold(k, name) {
				delete(out, k)
			}
		}
		out[name] = value
	}
	return out
}

// vendorTokenRefreshBuffer is how far ahead of a subscription access token's
// expiry the dispatch path refreshes it, so an in-flight request does not race
// the moment of expiry.
const vendorTokenRefreshBuffer = 2 * time.Minute

// subscriptionAuthCtx resolves (and refreshes when stale) the OAuth bearer for a
// subscription target's vendor account and threads it — plus the target's static
// extra headers (Anthropic: anthropic-version/anthropic-beta; OpenAI: OpenAI-Beta/
// originator) — onto ctx. For an OpenAI subscription target (target.Vendor
// VendorOpenAI) it ALSO attaches the per-account chatgpt-account-id header the
// ChatGPT backend needs, resolved from the sealed tokens alongside the bearer.
// Fail-open: on any failure the request proceeds WITHOUT a bearer (the upstream
// 401/403s) rather than crashing; a refresh REJECTION additionally flips the
// account to needs_reconnect. The static headers are attached even when no bearer
// is available, so the upstream's error is about auth, not a missing API version;
// they carry no secret. A GitHub Copilot target is the exception: it has no host
// of its own and fails CLOSED (copilotAuthCtx).
func (s *Server) subscriptionAuthCtx(ctx context.Context, target routing.Target) context.Context {
	if target.Vendor == routing.VendorGitHubCopilot {
		return s.copilotAuthCtx(ctx, target)
	}
	access, accountID, _, ok := s.resolveSubscriptionBearer(ctx, target.VendorAccountID)
	if !ok {
		return provider.WithUpstreamAuthHeaders(ctx, "", "", target.ExtraHeaders)
	}
	extra := target.ExtraHeaders
	if target.Vendor == routing.VendorOpenAI {
		// COPY the shared target map before adding the per-account header — the
		// resolved Target (and its ExtraHeaders) is shared across requests and must
		// never be mutated. An empty account id is fail-open: the request goes
		// upstream without the header and the ChatGPT backend answers 401/403.
		extra = copyStringMap(target.ExtraHeaders)
		if accountID != "" {
			extra["chatgpt-account-id"] = accountID
		} else {
			slog.Debug("openai subscription target has no account id; proceeding without the chatgpt-account-id header", "account", target.VendorAccountID)
		}
	}
	return provider.WithUpstreamAuthHeaders(ctx, "", access, extra)
}

// copilotAuthCtx threads a GitHub Copilot target's credential onto ctx: the
// account's Copilot bearer together with the account's validated API host as the
// endpoint override (the target has no endpoint of its own; the provider
// Multiplexer dispatches it to that host only), and the Copilot headers -- the
// static set at the operator's editor/plugin versions (copilotHeaders, which win
// over the routing defaults the target carries), an X-Request-Id and the
// X-Initiator the handler put on ctx (withCopilotInitiator). The X-Request-Id is
// minted once per dispatch context, i.e. per attempt: every re-selection and
// failover builds a new context and so a new id. It would repeat only if a
// provider client retried inside one call on the same ctx, which no client does
// for a vendor target today (the OpenAI-compatible client's one retry is for
// live-progress upstreams only). The Copilot headers
// are laid over the target's ExtraHeaders, so a client-supplied entry there (the
// forwarded anthropic-beta) never replaces one of them, and the bearer is set
// after every extra header, so nothing replaces it either.
//
// A completions target (routing.Target.CopilotCompletions, ghost text) is sent
// to the account's validated PROXY host instead of its API host, with
// Openai-Intent copilot-ghost laid over the static set's chat intent, and
// without X-Initiator: who started a turn is a chat (premium-request) notion
// that a ghost-text call does not have. A token
// set without a proxy host is re-exchanged once for it
// (resolveSubscriptionCredential). REVERSE-ENGINEERED / VERIFY-LIVE.
//
// Fail CLOSED: when no bearer and host can be resolved (the account needs
// reconnecting, the re-exchange failed, the stored host is not a Copilot host,
// or -- for a completions target -- no valid proxy host is known) ctx gets a
// fresh value with neither -- replacing any credential or host it held -- and
// the Multiplexer refuses the target with
// provider.ErrUpstreamCredentialUnavailable before anything is dialed.
func (s *Server) copilotAuthCtx(ctx context.Context, target routing.Target) context.Context {
	headers := overlayHeaders(target.ExtraHeaders, s.copilotHeaders(ctx).Static())
	if target.CopilotCompletions {
		headers = overlayHeaders(headers, map[string]string{"Openai-Intent": vendorauth.CopilotGhostIntent})
	}
	cred, ok := s.resolveSubscriptionCredential(ctx, target.VendorAccountID, target.CopilotCompletions)
	host := cred.apiHost
	if target.CopilotCompletions {
		host = cred.proxyHost
	}
	if !ok || host == "" {
		return provider.WithUpstreamAuthEndpoint(provider.WithUpstreamAuthHeaders(ctx, "", "", headers), "")
	}
	perRequest := map[string]string{"X-Request-Id": newCopilotRequestID()}
	if !target.CopilotCompletions {
		perRequest["X-Initiator"] = copilotInitiatorFromContext(ctx)
	}
	headers = overlayHeaders(headers, perRequest)
	return provider.WithUpstreamAuthEndpoint(provider.WithUpstreamAuthHeaders(ctx, "", cred.bearer, headers), host)
}

// copyStringMap returns a shallow copy of m (nil → a fresh empty map, so the
// caller can always write into the result). Used to add a per-request header to a
// shared Target.ExtraHeaders without mutating the shared map.
func copyStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// subscriptionCredential is what resolveSubscriptionCredential serves: the
// usable access token, the account id (the chatgpt-account-id an OpenAI target
// sends) and, for a GitHub Copilot account only, the validated API host and the
// validated completions proxy host ("" when none is known; only a completions
// dispatch asks for it).
type subscriptionCredential struct {
	bearer, accountID, apiHost, proxyHost string
}

// resolveSubscriptionBearer is resolveSubscriptionCredential for every caller
// that needs no Copilot proxy host: the bearer, the account id and the Copilot
// API host.
func (s *Server) resolveSubscriptionBearer(ctx context.Context, accountID string) (bearer, accountIDHeader, apiHost string, ok bool) {
	cred, ok := s.resolveSubscriptionCredential(ctx, accountID, false)
	return cred.bearer, cred.accountID, cred.apiHost, ok
}

// resolveSubscriptionCredential loads accountID's sealed OAuth tokens, refreshes them
// under the PER-ACCOUNT lock when they are near expiry, persists the resealed
// blob through the narrow writer when they changed, and returns the usable access
// token plus the account id (the chatgpt-account-id an OpenAI target sends) and,
// for a GitHub Copilot account only, the validated API host to send to and the
// validated proxy host (empty for every other vendor). ok is
// false (and no bearer is served) on every failure; a refresh rejection also marks
// the account needs_reconnect. The refresh is VENDOR-AWARE — the Anthropic token
// goes only to the Anthropic token endpoint and the OpenAI token only to the
// OpenAI one. The whole sequence runs under lockVendorAccount(accountID) so
// concurrent dispatches for one account single-flight the refresh instead of each
// burning the refresh token. Genuine failures (a failed or rejected refresh, a
// failed reseal or persist, a failed needs_reconnect flip) log at Warn -- the
// default log level is info, and a subscription account that stops serving must
// leave a trace -- naming only the account id and a token-free error; the other
// no-bearer cases (account lookup, token open, unknown vendor) stay at Debug.
//
// needProxy (a Copilot completions dispatch) also requires a valid proxy host:
// a set without one is re-exchanged once even when its bearer is fresh (a set
// stored before the proxy host was kept), and when the exchange still names
// none, ok is false -- for this caller only; the set is stored and serves chat.
// That outcome starts the proxy backoff (copilotProxyBackoffKey), so the next
// completions dispatch within copilotProxyBackoff does not exchange again.
func (s *Server) resolveSubscriptionCredential(ctx context.Context, accountID string, needProxy bool) (subscriptionCredential, bool) {
	if s.Routes == nil {
		return subscriptionCredential{}, false
	}
	unlock := s.lockVendorAccount(accountID)
	defer unlock()

	acc, err := s.Routes.VendorAccountByID(ctx, accountID)
	if err != nil {
		slog.Debug("subscription account lookup failed; proceeding without bearer", "account", accountID, "err", err)
		return subscriptionCredential{}, false
	}
	ts, err := vendorauth.OpenTokenSet(s.Cipher, acc.OAuthTokens)
	if err != nil {
		// A redacted log only — never the sealed blob or any token field.
		slog.Debug("subscription token open failed; proceeding without bearer", "account", accountID)
		return subscriptionCredential{}, false
	}
	fresh, changed, err := s.refreshSubscriptionTokenSet(ctx, accountID, acc, ts, needProxy)
	if !s.subscriptionRefreshUsable(ctx, accountID, acc, err) {
		return subscriptionCredential{}, false
	}
	if changed {
		s.persistRefreshedSubscriptionTokens(ctx, accountID, fresh)
	}
	if fresh.AccessToken == "" {
		return subscriptionCredential{}, false
	}
	if routing.IsCopilotVendor(acc.Vendor) {
		return s.copilotCredential(accountID, fresh, changed, needProxy)
	}
	// The account id (sent as chatgpt-account-id for an OpenAI target) comes from
	// the token set; when a refresh response omitted it, fall back to the claim
	// baked into the access-token JWT itself, checked like an imported one (a
	// failing claim is dropped). Harmless for Anthropic — its access token is
	// not an OpenAI JWT, so this yields "" and Anthropic dispatch never reads
	// the value anyway.
	accID := fresh.AccountID
	if accID == "" {
		accID = portal.OpenAIAccountIDClaim(fresh.AccessToken)
	}
	return subscriptionCredential{bearer: fresh.AccessToken, accountID: accID}, true
}

// copilotCredential is resolveSubscriptionCredential's answer for a GitHub
// Copilot account whose usable token set is fresh (changed: it was just
// exchanged). Senders never trust a stored API host: whatever the set holds
// (stored or just exchanged) is re-validated, and a foreign one serves nothing.
// The account stays active: it is not the credentials that are wrong. The proxy
// host is re-validated the same way; only a completions dispatch (needProxy)
// needs it, so only that caller fails on its absence (copilotProxyMissing).
func (s *Server) copilotCredential(accountID string, fresh vendorauth.TokenSet, changed, needProxy bool) (subscriptionCredential, bool) {
	host, valid := vendorauth.ValidCopilotAPIHost(fresh.APIHost)
	if !valid {
		slog.Warn("copilot account has an API host that is not a Copilot host; proceeding without bearer", "account", accountID)
		return subscriptionCredential{}, false
	}
	proxy, _ := vendorauth.ValidCopilotProxyHost(fresh.ProxyHost)
	if needProxy && proxy == "" {
		s.copilotProxyMissing(accountID, changed)
		return subscriptionCredential{}, false
	}
	return subscriptionCredential{bearer: fresh.AccessToken, apiHost: host, proxyHost: proxy}, true
}

// copilotProxyMissing records a completions dispatch refused for want of a
// valid proxy host. An exchange that just named none (changed) starts the proxy
// backoff and logs at Warn, once per exchange; the ghost-text requests the
// backoff then refuses log at Debug, so a typing user does not flood the log.
func (s *Server) copilotProxyMissing(accountID string, changed bool) {
	if changed {
		s.noteCopilotExchangeFailure(copilotProxyBackoffKey(accountID), copilotProxyBackoff)
		slog.Warn("copilot token exchange named no usable completions proxy host; completions unavailable, chat unaffected", "account", accountID)
		return
	}
	slog.Debug("copilot account has no usable completions proxy host; proceeding without bearer", "account", accountID)
}

// subscriptionRefreshUsable reports whether the outcome err of
// refreshSubscriptionTokenSet for acc leaves a bearer to serve, logging and (for
// a rejected refresh) marking the account needs_reconnect on a failure.
func (s *Server) subscriptionRefreshUsable(ctx context.Context, accountID string, acc routing.VendorAccount, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, errCopilotExchangeBackoff):
		slog.Debug("copilot token exchange skipped: it failed recently; proceeding without bearer", "account", accountID)
	case errors.Is(err, errUnknownSubscriptionVendor):
		slog.Debug("subscription account has an unknown vendor; proceeding without bearer", "account", accountID, "vendor", acc.Vendor)
	case errors.Is(err, vendorauth.ErrAuthRejected) || errors.Is(err, vendorauth.ErrCopilotNoSeat):
		// The refresh token is dead: the account must be reconnected. Flip the
		// status (narrow writer) and serve no bearer, so the request fails cleanly.
		if serr := s.Routes.SetVendorAccountStatus(ctx, accountID, routing.VendorAccountStatusNeedsReconnect); serr != nil {
			slog.Warn("mark subscription account needs_reconnect failed", "account", accountID, "err", serr)
		}
		slog.Warn("subscription token refresh rejected; the account needs reconnecting", "account", accountID, "err", err)
	default:
		// A client cancel or deadline is not GitHub's fault: the next request
		// must exchange at once, so it never starts a backoff window.
		if routing.IsCopilotVendor(acc.Vendor) && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			s.noteCopilotExchangeFailure(accountID, copilotExchangeBackoff)
		}
		slog.Warn("subscription token refresh failed; proceeding without bearer", "account", accountID, "err", err)
	}
	return false
}

// errUnknownSubscriptionVendor marks a subscription account whose vendor is
// none of OpenAI, Anthropic or GitHub Copilot. refreshSubscriptionTokenSet
// fails closed with it so the caller logs the unknown vendor at Debug and
// serves no bearer, rather than the generic refresh-failure Warn.
var errUnknownSubscriptionVendor = errors.New("subscription account has an unknown vendor")

// refreshSubscriptionTokenSet refreshes ts against the account's OWN token endpoint,
// chosen by its vendor. Branching on the vendor keeps a refresh token from ever
// being exchanged against the wrong host (which would leak it and always fail).
// FAIL-CLOSED: an unknown vendor returns errUnknownSubscriptionVendor rather than
// defaulting to one vendor's endpoint.
//
// needProxy is read for a Copilot account only: a set whose bearer needs no
// exchange but that holds no valid proxy host is re-exchanged for a
// completions dispatch (copilotRefreshForProxy).
func (s *Server) refreshSubscriptionTokenSet(ctx context.Context, accountID string, acc routing.VendorAccount, ts vendorauth.TokenSet, needProxy bool) (vendorauth.TokenSet, bool, error) {
	switch acc.Vendor {
	case routing.VendorOpenAI:
		return vendorauth.EnsureFreshOpenAI(ctx, nil, s.openAIRefreshEndpoints(), ts, vendorTokenRefreshBuffer)
	case routing.VendorAnthropic:
		return vendorauth.EnsureFresh(ctx, nil, s.anthropicRefreshEndpoints(), ts, vendorTokenRefreshBuffer)
	case routing.VendorGitHubCopilot:
		if vendorauth.CopilotNeedsExchange(ts, vendorTokenRefreshBuffer) {
			if s.copilotExchangeBackedOff(accountID) {
				return vendorauth.TokenSet{}, false, errCopilotExchangeBackoff
			}
		} else if needProxy {
			return s.copilotRefreshForProxy(ctx, accountID, ts)
		}
		fresh, changed, err := vendorauth.EnsureFreshCopilot(ctx, nil, s.copilotRefreshEndpoints(), s.copilotHeaders(ctx), ts, vendorTokenRefreshBuffer)
		if err == nil {
			s.clearCopilotExchangeFailure(accountID)
		}
		return fresh, changed, err
	default:
		return vendorauth.TokenSet{}, false, errUnknownSubscriptionVendor
	}
}

// copilotRefreshForProxy is the Copilot refresh of a completions dispatch whose
// bearer is still fresh: a set with a valid proxy host is served as it is; one
// without (stored before the proxy host was kept, or exchanged when GitHub named
// none) is re-exchanged once (vendorauth.ReexchangeCopilot) unless an exchange
// failed within copilotExchangeBackoff or named no proxy within
// copilotProxyBackoff -- then it is served
// as it is, and the caller, which requires the proxy, fails closed. A failed
// exchange returns its error like any other Copilot exchange (backoff,
// needs_reconnect on a rejection); chat is unaffected by either outcome, since
// its bearer needs no exchange. REVERSE-ENGINEERED / VERIFY-LIVE.
func (s *Server) copilotRefreshForProxy(ctx context.Context, accountID string, ts vendorauth.TokenSet) (vendorauth.TokenSet, bool, error) {
	if _, ok := vendorauth.ValidCopilotProxyHost(ts.ProxyHost); ok {
		return ts, false, nil
	}
	if s.copilotExchangeBackedOff(accountID) || s.copilotExchangeBackedOff(copilotProxyBackoffKey(accountID)) {
		slog.Debug("copilot proxy re-exchange skipped: an exchange failed or named no proxy recently", "account", accountID)
		return ts, false, nil
	}
	fresh, err := vendorauth.ReexchangeCopilot(ctx, nil, s.copilotRefreshEndpoints(), s.copilotHeaders(ctx), ts)
	if err != nil {
		return vendorauth.TokenSet{}, false, err
	}
	s.clearCopilotExchangeFailure(accountID)
	return fresh, true, nil
}

// copilotProxyBackoffKey is the backoff entry of accountID's proxy-host
// re-exchange (copilotRefreshForProxy): kept apart from the account's own
// exchange backoff so an exchange that named no proxy host never holds back
// the exchange a chat request needs.
func copilotProxyBackoffKey(accountID string) string {
	return accountID + "\x00proxy"
}

// copilotProxyBackoff is how long after an exchange that named no usable proxy
// host the account's completions dispatches skip the re-exchange. Longer than
// copilotExchangeBackoff: such an answer is GitHub's stable verdict for the
// account rather than a transient failure, and ghost text asks on every pause
// in typing, so 30 s would re-exchange twice a minute for as long as the user
// types. Chat's own exchange keeps copilotExchangeBackoff.
const copilotProxyBackoff = 5 * time.Minute

// copilotExchangeBackoff is how long after a failed (non-terminal) Copilot token
// exchange the account's requests skip the exchange and fail closed, so a
// persistent bad answer (a disallowed API host, a malformed body, an outage) is
// not re-run against GitHub on every request.
const copilotExchangeBackoff = 30 * time.Second

// errCopilotExchangeBackoff is the outcome of a Copilot exchange skipped because
// the previous one failed inside copilotExchangeBackoff.
var errCopilotExchangeBackoff = errors.New("copilot token exchange skipped: it failed recently")

func (s *Server) clockNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// copilotExchangeBackedOff reports whether key's backoff window (started by
// noteCopilotExchangeFailure) is still open. The caller holds
// lockVendorAccount of the key's account.
func (s *Server) copilotExchangeBackedOff(key string) bool {
	s.copilotExchangeFailedMu.Lock()
	defer s.copilotExchangeFailedMu.Unlock()
	until, ok := s.copilotExchangeFailed[key]
	if !ok {
		return false
	}
	if !s.clockNow().Before(until) {
		delete(s.copilotExchangeFailed, key) // expired: prune on touch
		return false
	}
	return true
}

// noteCopilotExchangeFailure starts key's backoff window of length window:
// copilotExchangeBackoff for the account's exchange, copilotProxyBackoff for
// its proxy re-exchange (copilotProxyBackoffKey).
func (s *Server) noteCopilotExchangeFailure(key string, window time.Duration) {
	s.copilotExchangeFailedMu.Lock()
	defer s.copilotExchangeFailedMu.Unlock()
	if s.copilotExchangeFailed == nil {
		s.copilotExchangeFailed = map[string]time.Time{}
	}
	s.copilotExchangeFailed[key] = s.clockNow().Add(window)
}

// clearCopilotExchangeFailure ends accountID's backoff after a successful exchange.
func (s *Server) clearCopilotExchangeFailure(accountID string) {
	s.copilotExchangeFailedMu.Lock()
	defer s.copilotExchangeFailedMu.Unlock()
	delete(s.copilotExchangeFailed, accountID)
}

// persistRefreshedSubscriptionTokens reseals the refreshed token set and writes it
// back. Best effort: a reseal or persist failure is logged and the refreshed token
// is still served for this request (it is simply not persisted).
func (s *Server) persistRefreshedSubscriptionTokens(ctx context.Context, accountID string, fresh vendorauth.TokenSet) {
	sealed, serr := vendorauth.SealTokenSet(s.Cipher, s.settingsVolatile, fresh)
	if serr != nil {
		slog.Warn("subscription token reseal failed; serving refreshed token without persisting", "account", accountID)
		return
	}
	if perr := s.Routes.SetVendorAccountOAuthTokens(ctx, accountID, sealed); perr != nil {
		slog.Warn("subscription token persist failed; serving refreshed token without persisting", "account", accountID, "err", perr)
	}
}

// lockVendorAccount acquires the per-account refresh mutex and returns its
// unlock. The guarding map is lazily created so a Server built directly (bypassing
// New) still locks, mirroring speculationSeen's lazy init.
func (s *Server) lockVendorAccount(accountID string) func() {
	s.vendorRefreshMu.Lock()
	if s.vendorRefreshLocks == nil {
		s.vendorRefreshLocks = map[string]*sync.Mutex{}
	}
	mu := s.vendorRefreshLocks[accountID]
	if mu == nil {
		mu = &sync.Mutex{}
		s.vendorRefreshLocks[accountID] = mu
	}
	s.vendorRefreshMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// anthropicRefreshEndpoints returns the OAuth endpoints used to refresh an
// Anthropic subscription token, defaulting to the live reverse-engineered
// endpoints when unset (a Server built directly leaves the field zero; a test
// overrides it to an httptest server).
func (s *Server) anthropicRefreshEndpoints() vendorauth.Endpoints {
	if s.vendorAnthropicEndpoints.TokenURL == "" {
		return vendorauth.DefaultAnthropicEndpoints()
	}
	return s.vendorAnthropicEndpoints
}

// openAIRefreshEndpoints returns the OAuth endpoints used to refresh an OpenAI
// (Codex ChatGPT-subscription) token, defaulting to the live reverse-engineered
// endpoints when unset (a Server built directly leaves the field zero; a test
// overrides it to an httptest server). The OpenAI analogue of
// anthropicRefreshEndpoints.
func (s *Server) openAIRefreshEndpoints() vendorauth.Endpoints {
	if s.vendorOpenAIEndpoints.TokenURL == "" {
		return vendorauth.DefaultOpenAIEndpoints()
	}
	return s.vendorOpenAIEndpoints
}

// copilotRefreshEndpoints returns the GitHub endpoints used to re-exchange a
// Copilot bearer, defaulting to the live ones when unset.
func (s *Server) copilotRefreshEndpoints() vendorauth.CopilotEndpoints {
	if s.vendorCopilotEndpoints.TokenExchangeURL == "" {
		return vendorauth.DefaultCopilotEndpoints()
	}
	return s.vendorCopilotEndpoints
}

// copilotHeaders is the operator-set Copilot editor/plugin version pair when the
// portal is wired, else the vendorauth defaults.
func (s *Server) copilotHeaders(ctx context.Context) vendorauth.CopilotHeaders {
	if s.Portal == nil {
		return vendorauth.CopilotHeaders{}
	}
	return s.Portal.VendorCopilotHeaders(ctx)
}

// serverName resolves a routing target's server ID to its human-readable
// name for usage attribution. Best-effort: an empty string means the lookup
// failed (unknown/unset server) rather than aborting usage recording.
func (s *Server) serverName(serverID string) string {
	if s.Routes == nil || serverID == "" {
		return ""
	}
	server, err := s.Routes.AIServerByID(context.Background(), serverID)
	if err != nil {
		return ""
	}
	return server.Name
}

func nextRequestID() string {
	return fmt.Sprintf("req_%d_%d", time.Now().UTC().UnixNano(), atomic.AddUint64(&requestIDCounter, 1))
}

// liftInferenceDeadlines removes the per-connection read/write deadlines that
// newHTTPServer sets (30s) so uncapped inference bodies can upload slowly and SSE
// streams can run longer than the control-plane window. Control-plane handlers never
// call this and keep the 30s bound. Non-streaming inference responses are therefore
// written with no write deadline by design — the upstream call is still bounded by
// target.Timeout via Complete, while streaming re-arms the write deadline per flush.
// Best-effort: a ResponseWriter without deadline
// support (e.g. httptest.NewRecorder) returns an error that is safely ignored; the
// streaming idle watchdog re-arms the write deadline per flush.
func liftInferenceDeadlines(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
}

func readRawJSON(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	return readRawJSONLimit(w, r, maxJSONBodyBytes)
}

// decodeSecretBearingBody reads a JSON body into out for endpoints whose body
// may hold a secret (container env, MCP settings); the decode error text is not
// echoed (it can quote a fragment of the body).
func decodeSecretBearingBody(w http.ResponseWriter, r *http.Request, out any) bool {
	raw, ok := readRawJSON(w, r)
	if !ok {
		return false
	}
	if err := json.Unmarshal(raw, out); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, "request body is not valid JSON for this endpoint", ""))
		return false
	}
	return true
}

// readRawJSONUnlimited reads exactly one JSON value with no size cap. Used by the
// inference endpoints, which carry base64 image data — matching llama-swap, which
// proxies request bodies without a size limit. Bodies are still read fully into memory.
func readRawJSONUnlimited(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	return readRawJSONLimit(w, r, 0)
}

// readRawJSONLimit reads exactly one JSON value. limit <= 0 disables the size cap.
func readRawJSONLimit(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	var reader io.Reader = r.Body
	if limit > 0 {
		mb := http.MaxBytesReader(w, r.Body, limit)
		defer mb.Close()
		reader = mb
	}
	var raw json.RawMessage
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(&raw); err != nil {
		writeJSONDecodeError(w, err)
		return nil, false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeBodyTooLarge(w)
			return nil, false
		}
		message := "request body must contain exactly one JSON value"
		if err != nil {
			message = err.Error()
		}
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, message, ""))
		return nil, false
	}
	return raw, true
}

func writeJSONDecodeError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		writeBodyTooLarge(w)
		return
	}
	writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
}

// writeBodyTooLarge answers a request body past its endpoint's cap: 413 with the
// one code every capped body reader uses.
func writeBodyTooLarge(w http.ResponseWriter) {
	writeJSON(w, http.StatusRequestEntityTooLarge, apierror.Response(codeRequestBodyTooLarge, "request body too large", ""))
}

// codeRequestBodyTooLarge is the one code every capped body reader answers a body
// past its cap with.
const codeRequestBodyTooLarge = "request.body_too_large"

func writeRequestError(w http.ResponseWriter, err error) {
	var inferenceErr *inference.Error
	if errors.As(err, &inferenceErr) {
		writeJSON(w, http.StatusBadRequest, apierror.Response(inferenceErr.Code, inferenceErr.Message, ""))
		return
	}
	writeJSON(w, http.StatusBadRequest, apierror.Response("request.invalid", err.Error(), ""))
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	return false
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeJSONCaptured marshals body once, writes it, and returns the exact bytes so
// the same serialization can be handed to the capture pipeline without re-encoding.
func writeJSONCaptured(w http.ResponseWriter, status int, body any) []byte {
	payload, err := json.Marshal(body)
	if err != nil {
		payload = []byte(`{}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
	return payload
}
