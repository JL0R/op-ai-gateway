// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/areastore"
	"op-ai-server-agent/internal/areasync"
	"op-ai-server-agent/internal/transfer"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testAreaA  = "far_0123456789abcdef0123456789abcdef"
	testAreaB  = "far_fedcba9876543210fedcba9876543210"
	testAreaRW = "rw-secret-of-the-wlrt-area-test"
	testAreaRO = "ro-secret-of-the-wlrt-area-test"
)

var testDEK = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

// newAreaServer is the real storage listener code (internal/areastore)
// behind httptest, granting testAreaRW (rw) and testAreaRO (ro) on both
// test areas. Every journal append is recorded as "push" in fd's call log,
// so a test sees it in order with the Docker calls.
func newAreaServer(t *testing.T, fd *fakeDocker) *httptest.Server {
	t.Helper()
	srv, svc := newAreaListener(t, fd)
	svc.Apply(areaGrants())
	return srv
}

// newAreaListener is newAreaServer without any grant yet.
func newAreaListener(t *testing.T, fd *fakeDocker) (*httptest.Server, *areastore.Service) {
	t.Helper()
	svc := areastore.New(t.TempDir(), time.Now)
	t.Cleanup(func() { _ = svc.Close() })
	svc.SetHeartbeat(20 * time.Millisecond)
	h := svc.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/journal") && fd != nil {
			fd.mu.Lock()
			fd.record("push")
			fd.mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, svc
}

// areaGrants is the storage document granting the test keys on both areas.
func areaGrants() transfer.Document {
	var grants []transfer.AreaGrant
	for _, id := range []string{testAreaA, testAreaB} {
		g := transfer.AreaGrant{AreaID: id}
		for _, k := range []struct{ secret, access string }{{testAreaRW, "rw"}, {testAreaRO, "ro"}} {
			sum := sha256.Sum256([]byte(k.secret))
			g.Keys = append(g.Keys, transfer.AreaKey{SecretSHA256: hex.EncodeToString(sum[:]), Access: k.access})
		}
		grants = append(grants, g)
	}
	return transfer.Document{Storage: &transfer.StorageSection{Areas: grants}}
}

func testArea(srv *httptest.Server, id, root, access string) InstanceArea {
	secret := testAreaRW
	if access == areaAccessRO {
		secret = testAreaRO
	}
	return InstanceArea{
		Root: root, AreaID: id, Access: access, DEK: testDEK, Secret: secret,
		Targets: []AreaTarget{{BaseURL: srv.URL}}, Mode: areasync.ModeStartEnd,
		Writer: "agent 01234567", WorkspaceUID: 1000, WorkspaceGID: 1000,
	}
}

func encodeAreas(t *testing.T, areas []InstanceArea) string {
	t.Helper()
	b, err := json.Marshal(areas)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func (h *harness) ensureWithAreas(id, key string, areas []InstanceArea) instRes {
	h.t.Helper()
	ch := make(chan instRes, 1)
	go func() {
		addr, rel, err := h.r.EnsureInstance(context.Background(), id, key, map[string]string{"OP_SESSION_ID": "s1"}, areas)
		ch <- instRes{addr, rel, err}
	}()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		h.t.Fatal("EnsureInstance did not return")
		return instRes{}
	}
}

func areaHarness(t *testing.T, fd *fakeDocker, mut func(*Options)) (*harness, string) {
	t.Helper()
	dir := t.TempDir()
	h := newHarness(t, fd, func(o *Options) {
		o.AreasDir, o.AreaGrace = dir, time.Hour
		if mut != nil {
			mut(o)
		}
	})
	h.r.Apply(docOf(agentSpec("ag", 0)))
	return h, dir
}

func workDir(root, iid, area string) string { return filepath.Join(root, iid, area, "work") }

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func TestParseInstanceAreasBoundsAndRedaction(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	good := testArea(srv, testAreaA, "/me", "rw")
	if got, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{good})); !ok || len(got) != 1 || got[0].Secret != testAreaRW {
		t.Fatalf("a valid area was refused: %v %v", got, ok)
	}
	if got, ok := parseInstanceAreas(""); !ok || got != nil {
		t.Fatalf("an absent header: %v %v", got, ok)
	}
	bad := map[string]func(a *InstanceArea){
		"area id":         func(a *InstanceArea) { a.AreaID = "far_xyz" },
		"relative root":   func(a *InstanceArea) { a.Root = "me" },
		"unclean root":    func(a *InstanceArea) { a.Root = "/me/../etc" },
		"bare slash root": func(a *InstanceArea) { a.Root = "/" },
		"short dek":       func(a *InstanceArea) { a.DEK = base64.StdEncoding.EncodeToString([]byte("short")) },
		"access":          func(a *InstanceArea) { a.Access = "admin" },
		"no secret":       func(a *InstanceArea) { a.Secret = "" },
		"secret space":    func(a *InstanceArea) { a.Secret = "a b" },
		"mode":            func(a *InstanceArea) { a.Mode = "sometimes" },
		"no way":          func(a *InstanceArea) { a.Targets = nil },
		"tls mismatch":    func(a *InstanceArea) { a.Targets[0].TLS = true },
		"target path":     func(a *InstanceArea) { a.Targets[0].BaseURL += "/x" },
		"target userinfo": func(a *InstanceArea) { a.Targets[0].BaseURL = "http://u:p@127.0.0.1:1" },
		"relay url":       func(a *InstanceArea) { a.RelayURL = "https://elsewhere.example/relay" },
		"relay climbs":    func(a *InstanceArea) { a.RelayURL = "/api/../x" },
		"negative uid":    func(a *InstanceArea) { a.WorkspaceUID = -1 },
		"writer newline":  func(a *InstanceArea) { a.Writer = "agent\nx" },
	}
	for name, edit := range bad {
		a := good
		a.Targets = append([]AreaTarget(nil), good.Targets...)
		edit(&a)
		if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{a})); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	dupID := good
	dupID.Root = "/other"
	if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{good, dupID})); ok {
		t.Error("a duplicate area id was accepted")
	}
	dupRoot := good
	dupRoot.AreaID = testAreaB
	if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{good, dupRoot})); ok {
		t.Error("a duplicate root was accepted")
	}
	for name, h := range map[string]string{
		"not base64":    "%%%",
		"not an array":  base64.StdEncoding.EncodeToString([]byte(`{"root":"/me"}`)),
		"unknown field": base64.StdEncoding.EncodeToString([]byte(`[{"root":"/me","extra":1}]`)),
		"trailing data": base64.StdEncoding.EncodeToString([]byte(`[] []`)),
		"too big":       base64.StdEncoding.EncodeToString([]byte(`["` + strings.Repeat("x", maxInstanceAreasBytes) + `"]`)),
	} {
		if _, ok := parseInstanceAreas(h); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	many := make([]InstanceArea, maxInstanceAreas+1)
	for i := range many {
		many[i] = good
		many[i].AreaID = fmt.Sprintf("far_%032x", i)
		many[i].Root = fmt.Sprintf("/r%d", i)
	}
	if _, ok := parseInstanceAreas(encodeAreas(t, many)); ok {
		t.Error("more than maxInstanceAreas areas were accepted")
	}

	// The data key and the bearer never show in a formatted or logged area.
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("x", "area", good)
	for _, s := range []string{fmt.Sprint(good), fmt.Sprintf("%+v", good), fmt.Sprintf("%#v", good), fmt.Sprint([]InstanceArea{good}), logs.String()} {
		if strings.Contains(s, testAreaRW) || strings.Contains(s, testDEK) {
			t.Errorf("a secret leaked: %s", s)
		}
	}
}

func TestRouterInstanceAreasHeader(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	areas := []InstanceArea{testArea(srv, testAreaA, "/me", "rw")}
	envHdr := encodeEnv(t, map[string]string{"OP_SESSION_ID": "s1"})

	// An agent instance gets the decoded areas with its environment.
	fe := &fakeEnsurer{addr: "127.0.0.1:1", wtype: WorkloadTypeAgent, instErr: ErrInstanceEnvRequired}
	rs := routerServer(t, fe)
	upgrade := func(h map[string]string) map[string]string {
		h["Connection"], h["Upgrade"] = "Upgrade", stdioUpgradeToken
		return h
	}
	authedGet(t, rs.URL+"/c/abc/u/"+testInstanceKey+"/stdio", upgrade(map[string]string{HeaderInstanceEnv: envHdr, HeaderInstanceAreas: encodeAreas(t, areas)}))
	fe.instMu.Lock()
	got := fe.instArea[len(fe.instArea)-1]
	fe.instMu.Unlock()
	if len(got) != 1 || got[0].AreaID != testAreaA || got[0].Secret != testAreaRW {
		t.Fatalf("areas handed on: %v", got)
	}

	// A malformed header is refused when the instance must be created.
	resp := authedGet(t, rs.URL+"/c/abc/u/"+testInstanceKey+"/stdio", upgrade(map[string]string{HeaderInstanceEnv: envHdr, HeaderInstanceAreas: "%%%"}))
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusBadRequest || body["code"] != "router.bad_instance_areas" {
		t.Fatalf("malformed areas: status %d body %v", resp.StatusCode, body)
	}

	// An mcp instance takes no area but its volumes, and the header never
	// reaches its container.
	up := newRecordingUpstream(t)
	fm := &fakeEnsurer{addr: hostOf(up.Server), wtype: "mcp"}
	ms := routerServer(t, fm)
	hdr := encodeAreas(t, areas)
	authedGet(t, ms.URL+"/c/abc/u/"+testInstanceKey+"/mcp", map[string]string{HeaderInstanceEnv: envHdr, HeaderInstanceAreas: hdr})
	fm.instMu.Lock()
	mcpAreas := fm.instArea[len(fm.instArea)-1]
	fm.instMu.Unlock()
	if mcpAreas != nil {
		t.Errorf("an mcp instance got areas: %v", mcpAreas)
	}
	if v := up.last().Header.Get(HeaderInstanceAreas); v != "" {
		t.Error("X-OP-Instance-Areas reached the container")
	}
	vol := testVolume(rs, true).area()
	authedGet(t, ms.URL+"/c/abc/u/"+testInstanceKey+"/mcp", map[string]string{HeaderInstanceEnv: envHdr, HeaderInstanceAreas: encodeAreas(t, append(areas, vol))})
	fm.instMu.Lock()
	mcpAreas = fm.instArea[len(fm.instArea)-1]
	fm.instMu.Unlock()
	if len(mcpAreas) != 1 || mcpAreas[0].Kind != AreaKindVolume {
		t.Errorf("an mcp instance's areas: %v", mcpAreas)
	}
}

func TestPolicyRefusesForeignMountSource(t *testing.T) {
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	created := filepath.Join(dir, "i", testAreaA, "work")
	uncreated := filepath.Join(dir, "i", testAreaB, "work")
	for _, p := range []string{created, uncreated} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.r.areas.addCreated(created)
	bind := func(src, target string) []docker.Mount {
		return []docker.Mount{{Type: docker.MountTypeBind, Source: src, Target: target}}
	}
	if err := h.r.policyMounts(bind(created, "/workspace/me")); err != nil {
		t.Fatalf("a created working tree was refused: %v", err)
	}
	if err := h.r.policyMounts(nil); err != nil {
		t.Fatalf("no mounts: %v", err)
	}
	for name, m := range map[string][]docker.Mount{
		"host path":         bind("/etc", "/workspace/me"),
		"uncreated":         bind(uncreated, "/workspace/me"),
		"the areas dir":     bind(dir, "/workspace/me"),
		"climbing":          bind(created+"/../../..", "/workspace/me"),
		"not a bind":        {{Type: "volume", Source: created, Target: "/workspace/me"}},
		"target outside":    bind(created, "/etc"),
		"target workspace":  bind(created, "/workspace"),
		"target climbs":     bind(created, "/workspace/../etc"),
		"one bad among two": append(bind(created, "/workspace/me"), bind("/etc", "/workspace/x")...),
	} {
		if err := h.r.policyMounts(m); reasonOf(err) != ReasonMountRefused {
			t.Errorf("%s: %v", name, err)
		}
	}
	none := newHarness(t, newFakeDocker(), nil)
	if err := none.r.policyMounts(bind(created, "/workspace/me")); reasonOf(err) != ReasonMountRefused {
		t.Errorf("without an areas dir: %v", err)
	}

	// In the start pipeline a refused mount stops the start before Docker
	// is asked to create anything.
	srv := newAreaServer(t, nil)
	for name, src := range map[string]string{"host path": "/etc", "uncreated": uncreated} {
		fd := newFakeDocker()
		h, _ := areaHarness(t, fd, func(o *Options) {
			o.areaMounts = func(ms []docker.Mount) []docker.Mount {
				out := append([]docker.Mount(nil), ms...)
				out[0].Source = src
				return out
			}
		})
		res := h.ensureWithAreas("ag", ikey(1), []InstanceArea{testArea(srv, testAreaA, "/me", "rw")})
		if res.err == nil {
			res.release()
			t.Fatalf("%s: the instance started", name)
		}
		h.settled()
		if got := fd.callsWith("create "); len(got) != 0 {
			t.Errorf("%s: Docker was asked to create: %v", name, fd.allCalls())
		}
	}
}

func TestAreaMountsOfAnInstance(t *testing.T) {
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	srv := newAreaServer(t, nil)
	key := ikey(1)
	iid := InstanceID("ag", key)
	areas := []InstanceArea{
		testArea(srv, testAreaB, "/me/groups/g", "ro"),
		testArea(srv, testAreaA, "/me", "rw"),
	}
	res := h.ensureWithAreas("ag", key, areas)
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.release()
	c := fd.byName("op-wl-ag-u-" + key)
	if c == nil {
		t.Fatalf("no container: %v", fd.allCalls())
	}
	want := []docker.Mount{
		{Type: docker.MountTypeBind, Source: workDir(dir, iid, testAreaA), Target: "/workspace/me"},
		{Type: docker.MountTypeBind, Source: workDir(dir, iid, testAreaB), Target: "/workspace/me/groups/g", ReadOnly: true},
	}
	if len(c.mounts) != 2 || c.mounts[0] != want[0] || c.mounts[1] != want[1] {
		t.Fatalf("mounts %+v, want %+v", c.mounts, want)
	}
	for _, e := range c.env {
		if strings.Contains(e, testAreaRW) || strings.Contains(e, testAreaRO) || strings.Contains(e, testDEK) {
			t.Errorf("an area secret reached the environment: %s", e)
		}
	}
}

func TestStopPushesBeforeRemove(t *testing.T) {
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	srv := newAreaServer(t, fd)
	key := ikey(1)
	iid := InstanceID("ag", key)
	res := h.ensureWithAreas("ag", key, []InstanceArea{testArea(srv, testAreaA, "/me", "rw")})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	// The agent in the container writes into its workspace.
	if err := os.WriteFile(filepath.Join(workDir(dir, iid, testAreaA), "notes.txt"), []byte("written by the agent"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range fd.allCalls() {
		switch {
		case strings.HasPrefix(c, "stop "):
			order = append(order, "stop")
		case c == "push":
			order = append(order, "push")
		case strings.HasPrefix(c, "remove "):
			order = append(order, "remove")
		}
	}
	if strings.Join(order, ",") != "stop,push,remove" {
		t.Fatalf("order %v (calls %v)", order, fd.allCalls())
	}
}

func TestWorkingCopyKeptForGraceThenDeleted(t *testing.T) {
	srv := newAreaServer(t, nil)
	key := ikey(1)
	iid := InstanceID("ag", key)
	areas := []InstanceArea{testArea(srv, testAreaA, "/me", "rw")}

	t.Run("deleted after the grace period", func(t *testing.T) {
		fd := newFakeDocker()
		h, dir := areaHarness(t, fd, nil)
		res := h.ensureWithAreas("ag", key, areas)
		if res.err != nil {
			t.Fatal(res.err)
		}
		res.release()
		if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
			t.Fatal(err)
		}
		h.waitInstanceGone("ag", key)
		h.adv(59 * time.Minute)
		h.settled()
		if !exists(workDir(dir, iid, testAreaA)) {
			t.Fatal("the working copy is gone before the grace period ended")
		}
		h.adv(2 * time.Minute)
		h.waitFor("working copy deleted", func() bool { return !exists(filepath.Join(dir, iid)) })
		if h.r.areas.isCreated(workDir(dir, iid, testAreaA)) {
			t.Error("a deleted working tree is still allowed as a mount source")
		}
	})

	t.Run("kept when the same instance comes back", func(t *testing.T) {
		fd := newFakeDocker()
		h, dir := areaHarness(t, fd, nil)
		res := h.ensureWithAreas("ag", key, areas)
		if res.err != nil {
			t.Fatal(res.err)
		}
		res.release()
		marker := filepath.Join(dir, iid, testAreaA, "marker")
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
			t.Fatal(err)
		}
		h.waitInstanceGone("ag", key)
		h.adv(30 * time.Minute)
		res = h.ensureWithAreas("ag", key, areas)
		if res.err != nil {
			t.Fatal(res.err)
		}
		defer res.release() // held: the instance does not idle out
		h.adv(31 * time.Minute)
		h.settled()
		if !exists(marker) {
			t.Fatal("the working copy of a returned instance was deleted")
		}
	})

	t.Run("leftovers of a previous process get the grace period", func(t *testing.T) {
		dir := t.TempDir()
		left := filepath.Join(dir, iid, testAreaA, "work")
		// A real container id carries an underscore; a single-instance
		// container's own directory holds its volumes.
		real := filepath.Join(dir, "ctr_0123456789abcdef0123456789abcdef-u-"+testInstanceKey, testAreaA, "work")
		single := filepath.Join(dir, "ctr_0123456789abcdef0123456789abcdef", testAreaB, "vol")
		foreign := filepath.Join(dir, "not-an-instance")
		notAreas := filepath.Join(dir, "looks-like-one", "data")
		for _, p := range []string{left, real, single, foreign, notAreas} {
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		h := newHarness(t, newFakeDocker(), func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
		h.r.call(func() { /* New posted the grace timers: let them start now */ })
		h.adv(59 * time.Minute)
		h.settled()
		if !exists(left) {
			t.Fatal("a leftover was deleted before the grace period ended")
		}
		h.adv(2 * time.Minute)
		h.waitFor("leftover deleted", func() bool {
			return !exists(filepath.Join(dir, iid)) && !exists(filepath.Dir(filepath.Dir(real))) && !exists(filepath.Dir(filepath.Dir(single)))
		})
		if !exists(foreign) || !exists(notAreas) {
			t.Error("a directory that is no instance's was deleted")
		}
	})
}

func TestAreaPullFailureFailsTheStart(t *testing.T) {
	prev := areaPullWindow
	areaPullWindow = 300 * time.Millisecond
	t.Cleanup(func() { areaPullWindow = prev })
	fd := newFakeDocker()
	h, _ := areaHarness(t, fd, nil)
	srv := newAreaServer(t, nil)
	a := testArea(srv, testAreaA, "/me", "rw")
	a.Secret = "not-granted-anywhere"
	res := h.ensureWithAreas("ag", ikey(1), []InstanceArea{a})
	if res.err == nil {
		res.release()
		t.Fatal("the instance started without its area")
	}
	if !errors.Is(res.err, ErrStartTimeout) {
		t.Errorf("err %v", res.err)
	}
	h.settled()
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Errorf("Docker was asked to create: %v", fd.allCalls())
	}
}

// TestAreaFirstPullWaitsForTheGrant: the gateway mints the session's key just
// before the start; the storage server learns it with its next document. The
// first pull retries meanwhile instead of failing the start.
func TestAreaFirstPullWaitsForTheGrant(t *testing.T) {
	fd := newFakeDocker()
	h, _ := areaHarness(t, fd, nil)
	srv, svc := newAreaListener(t, nil)
	go func() {
		time.Sleep(400 * time.Millisecond)
		svc.Apply(areaGrants())
	}()
	res := h.ensureWithAreas("ag", ikey(1), []InstanceArea{testArea(srv, testAreaA, "/me", "rw")})
	if res.err != nil {
		t.Fatalf("the start failed while the grant was on its way: %v", res.err)
	}
	res.release()
}
