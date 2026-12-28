// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build kvm_e2e && linux

package vm_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// probeSource is the one binary of the e2e images (/e2e). "http <port>"
// serves GET / (200 "ok") and GET /probe?a=<op>&a=<arg>...; "stdio" answers
// every stdin line with "echo <nonce> <line>" (the nonce is new on every
// process start); "probe <op> <args...>" runs one probe and exits 0 when it
// holds, 1 otherwise. Both servers exit 0 on SIGTERM.
//
// The probes run inside the guest's workload root:
//   - dial <addr>: a TCP connection opens within 3 s;
//   - resolve <name>: the name resolves through the guest's resolv.conf;
//   - absent <path> / present <path>;
//   - write <path> <bytes>: a file of the pattern bytes, closed, not synced;
//   - rootro: the rootfs disk (/dev/vda) is read-only to the guest kernel
//     and a write to it fails.
const probeSource = `package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var nonce = strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.Itoa(os.Getpid())

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "http":
		serveHTTP(os.Args[2])
	case "stdio":
		serveStdio()
	case "probe":
		msg, err := probe(os.Args[2:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(msg)
	default:
		os.Exit(2)
	}
}

func onSIGTERM(f func()) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	go func() { <-sig; f() }()
}

func serveHTTP(port string) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	mux.HandleFunc("GET /probe", func(w http.ResponseWriter, r *http.Request) {
		msg, err := probe(r.URL.Query()["a"])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, msg)
	})
	srv := &http.Server{Addr: ":" + port, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan struct{})
	onSIGTERM(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		close(done)
	})
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	<-done
}

func serveStdio() {
	onSIGTERM(func() { os.Exit(0) })
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		fmt.Fprintf(os.Stdout, "echo %s %s\n", nonce, sc.Text())
	}
}

func probe(a []string) (string, error) {
	if len(a) == 0 {
		return "", errors.New("no probe")
	}
	arg := func(i int) string {
		if i < len(a) {
			return a[i]
		}
		return ""
	}
	switch a[0] {
	case "dial":
		c, err := net.DialTimeout("tcp4", arg(1), 3*time.Second)
		if err != nil {
			return "", err
		}
		_ = c.Close()
		return "connected", nil
	case "resolve":
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		addrs, err := net.DefaultResolver.LookupHost(ctx, arg(1))
		if err != nil {
			return "", err
		}
		return strings.Join(addrs, " "), nil
	case "absent":
		if _, err := os.Lstat(arg(1)); !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%s: not absent (%v)", arg(1), err)
		}
		return "absent", nil
	case "present":
		if _, err := os.Lstat(arg(1)); err != nil {
			return "", err
		}
		return "present", nil
	case "write":
		n, err := strconv.Atoi(arg(2))
		if err != nil {
			return "", err
		}
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i % 251)
		}
		return "written", os.WriteFile(arg(1), b, 0o644)
	case "rootro":
		ro, err := os.ReadFile("/sys/block/vda/ro")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(string(ro)) != "1" {
			return "", fmt.Errorf("/sys/block/vda/ro is %q", strings.TrimSpace(string(ro)))
		}
		f, err := os.OpenFile("/dev/vda", os.O_RDWR, 0)
		if err != nil {
			return "read-only (open: " + err.Error() + ")", nil
		}
		defer f.Close()
		// The first sector written back unchanged: even a write that went
		// through would change nothing.
		buf := make([]byte, 512)
		if _, err := f.ReadAt(buf, 0); err != nil {
			return "", err
		}
		_, werr := f.WriteAt(buf, 0)
		if werr == nil {
			werr = f.Sync()
		}
		if werr == nil {
			return "", errors.New("a write to /dev/vda succeeded")
		}
		return "read-only (write: " + werr.Error() + ")", nil
	}
	return "", fmt.Errorf("unknown probe %q", a[0])
}
`

// probePattern is the content the "write" probe writes: byte i is i % 251.
func probePattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// buildProbe compiles probeSource as a static linux/GOARCH binary.
func buildProbe(t *testing.T) []byte {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the e2e image needs the go tool on PATH: %v", err)
	}
	src := t.TempDir()
	for name, body := range map[string]string{"go.mod": "module e2eprobe\n\ngo 1.22\n", "main.go": probeSource} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(src, "e2e")
	cmd := exec.Command(goBin, "build", "-trimpath", "-ldflags=-s -w", "-o", out, ".")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH, "GOWORK=off", "GOFLAGS=-mod=mod")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the e2e probe: %v\n%s", err, b)
	}
	bin, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

// layerFile is one entry of a layer tar: a directory when Name ends in
// "/", else a regular file.
type layerFile struct {
	Name string
	Mode int64
	Body []byte
}

// gzipLayer is files as a gzip-compressed layer tar.
func gzipLayer(t *testing.T, files ...layerFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	mtime := time.Unix(1700000000, 0)
	for _, f := range files {
		h := &tar.Header{Name: f.Name, Mode: f.Mode, ModTime: mtime, Typeflag: tar.TypeReg, Size: int64(len(f.Body))}
		if strings.HasSuffix(f.Name, "/") {
			h.Typeflag, h.Size = tar.TypeDir, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(f.Body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// baseLayer is the probe binary at /e2e with a minimal /etc (root in
// passwd and group) plus extra.
func baseLayer(t *testing.T, probe []byte, extra ...layerFile) []byte {
	t.Helper()
	files := []layerFile{
		{Name: "e2e", Mode: 0o755, Body: probe},
		{Name: "etc/", Mode: 0o755},
		{Name: "etc/passwd", Mode: 0o644, Body: []byte("root:x:0:0:root:/:/e2e\n")},
		{Name: "etc/group", Mode: 0o644, Body: []byte("root:x:0:\n")},
		{Name: "tmp/", Mode: 0o1777},
	}
	return gzipLayer(t, append(files, extra...)...)
}

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// testRegistry is an in-process OCI distribution registry on 127.0.0.1:
// plain http, which the puller takes for a loopback registry only. It
// answers manifest and blob GETs by digest for any repository.
type testRegistry struct {
	srv *httptest.Server

	mu    sync.Mutex
	blobs map[string][]byte // manifests too, by digest
	types map[string]string // manifest media types, by digest
}

func newTestRegistry(t *testing.T) *testRegistry {
	t.Helper()
	r := &testRegistry{blobs: map[string][]byte{}, types: map[string]string{}}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *testRegistry) serve(w http.ResponseWriter, req *http.Request) {
	digest := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	isManifest := strings.Contains(req.URL.Path, "/manifests/")
	if req.Method != http.MethodGet || !strings.HasPrefix(req.URL.Path, "/v2/") {
		http.NotFound(w, req)
		return
	}
	r.mu.Lock()
	body, ok := r.blobs[digest]
	mt := r.types[digest]
	r.mu.Unlock()
	if !ok || isManifest != (mt != "") {
		http.NotFound(w, req)
		return
	}
	if isManifest {
		w.Header().Set("Content-Type", mt)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	_, _ = w.Write(body)
}

// push stores an image of layers (gzip layer tars, bottom first) with
// entrypoint /e2e and cmd, and returns its digest-pinned reference.
func (r *testRegistry) push(t *testing.T, repo string, cmd []string, layers ...[]byte) string {
	t.Helper()
	type desc struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int    `json:"size"`
	}
	var diffIDs []string
	var layerDescs []desc
	for _, l := range layers {
		zr, err := gzip.NewReader(bytes.NewReader(l))
		if err != nil {
			t.Fatal(err)
		}
		var raw bytes.Buffer
		if _, err := raw.ReadFrom(zr); err != nil {
			t.Fatal(err)
		}
		diffIDs = append(diffIDs, sha256Digest(raw.Bytes()))
		layerDescs = append(layerDescs, desc{MediaType: "application/vnd.oci.image.layer.v1.tar+gzip", Digest: sha256Digest(l), Size: len(l)})
	}
	config, err := json.Marshal(map[string]any{
		"architecture": runtime.GOARCH,
		"os":           "linux",
		"config":       map[string]any{"Entrypoint": []string{"/e2e"}, "Cmd": cmd},
		"rootfs":       map[string]any{"type": "layers", "diff_ids": diffIDs},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        desc{MediaType: "application/vnd.oci.image.config.v1+json", Digest: sha256Digest(config), Size: len(config)},
		"layers":        layerDescs,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobs[sha256Digest(config)] = config
	for i, l := range layers {
		r.blobs[layerDescs[i].Digest] = l
	}
	md := sha256Digest(manifest)
	r.blobs[md], r.types[md] = manifest, "application/vnd.oci.image.manifest.v1+json"
	return strings.TrimPrefix(r.srv.URL, "http://") + "/" + repo + "@" + md
}
