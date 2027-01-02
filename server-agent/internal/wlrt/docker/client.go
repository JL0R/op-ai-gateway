// Package docker is a minimal Docker Engine API client over a unix socket
// (no SDK): no proxy, no redirects, capped JSON bodies. Errors carry a reason
// class and never the daemon's text or the socket path.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxJSONBody  = 1 << 20
	maxFrame     = 16 << 20
	apiTimeout   = 10 * time.Second
	pullTimeout  = 10 * time.Minute
	stopSlack    = 10 * time.Second
	errPeekBytes = 4096
)

// ClientMinAPIVersion is the lowest Engine API version the client speaks,
// and the version its calls are written against. GET /containers/{id}/stats
// honours one-shot only from 1.41, so an engine whose API ends at 1.40 would
// answer every stats reading after a second collection cycle. There is no
// upper bound: an engine whose own minimum is above the floor (Docker 29
// raised it to 1.44) is spoken at that minimum, the closest version to the
// floor it accepts (ADR-197).
const ClientMinAPIVersion = "1.41"

// NetworkPrefix is the mandatory prefix of the per-container networks the
// agent creates; Create refuses any other network mode.
const NetworkPrefix = "op-wl-"

// Reason classes carried by *Error.
const (
	ReasonUnreachable     = "docker_unreachable"
	ReasonNoAccess        = "docker_no_access"
	ReasonImagePullFailed = "image_pull_failed"
	// ReasonImageLoadFailed: POST /images/load answered 200 but its message
	// stream carried an error, or was unreadable.
	ReasonImageLoadFailed   = "image_load_failed"
	ReasonLimitsUnsupported = "limits_unsupported"
	ReasonNotFound          = "not_found"
	ReasonDaemonError       = "docker_error"
	// ReasonAPIVersionUnsupported: the engine's API range ends below
	// ClientMinAPIVersion, or is not a range (its minimum is above its
	// maximum, or a version does not parse).
	ReasonAPIVersionUnsupported = "docker_api_unsupported"
)

// Error is a Docker failure reduced to its reason class.
type Error struct {
	Reason string
	// CleanupFailed is set when a follow-up cleanup (removing a container
	// that was created but unusable) failed too; the caller's label sweep
	// must then collect it.
	CleanupFailed bool
}

func (e *Error) Error() string {
	if e.CleanupFailed {
		return "docker: " + e.Reason + " (cleanup failed)"
	}
	return "docker: " + e.Reason
}

// ReasonOf returns err's reason class, or "" when err is not an *Error.
func ReasonOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

func fail(reason string) error { return &Error{Reason: reason} }

// Client talks to one Docker daemon.
type Client struct {
	hc *http.Client

	// mu serializes the version negotiation; version is the negotiated API
	// version ("" until negotiated, and again after a connection-level
	// failure, so a restarted or upgraded daemon is negotiated afresh).
	mu      sync.Mutex
	version string
}

// New returns a client that reaches the daemon only through dial (network
// "unix", addr socket).
func New(socket string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dial(ctx, "unix", socket)
	}
	return &Client{hc: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// CreateConfig is the Engine create body subset the policy builder fills.
// The stdin and attach fields are set only for a stdio container (its
// process is reached through Attach); Tty stays false so that every stream
// is multiplexed and Demux applies.
type CreateConfig struct {
	Image        string              `json:"Image"`
	Cmd          []string            `json:"Cmd,omitempty"`
	Env          []string            `json:"Env,omitempty"`
	Labels       map[string]string   `json:"Labels,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	OpenStdin    bool                `json:"OpenStdin,omitempty"`
	AttachStdin  bool                `json:"AttachStdin,omitempty"`
	AttachStdout bool                `json:"AttachStdout,omitempty"`
	AttachStderr bool                `json:"AttachStderr,omitempty"`
	StdinOnce    bool                `json:"StdinOnce,omitempty"`
	Tty          bool                `json:"Tty,omitempty"`
	HostConfig   HostConfig          `json:"HostConfig"`
}

// HostConfig is the HostConfig subset.
type HostConfig struct {
	Memory       int64                    `json:"Memory"`
	MemorySwap   int64                    `json:"MemorySwap"`
	NanoCPUs     int64                    `json:"NanoCpus,omitempty"`
	PidsLimit    int64                    `json:"PidsLimit"`
	SecurityOpt  []string                 `json:"SecurityOpt,omitempty"`
	PortBindings map[string][]PortBinding `json:"PortBindings,omitempty"`
	NetworkMode  string                   `json:"NetworkMode,omitempty"`
	// LogConfig is set only for a stdio container (driver "none": its
	// stdout must not be written to the host's disk); nil keeps the
	// daemon's default driver.
	LogConfig *LogConfig `json:"LogConfig,omitempty"`
	// Mounts are the bind mounts of an agent instance's area working
	// copies, each a directory the runtime created itself (wlrt
	// policyMounts); Create refuses any other kind of mount.
	Mounts []Mount `json:"Mounts,omitempty"`
}

// MountTypeBind is the only mount type the client sends.
const MountTypeBind = "bind"

// Mount is one entry of HostConfig.Mounts.
type Mount struct {
	Type     string `json:"Type"`
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly,omitempty"`
}

// LogConfig selects a container's log driver.
type LogConfig struct {
	Type string `json:"Type"`
}

// PortBinding publishes one container port.
type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// ContainerInfo is the inspect result the runtime needs.
type ContainerInfo struct {
	ID          string
	State       string // created, running, paused, restarting, removing, exited, dead
	Running     bool
	ExitCode    int
	OOMKilled   bool
	StartedAt   time.Time
	FinishedAt  time.Time
	HostPort    int // ephemeral 127.0.0.1 port of the published tcp port, 0 when none
	ImageDigest string
	Labels      map[string]string
	// User is the configured user of the container's process (the image's
	// USER unless the create config set one): "", a name, "uid" or
	// "uid:gid".
	User string
}

// ContainerSummary is one entry of the container list.
type ContainerSummary struct {
	ID     string
	Names  []string
	Image  string
	State  string
	Labels map[string]string
}

// Stats is a one-shot resource reading.
type Stats struct {
	CPUTotalNanos uint64
	MemoryBytes   uint64
}

// parseAPIVersion parses "<major>.<minor>".
func parseAPIVersion(v string) (major, minor int, ok bool) {
	a, b, found := strings.Cut(strings.TrimSpace(v), ".")
	if !found {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(a)
	minor, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || major < 0 || minor < 0 {
		return 0, 0, false
	}
	return major, minor, true
}

// compareAPIVersions orders two parsed versions (-1, 0, 1).
func compareAPIVersions(aMajor, aMinor, bMajor, bMinor int) int {
	switch {
	case aMajor != bMajor:
		return cmpInt(aMajor, bMajor)
	default:
		return cmpInt(aMinor, bMinor)
	}
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// NegotiateAPIVersion picks the API version to speak with an engine whose API
// ends at engineMax (its ApiVersion) and starts at engineMin (its
// MinAPIVersion, "" when not reported): the lowest version the engine accepts
// that is not below ClientMinAPIVersion, i.e. the higher of engineMin and
// ClientMinAPIVersion. It fails with docker_api_unsupported when engineMax is
// below ClientMinAPIVersion, engineMin is above engineMax, or a version
// cannot be parsed. The result is normalised to "<major>.<minor>".
func NegotiateAPIVersion(engineMax, engineMin string) (string, error) {
	maxMajor, maxMinor, ok := parseAPIVersion(engineMax)
	if !ok {
		return "", fail(ReasonAPIVersionUnsupported)
	}
	major, minor, _ := parseAPIVersion(ClientMinAPIVersion)
	if compareAPIVersions(maxMajor, maxMinor, major, minor) < 0 {
		return "", fail(ReasonAPIVersionUnsupported)
	}
	if engineMin != "" {
		minMajor, minMinor, ok := parseAPIVersion(engineMin)
		if !ok {
			return "", fail(ReasonAPIVersionUnsupported)
		}
		if compareAPIVersions(minMajor, minMinor, major, minor) > 0 {
			major, minor = minMajor, minMinor
		}
	}
	if compareAPIVersions(major, minor, maxMajor, maxMinor) > 0 {
		return "", fail(ReasonAPIVersionUnsupported)
	}
	return fmt.Sprintf("%d.%d", major, minor), nil
}

// apiVersion returns the negotiated version, negotiating on first use. Only
// a success is cached: a refusal or a failure is negotiated again on the
// next call, so an engine upgraded in place is picked up.
//
// c.mu is held across the negotiation's two requests on purpose: concurrent
// first calls wait for one negotiation instead of each sending their own,
// and the wait is bounded by apiTimeout (negotiate's own deadline) or the
// caller's ctx, whichever ends first. Once a version is cached the lock is
// held only for the read.
func (c *Client) apiVersion(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != "" {
		return c.version, nil
	}
	v, err := c.negotiate(ctx)
	if err != nil {
		return "", err
	}
	c.version = v
	return v, nil
}

// forgetVersion drops the negotiated version after a connection-level
// failure: the daemon may come back as another version.
func (c *Client) forgetVersion() {
	c.mu.Lock()
	c.version = ""
	c.mu.Unlock()
}

// negotiate reads the engine's API range from the unversioned GET /version
// (ApiVersion and MinAPIVersion: the only answer that reports the minimum)
// and, when that answers no usable ApiVersion, the API-Version header of
// GET /_ping (no minimum). A transport failure keeps its class
// (docker_unreachable, docker_no_access); no version from either is
// docker_error.
func (c *Client) negotiate(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := c.send(ctx, http.MethodGet, "/version", nil, nil, nil)
	if err != nil {
		return "", err
	}
	var ver struct {
		APIVersion    string `json:"ApiVersion"`
		MinAPIVersion string `json:"MinAPIVersion"`
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_ = resp.Body.Close()
		return "", fail(ReasonNoAccess)
	}
	decoded := resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, maxJSONBody)).Decode(&ver) == nil
	_ = resp.Body.Close()
	if decoded && ver.APIVersion != "" {
		return NegotiateAPIVersion(ver.APIVersion, ver.MinAPIVersion)
	}
	resp, err = c.send(ctx, http.MethodGet, "/_ping", nil, nil, nil)
	if err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, errPeekBytes))
	_ = resp.Body.Close()
	if h := resp.Header.Get("API-Version"); h != "" {
		return NegotiateAPIVersion(h, "")
	}
	return "", fail(ReasonDaemonError)
}

// do sends one request to the negotiated API version and returns the
// response; transport failures are classified (and drop the negotiated
// version), ctx errors pass through. A body that is an io.Reader is streamed
// as it is (send) and can be sent once only: a refused version then fails
// the call with docker_error, and the next call negotiates afresh.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, hdr http.Header, body any) (*http.Response, error) {
	v, err := c.apiVersion(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(ctx, method, "/v"+v+path, q, hdr, body)
	if r := ReasonOf(err); r == ReasonUnreachable || r == ReasonNoAccess {
		c.forgetVersion()
		return nil, err
	}
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		return resp, err
	}
	refused, resp := versionRefused(resp)
	if !refused {
		return resp, nil
	}
	// The daemon refused the version itself: it changed under a kept-alive
	// or quietly redialled connection. Negotiate again; an engine that no
	// longer overlaps fails this very call with docker_api_unsupported.
	_ = resp.Body.Close()
	c.forgetVersion()
	if _, streamed := body.(io.Reader); streamed {
		return nil, fail(ReasonDaemonError)
	}
	nv, err := c.apiVersion(ctx)
	if err != nil {
		return nil, err
	}
	if nv == v {
		// The engine claims to accept the version it just refused.
		return nil, fail(ReasonDaemonError)
	}
	return c.send(ctx, method, "/v"+nv+path, q, hdr, body)
}

// versionRefused reports whether a 400 answer refuses the client's API
// version (dockerd: "client version 1.41 is too old. Minimum supported API
// version is …", or "… is too new"). It peeks at most errPeekBytes and
// returns a response whose body still reads in full, so the caller's status
// mapping sees the same bytes. Only that text triggers a re-negotiation: a
// plain 400 (a bad create config) keeps the negotiated version.
func versionRefused(resp *http.Response) (bool, *http.Response) {
	peek, _ := io.ReadAll(io.LimitReader(resp.Body, errPeekBytes))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peek), resp.Body), resp.Body}
	return strings.Contains(strings.ToLower(string(peek)), "client version"), resp
}

// send sends one request to path as it is (no version prefix). A body that
// is an io.Reader is streamed as a tar (application/x-tar); any other non-nil
// body is sent as JSON.
func (c *Client) send(ctx context.Context, method, path string, q url.Values, hdr http.Header, body any) (*http.Response, error) {
	var rd io.Reader
	contentType := "application/json"
	if r, streamed := body.(io.Reader); streamed {
		rd, contentType = r, "application/x-tar"
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fail(ReasonDaemonError)
		}
		rd = bytes.NewReader(b)
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, fail(ReasonDaemonError)
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			return nil, fail(ReasonNoAccess)
		}
		return nil, fail(ReasonUnreachable)
	}
	return resp, nil
}

// statusErr maps a non-success response to an *Error. The body is peeked only
// to recognise unenforceable limits and is never returned.
func statusErr(resp *http.Response, createCall bool) error {
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fail(ReasonNotFound)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fail(ReasonNoAccess)
	}
	if createCall {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, errPeekBytes))
		if mentionsLimits(string(b)) {
			return fail(ReasonLimitsUnsupported)
		}
	}
	return fail(ReasonDaemonError)
}

func mentionsLimits(s string) bool {
	s = strings.ToLower(s)
	for _, k := range []string{"does not support", "not supported", "cgroup", "swap limit", "memory limit", "limitation discarded", "nanocpus", "pids limit", "cfs"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

func ok(resp *http.Response, codes ...int) bool {
	for _, c := range codes {
		if resp.StatusCode == c {
			return true
		}
	}
	return false
}

// call performs a request that returns no body of interest.
func (c *Client) call(ctx context.Context, timeout time.Duration, method, path string, q url.Values, limits bool, success ...int) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.do(ctx, method, path, q, nil, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if !ok(resp, success...) {
		return statusErr(resp, limits)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxJSONBody))
	return nil
}

// jsonRequest is one JSON API request of getJSON: limits marks a request
// whose refusal may mean the daemon cannot enforce the limits (statusErr).
type jsonRequest struct {
	method string
	path   string
	query  url.Values
	body   any
	limits bool
}

// getJSON performs a request and decodes a capped JSON response into out.
func (c *Client) getJSON(ctx context.Context, req jsonRequest, out any, success ...int) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := c.do(ctx, req.method, req.path, req.query, nil, req.body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if !ok(resp, success...) {
		return statusErr(resp, req.limits)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBody)).Decode(out); err != nil {
		return fail(ReasonDaemonError)
	}
	return nil
}

// Pull pulls image (by digest). registryAuth is the portal's JSON string
// {"username":..,"password":..} or empty; it is sent base64url-encoded as
// X-Registry-Auth for this pull only. The progress stream is read to its end
// and an error line fails the pull.
func (c *Client) Pull(ctx context.Context, image, registryAuth string) error {
	hdr, err := registryAuthHeader(registryAuth)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodPost, "/images/create", url.Values{"fromImage": {image}}, hdr, nil)
	if err != nil {
		if r := ReasonOf(err); r == ReasonUnreachable || r == ReasonNoAccess || r == ReasonAPIVersionUnsupported || ctx.Err() != nil {
			return err
		}
		return fail(ReasonImagePullFailed)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fail(ReasonImagePullFailed)
	}
	return readPullProgress(ctx, resp.Body)
}

// registryAuthHeader is the X-Registry-Auth header of a pull: registryAuth
// base64url-encoded, none for an empty one, image_pull_failed for one that is
// not a JSON object with a username.
func registryAuthHeader(registryAuth string) (http.Header, error) {
	hdr := http.Header{}
	if registryAuth == "" {
		return hdr, nil
	}
	var a struct {
		Username      string `json:"username"`
		Password      string `json:"password"`
		ServerAddress string `json:"serveraddress"`
	}
	if json.Unmarshal([]byte(registryAuth), &a) != nil || a.Username == "" {
		return nil, fail(ReasonImagePullFailed)
	}
	hdr.Set("X-Registry-Auth", base64.URLEncoding.EncodeToString([]byte(registryAuth)))
	return hdr, nil
}

// readPullProgress reads a pull's progress stream to its end; an error line,
// a line that is not JSON or a line over maxJSONBody fails the pull, and an
// ended ctx is returned as it is.
func readPullProgress(ctx context.Context, body io.Reader) error {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64<<10), maxJSONBody)
	for sc.Scan() {
		var line struct {
			Error       string          `json:"error"`
			ErrorDetail json.RawMessage `json:"errorDetail"`
		}
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			return fail(ReasonImagePullFailed)
		}
		if line.Error != "" || len(line.ErrorDetail) > 0 {
			return fail(ReasonImagePullFailed)
		}
	}
	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fail(ReasonImagePullFailed) // includes bufio.ErrTooLong
	}
	return nil
}

// CreateNetwork creates a bridge network and returns its id.
func (c *Client) CreateNetwork(ctx context.Context, name string, labels map[string]string) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	body := map[string]any{"Name": name, "Driver": "bridge", "Labels": labels}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodPost, path: "/networks/create", body: body}, &out, http.StatusCreated); err != nil {
		return "", err
	}
	return out.ID, nil
}

// RemoveNetwork removes a network.
func (c *Client) RemoveNetwork(ctx context.Context, id string) error {
	return c.call(ctx, apiTimeout, http.MethodDelete, "/networks/"+id, nil, false, http.StatusNoContent, http.StatusOK)
}

// containersPath is the Engine API's container collection.
const containersPath = "/containers/"

// containerPath is the Engine API path of container id, with suffix (empty
// or "/<action>").
func containerPath(id, suffix string) string { return containersPath + id + suffix }

// Create creates a container. It refuses a config without memory and PIDs
// limits (limits_unsupported) or whose NetworkMode is not an op-wl-<id>
// network (docker_error), and removes the container again when the daemon reports that it
// could not enforce the limits (both yield limits_unsupported).
func (c *Client) Create(ctx context.Context, name string, cfg CreateConfig) (string, error) {
	if cfg.HostConfig.Memory <= 0 || cfg.HostConfig.PidsLimit <= 0 {
		return "", fail(ReasonLimitsUnsupported)
	}
	if !strings.HasPrefix(cfg.HostConfig.NetworkMode, NetworkPrefix) || len(cfg.HostConfig.NetworkMode) == len(NetworkPrefix) {
		// Never attach to host, none, bridge, container:<x> or an unnamed
		// network: only an agent-owned op-wl-<id> network is acceptable.
		return "", fail(ReasonDaemonError)
	}
	for _, m := range cfg.HostConfig.Mounts {
		// Only a bind mount between absolute paths: never a volume, a tmpfs
		// or a named pipe, whatever a caller builds.
		if m.Type != MountTypeBind || !path.IsAbs(m.Target) || !strings.HasPrefix(m.Source, "/") {
			return "", fail(ReasonDaemonError)
		}
	}
	var out struct {
		ID       string   `json:"Id"`
		Warnings []string `json:"Warnings"`
	}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodPost, path: containersPath + "create", query: url.Values{"name": {name}}, body: cfg, limits: true}, &out, http.StatusCreated); err != nil {
		return "", err
	}
	for _, w := range out.Warnings {
		if mentionsLimits(w) {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), apiTimeout)
			rmErr := c.Remove(rctx, out.ID)
			cancel()
			return "", &Error{Reason: ReasonLimitsUnsupported, CleanupFailed: rmErr != nil && ReasonOf(rmErr) != ReasonNotFound}
		}
	}
	return out.ID, nil
}

// Start starts a container (already started is success).
func (c *Client) Start(ctx context.Context, id string) error {
	return c.call(ctx, apiTimeout, http.MethodPost, containerPath(id, "/start"), nil, true, http.StatusNoContent, http.StatusNotModified)
}

// Stop stops a container, waiting up to grace before the daemon kills it.
func (c *Client) Stop(ctx context.Context, id string, grace time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(grace.Seconds()))}}
	return c.call(ctx, grace+stopSlack, http.MethodPost, containerPath(id, "/stop"), q, false, http.StatusNoContent, http.StatusNotModified)
}

// Kill kills a container's process at once (SIGKILL). A container that is
// not running (409) counts as killed.
func (c *Client) Kill(ctx context.Context, id string) error {
	return c.call(ctx, apiTimeout, http.MethodPost, containerPath(id, "/kill"), nil, false, http.StatusNoContent, http.StatusConflict)
}

// Pause freezes every process of a running container (the cgroup freezer):
// nothing it holds open changes until Unpause. A container that is not
// running cannot be paused (docker_error).
func (c *Client) Pause(ctx context.Context, id string) error {
	return c.call(ctx, apiTimeout, http.MethodPost, containerPath(id, "/pause"), nil, false, http.StatusNoContent)
}

// Unpause thaws a paused container. One that is not paused (409) counts as
// unpaused.
func (c *Client) Unpause(ctx context.Context, id string) error {
	return c.call(ctx, apiTimeout, http.MethodPost, containerPath(id, "/unpause"), nil, false, http.StatusNoContent, http.StatusConflict)
}

// execPollEvery is how often Exec reads whether its process ended.
var execPollEvery = 200 * time.Millisecond

// Exec runs cmd in the running container id, detached (no stream: its
// output goes nowhere), and waits for it to end: the answer is its exit
// code. execID names the process once it was started, also when ctx ends
// first -- the process then keeps running in the container (the Engine API
// cannot stop an exec), and ExecRunning tells when it ended.
func (c *Client) Exec(ctx context.Context, id string, cmd []string) (execID string, code int, err error) {
	if len(cmd) == 0 {
		return "", 0, fail(ReasonDaemonError)
	}
	var created struct {
		ID string `json:"Id"`
	}
	body := map[string]any{"Cmd": cmd, "AttachStdin": false, "AttachStdout": false, "AttachStderr": false, "Tty": false}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodPost, path: containerPath(id, "/exec"), body: body}, &created, http.StatusCreated); err != nil {
		return "", 0, err
	}
	if created.ID == "" || strings.ContainsAny(created.ID, "/?#") {
		return "", 0, fail(ReasonDaemonError)
	}
	if err := c.callJSON(ctx, "/exec/"+created.ID+"/start", map[string]any{"Detach": true, "Tty": false}, http.StatusOK, http.StatusNoContent); err != nil {
		return "", 0, err
	}
	for {
		running, code, err := c.execState(ctx, created.ID)
		if err != nil {
			return created.ID, 0, err
		}
		if !running {
			return created.ID, code, nil
		}
		t := time.NewTimer(execPollEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return created.ID, 0, ctx.Err()
		case <-t.C:
		}
	}
}

// ExecRunning reports whether the exec process execID (from Exec) still
// runs. An exec the daemon no longer knows (its container is gone) has
// ended.
func (c *Client) ExecRunning(ctx context.Context, execID string) (bool, error) {
	if execID == "" || strings.ContainsAny(execID, "/?#") {
		return false, fail(ReasonDaemonError)
	}
	running, _, err := c.execState(ctx, execID)
	if ReasonOf(err) == ReasonNotFound {
		return false, nil
	}
	return running, err
}

func (c *Client) execState(ctx context.Context, execID string) (running bool, code int, err error) {
	var st struct {
		Running  bool `json:"Running"`
		ExitCode int  `json:"ExitCode"`
	}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodGet, path: "/exec/" + execID + "/json"}, &st, http.StatusOK); err != nil {
		return false, 0, err
	}
	return st.Running, st.ExitCode, nil
}

// callJSON is a POST with a JSON body whose answer is of no interest.
func (c *Client) callJSON(ctx context.Context, p string, body any, success ...int) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodPost, p, nil, nil, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if !ok(resp, success...) {
		return statusErr(resp, false)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxJSONBody))
	return nil
}

// Restart restarts a container, waiting up to grace for its process to stop
// before the daemon kills it.
func (c *Client) Restart(ctx context.Context, id string, grace time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(grace.Seconds()))}}
	return c.call(ctx, grace+stopSlack, http.MethodPost, containerPath(id, "/restart"), q, false, http.StatusNoContent)
}

// Remove force-removes a container with its anonymous volumes.
func (c *Client) Remove(ctx context.Context, id string) error {
	q := url.Values{"force": {"true"}, "v": {"true"}}
	return c.call(ctx, apiTimeout, http.MethodDelete, containerPath(id, ""), q, false, http.StatusNoContent, http.StatusOK)
}

// Inspect returns the container's state, exit code, published host port and
// image digest.
func (c *Client) Inspect(ctx context.Context, id string) (ContainerInfo, error) {
	var raw struct {
		ID     string `json:"Id"`
		Image  string `json:"Image"`
		Config struct {
			Image  string            `json:"Image"`
			Labels map[string]string `json:"Labels"`
			User   string            `json:"User"`
		} `json:"Config"`
		State struct {
			Status     string `json:"Status"`
			Running    bool   `json:"Running"`
			ExitCode   int    `json:"ExitCode"`
			OOMKilled  bool   `json:"OOMKilled"`
			StartedAt  string `json:"StartedAt"`
			FinishedAt string `json:"FinishedAt"`
		} `json:"State"`
		NetworkSettings struct {
			Ports map[string][]PortBinding `json:"Ports"`
		} `json:"NetworkSettings"`
	}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodGet, path: containerPath(id, "/json")}, &raw, http.StatusOK); err != nil {
		return ContainerInfo{}, err
	}
	info := ContainerInfo{
		ID: raw.ID, State: raw.State.Status, Running: raw.State.Running,
		ExitCode: raw.State.ExitCode, OOMKilled: raw.State.OOMKilled,
		StartedAt: parseTime(raw.State.StartedAt), FinishedAt: parseTime(raw.State.FinishedAt),
		Labels: raw.Config.Labels, ImageDigest: raw.Image, User: raw.Config.User,
	}
	if i := strings.LastIndexByte(raw.Config.Image, '@'); i >= 0 {
		info.ImageDigest = raw.Config.Image[i+1:]
	}
	for key, binds := range raw.NetworkSettings.Ports {
		if !strings.HasSuffix(key, "/tcp") {
			continue
		}
		for _, b := range binds {
			if p, err := strconv.Atoi(b.HostPort); err == nil && p > 0 {
				info.HostPort = p
			}
		}
	}
	return info, nil
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Year() < 2 {
		return time.Time{}
	}
	return t
}

// ListLabelled lists all containers (any state) carrying label ("key" or
// "key=value").
func (c *Client) ListLabelled(ctx context.Context, label string) ([]ContainerSummary, error) {
	f, _ := json.Marshal(map[string][]string{"label": {label}})
	q := url.Values{"all": {"true"}, "filters": {string(f)}}
	var raw []struct {
		ID     string            `json:"Id"`
		Names  []string          `json:"Names"`
		Image  string            `json:"Image"`
		State  string            `json:"State"`
		Labels map[string]string `json:"Labels"`
	}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodGet, path: containersPath + "json", query: q}, &raw, http.StatusOK); err != nil {
		return nil, err
	}
	out := make([]ContainerSummary, 0, len(raw))
	for _, r := range raw {
		out = append(out, ContainerSummary{ID: r.ID, Names: r.Names, Image: r.Image, State: r.State, Labels: r.Labels})
	}
	return out, nil
}

// Logs follows the container's stderr, and its stdout when stdout is set,
// from since. The stream is multiplexed (no TTY is allocated): read it with
// Demux. There is no deadline; cancel ctx or close the reader to stop.
func (c *Client) Logs(ctx context.Context, id string, since time.Time, stdout bool) (io.ReadCloser, error) {
	out := "0"
	if stdout {
		out = "1"
	}
	q := url.Values{"stdout": {out}, "stderr": {"1"}, "follow": {"1"}}
	if !since.IsZero() {
		q.Set("since", fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()))
	}
	resp, err := c.do(ctx, http.MethodGet, containerPath(id, "/logs"), q, nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		return nil, statusErr(resp, false)
	}
	return resp.Body, nil
}

// AttachedStream is an attached container's stdin and its demultiplexed
// stdout. Close ends both (idempotent); Stdout then reads an error, and it
// reads io.EOF once the container side ends the stream (the process exited).
type AttachedStream struct {
	Stdin  io.WriteCloser
	Stdout io.Reader
	Close  func() error
}

// stdinWriter writes to the hijacked connection; closing it closes the
// whole stream (the attach connection has no separate stdin half).
type stdinWriter struct {
	io.Writer
	close func() error
}

func (w stdinWriter) Close() error { return w.close() }

// Attach attaches to a running container's stdin and stdout (never stderr,
// which only the log follower reads): a hijacked POST
// /containers/{id}/attach?stream=1&stdin=1&stdout=1&stderr=0 upgraded to a
// raw stream. Only the handshake is bounded (apiTimeout or ctx); the stream
// itself lives until Close or until the daemon ends it. Closing it does not
// close the container's stdin (the container is created with StdinOnce
// false), so a later Attach reaches the same process.
func (c *Client) Attach(ctx context.Context, id string) (*AttachedStream, error) {
	rwc, err := c.attach(ctx, id, url.Values{"stream": {"1"}, "stdin": {"1"}, "stdout": {"1"}, "stderr": {"0"}})
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		err := Demux(rwc, func(stream string, b []byte) {
			if stream != "stdout" {
				return
			}
			if _, werr := pw.Write(b); werr != nil {
				_ = rwc.Close() // the reader is gone: end the attach
			}
		})
		_ = pw.CloseWithError(err) // nil: io.EOF for the reader
	}()
	var once sync.Once
	closeFn := func() error {
		var err error
		once.Do(func() {
			err = rwc.Close()
			_ = pr.Close()
		})
		return err
	}
	return &AttachedStream{Stdin: stdinWriter{Writer: rwc, close: closeFn}, Stdout: pr, Close: closeFn}, nil
}

// AttachStderr attaches to a container's stderr only (no stdin, no
// stdout): a hijacked POST /containers/{id}/attach?stream=1&stdin=0&stdout=0&stderr=1
// whose multiplexed stream reads with Demux. It is the log source of a
// container whose log driver is "none" (GET /logs has nothing to read
// there). On a container that is not running it waits for the process to
// start, so an attach made before a start misses nothing; the stream ends
// when the process stops. Only the handshake is bounded.
func (c *Client) AttachStderr(ctx context.Context, id string) (io.ReadCloser, error) {
	return c.attach(ctx, id, url.Values{"stream": {"1"}, "stdin": {"0"}, "stdout": {"0"}, "stderr": {"1"}})
}

// attach performs the hijacked attach handshake (bounded by apiTimeout or
// ctx) and returns the raw connection.
func (c *Client) attach(ctx context.Context, id string, q url.Values) (io.ReadWriteCloser, error) {
	hctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	hdr := http.Header{"Connection": {"Upgrade"}, "Upgrade": {"tcp"}}
	resp, err := c.do(hctx, http.MethodPost, containerPath(id, "/attach"), q, hdr, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer func() { _ = resp.Body.Close() }()
		return nil, statusErr(resp, false)
	}
	rwc, isRW := resp.Body.(io.ReadWriteCloser)
	if !isRW {
		_ = resp.Body.Close()
		return nil, fail(ReasonDaemonError)
	}
	return rwc, nil
}

// Demux splits a multiplexed Docker log stream into stdout/stderr chunks. It
// returns nil at a clean end of stream.
func Demux(r io.Reader, w func(stream string, b []byte)) error {
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		n := binary.BigEndian.Uint32(hdr[4:])
		if n > maxFrame {
			return errors.New("docker log frame too large")
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		stream := "stdout"
		if hdr[0] == 2 {
			stream = "stderr"
		}
		w(stream, buf)
	}
}

// Stats takes a one-shot reading. MemoryBytes is usage minus reclaimable
// page cache (inactive_file on cgroup v2, cache on v1).
func (c *Client) Stats(ctx context.Context, id string) (Stats, error) {
	var raw struct {
		CPU struct {
			Usage struct {
				Total uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
		} `json:"cpu_stats"`
		Mem struct {
			Usage uint64            `json:"usage"`
			Stats map[string]uint64 `json:"stats"`
		} `json:"memory_stats"`
	}
	q := url.Values{"stream": {"false"}, "one-shot": {"true"}}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodGet, path: containerPath(id, "/stats"), query: q}, &raw, http.StatusOK); err != nil {
		return Stats{}, err
	}
	mem := raw.Mem.Usage
	cache, has := raw.Mem.Stats["inactive_file"]
	if !has {
		cache = raw.Mem.Stats["cache"]
	}
	if cache < mem {
		mem -= cache
	}
	return Stats{CPUTotalNanos: raw.CPU.Usage.Total, MemoryBytes: mem}, nil
}

// containerdSnapshotter is the DriverStatus value of a daemon that uses the
// containerd image store.
const containerdSnapshotter = "io.containerd.snapshotter.v1"

// DaemonInfo is the part of GET /info the image store needs.
type DaemonInfo struct {
	// ContainerdStore: the daemon keeps images in the containerd image
	// store (the default of fresh Docker 29 installs); otherwise the
	// classic graph-driver store.
	ContainerdStore bool
	DockerRootDir   string
}

// Info reads the daemon's image store and data root (GET /info). The
// containerd store is recognised by a DriverStatus value of
// io.containerd.snapshotter.v1.
func (c *Client) Info(ctx context.Context) (DaemonInfo, error) {
	var raw struct {
		DockerRootDir string     `json:"DockerRootDir"`
		DriverStatus  [][]string `json:"DriverStatus"`
	}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodGet, path: "/info"}, &raw, http.StatusOK); err != nil {
		return DaemonInfo{}, err
	}
	info := DaemonInfo{DockerRootDir: raw.DockerRootDir}
	for _, pair := range raw.DriverStatus {
		for _, v := range pair {
			if v == containerdSnapshotter {
				info.ContainerdStore = true
			}
		}
	}
	return info, nil
}

// LoadImage streams tar (a docker-archive or an OCI layout) to
// POST /images/load?quiet=1 and reads the daemon's message stream to its
// end. The daemon can answer 200 and carry a failure only in that stream
// ({"errorDetail":…,"error":…}): such a message, or a stream that is not
// JSON, fails with image_load_failed. A failure is logged as one fixed line
// with the HTTP status and a reason class (http_error, stream_error,
// stream_unreadable, timeout); the daemon's words, which can carry paths,
// are neither logged nor returned. There is no deadline of its own: the
// caller bounds the load with ctx.
func (c *Client) LoadImage(ctx context.Context, tar io.Reader) error {
	resp, err := c.do(ctx, http.MethodPost, "/images/load", url.Values{"quiet": {"1"}}, nil, tar)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			logLoadFailure(0, "timeout")
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		logLoadFailure(resp.StatusCode, "http_error")
		return statusErr(resp, false)
	}
	return readLoadStream(ctx, resp)
}

// readLoadStream reads the message stream of an image load answer to its
// end (see LoadImage).
func readLoadStream(ctx context.Context, resp *http.Response) error {
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBody))
	for {
		var msg struct {
			Error       string          `json:"error"`
			ErrorDetail json.RawMessage `json:"errorDetail"`
		}
		err := dec.Decode(&msg)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return loadStreamUnreadable(ctx, resp.StatusCode)
		}
		if msg.Error != "" || (len(msg.ErrorDetail) > 0 && string(msg.ErrorDetail) != "null") {
			logLoadFailure(resp.StatusCode, "stream_error")
			return fail(ReasonImageLoadFailed)
		}
	}
}

// loadStreamUnreadable is the error of a load stream that could not be read
// (status is the HTTP status): the context's own error when it ended, else
// image_load_failed.
func loadStreamUnreadable(ctx context.Context, status int) error {
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			logLoadFailure(status, "timeout")
		}
		return ctx.Err()
	}
	logLoadFailure(status, "stream_unreadable")
	return fail(ReasonImageLoadFailed)
}

// logLoadFailure writes the one log line of a failed load: the HTTP status
// (0 when there was no answer) and the reason class, never daemon text.
func logLoadFailure(status int, reason string) {
	slog.Warn("docker: the image load failed", "http_status", status, "reason", reason)
}

// ImageInfo is the part of an image inspect the image store needs.
type ImageInfo struct {
	// ID is the image ID: the config digest in the classic store, the
	// manifest (or index) digest in the containerd store.
	ID string
	// ConfigDigest is the ID when the inspect answer shows a classic-store
	// image (graph driver data present, and no repo digest naming the ID),
	// and empty otherwise: the containerd store's inspect carries no config
	// digest, and its repo digests name the ID itself (Task 13 live runs).
	ConfigDigest string
	// RepoTags are the image's repository tags.
	RepoTags []string
}

// InspectImage inspects the image ref (a name, name:tag or ID) with
// GET /images/{ref}/json. An absent image is ReasonNotFound.
func (c *Client) InspectImage(ctx context.Context, ref string) (ImageInfo, error) {
	var raw struct {
		ID          string   `json:"Id"`
		RepoTags    []string `json:"RepoTags"`
		RepoDigests []string `json:"RepoDigests"`
		GraphDriver struct {
			Data map[string]string `json:"Data"`
		} `json:"GraphDriver"`
	}
	if err := c.getJSON(ctx, jsonRequest{method: http.MethodGet, path: "/images/" + ref + "/json"}, &raw, http.StatusOK); err != nil {
		return ImageInfo{}, err
	}
	info := ImageInfo{ID: raw.ID, RepoTags: raw.RepoTags}
	namesID := false
	for _, d := range raw.RepoDigests {
		if _, digest, ok := strings.Cut(d, "@"); ok && digest == raw.ID {
			namesID = true
		}
	}
	if len(raw.GraphDriver.Data) > 0 && !namesID {
		info.ConfigDigest = raw.ID
	}
	return info, nil
}

// RemoveImage removes an image by reference or id.
func (c *Client) RemoveImage(ctx context.Context, ref string) error {
	return c.call(ctx, apiTimeout, http.MethodDelete, "/images/"+ref, nil, false, http.StatusOK)
}
