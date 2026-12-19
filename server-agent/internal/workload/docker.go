package workload

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt/docker"
	"syscall"
	"time"
	"unicode"
)

const (
	dockerTimeout = 3 * time.Second
	maxDockerBody = 1 << 20
	maxVersionLen = 64
)

func (p *Prober) probeDocker(ctx context.Context) *sample.WorkloadKindCaps {
	k := &sample.WorkloadKindCaps{Allowed: true}
	if p.o.GOOS == "windows" {
		k.Reason = ReasonUnsupportedOS
		return k
	}
	if _, err := p.o.Stat(p.o.DockerSocket); err != nil {
		switch {
		case isNoAccess(err):
			k.Reason = ReasonDockerNoAccess
		case errors.Is(err, fs.ErrNotExist):
			k.Reason = ReasonDockerSocketMissing
		default:
			k.Reason = ReasonDockerUnreachable
		}
		return k
	}
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	client := p.dockerClient()
	defer client.CloseIdleConnections()
	var ver struct {
		Version       string `json:"Version"`
		APIVersion    string `json:"ApiVersion"`
		MinAPIVersion string `json:"MinAPIVersion"`
	}
	if err := getJSON(ctx, client, "http://docker/version", &ver); err != nil {
		k.Reason = dockerReason(err)
		return k
	}
	k.Version = sanitizeVersion(ver.Version)
	// The runtime's client would refuse this engine: report it unusable. An
	// engine that reports no API version is left to the client's own
	// negotiation.
	if ver.APIVersion != "" {
		if _, err := docker.NegotiateAPIVersion(ver.APIVersion, ver.MinAPIVersion); err != nil {
			k.Reason = ReasonDockerAPIUnsupported
			return k
		}
	}
	k.Available = true
	var info struct {
		SecurityOptions []string `json:"SecurityOptions"`
	}
	// /info only refines the result; a failure leaves Rootless false.
	if err := getJSON(ctx, client, "http://docker/info", &info); err == nil {
		for _, o := range info.SecurityOptions {
			if o == "name=rootless" {
				k.Rootless = true
			}
		}
	}
	return k
}

func dockerReason(err error) string {
	if isNoAccess(err) {
		return ReasonDockerNoAccess
	}
	return ReasonDockerUnreachable
}

func isNoAccess(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}

// dockerClient mirrors the collector's local client: always dials the socket,
// no proxy, no redirects, short timeout.
func (p *Prober) dockerClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return p.o.Dial(ctx, "unix", p.o.DockerSocket)
	}
	return &http.Client{
		Timeout:       dockerTimeout,
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func getJSON(ctx context.Context, c *http.Client, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errors.New("unexpected status")
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxDockerBody)).Decode(out)
}

// sanitizeVersion makes a probe's version text safe for the gateway, which
// rejects the whole workload block for a non-printable rune or more than
// maxVersionLen runes: it drops non-printable runes and cuts on a rune
// boundary.
func sanitizeVersion(s string) string {
	out := make([]rune, 0, min(len(s), maxVersionLen))
	for _, r := range s {
		if !unicode.IsPrint(r) {
			continue
		}
		if len(out) == maxVersionLen {
			break
		}
		out = append(out, r)
	}
	return string(out)
}
