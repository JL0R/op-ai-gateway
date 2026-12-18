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
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	apiPrefix    = "/v1.41"
	maxJSONBody  = 1 << 20
	maxFrame     = 16 << 20
	apiTimeout   = 10 * time.Second
	pullTimeout  = 10 * time.Minute
	stopSlack    = 10 * time.Second
	errPeekBytes = 4096
)

// NetworkPrefix is the mandatory prefix of the per-container networks the
// agent creates; Create refuses any other network mode.
const NetworkPrefix = "op-wl-"

// Reason classes carried by *Error.
const (
	ReasonUnreachable       = "docker_unreachable"
	ReasonNoAccess          = "docker_no_access"
	ReasonImagePullFailed   = "image_pull_failed"
	ReasonLimitsUnsupported = "limits_unsupported"
	ReasonNotFound          = "not_found"
	ReasonDaemonError       = "docker_error"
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
type CreateConfig struct {
	Image        string              `json:"Image"`
	Cmd          []string            `json:"Cmd,omitempty"`
	Env          []string            `json:"Env,omitempty"`
	Labels       map[string]string   `json:"Labels,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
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

// do sends one request and returns the response; transport failures are
// classified, ctx errors pass through.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, hdr http.Header, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fail(ReasonDaemonError)
		}
		rd = bytes.NewReader(b)
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: apiPrefix + path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, fail(ReasonDaemonError)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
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
		if ReasonOf(err) == ReasonUnreachable || ReasonOf(err) == ReasonNoAccess || ctx.Err() != nil {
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
		Labels: raw.Config.Labels, ImageDigest: raw.Image,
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

// Logs follows the container's stdout and stderr from since. The stream is
// multiplexed (no TTY is allocated): read it with Demux. There is no
// deadline; cancel ctx or close the reader to stop.
func (c *Client) Logs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {"1"}}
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

// RemoveImage removes an image by reference or id.
func (c *Client) RemoveImage(ctx context.Context, ref string) error {
	return c.call(ctx, apiTimeout, http.MethodDelete, "/images/"+ref, nil, false, http.StatusOK)
}
