package agent

import (
	"context"
	"encoding/json"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/sample"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubWorkload struct{ caps *sample.WorkloadCaps }

func (s stubWorkload) Caps(context.Context) *sample.WorkloadCaps { return s.caps }

func TestSampleCarriesWorkloadBlock(t *testing.T) {
	poster := &flakyPoster{}
	want := &sample.WorkloadCaps{Docker: &sample.WorkloadKindCaps{Allowed: true, Available: true}}
	a := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster, Workload: stubWorkload{caps: want}})
	a.collectOnce(context.Background())
	if s := poster.samples[0]; s.Workload == nil || s.Workload.Docker == nil || !s.Workload.Docker.Allowed {
		t.Fatalf("workload block = %+v, want docker allowed", s.Workload)
	}
}

func TestSampleWithoutWorkloadOmitsBlock(t *testing.T) {
	poster := &flakyPoster{}
	a := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster})
	a.collectOnce(context.Background())
	if s := poster.samples[0]; s.Workload != nil {
		t.Fatalf("workload block = %+v without an opt-in, want nil", s.Workload)
	}
	// A hook whose prober reports nothing (no opt-in) also omits the block.
	b := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster, Workload: stubWorkload{}})
	b.collectOnce(context.Background())
	if s := poster.samples[len(poster.samples)-1]; s.Workload != nil {
		t.Fatalf("workload block = %+v, want nil", s.Workload)
	}
}

// imageRuntime is a workload runtime with the image side: its image status,
// the image store's re-verification and Docker's data root. calls records
// the order of the re-verification and the status read; left is the time
// the re-verification's ctx had left.
type imageRuntime struct {
	workloadLogRuntime
	root string

	imu   sync.Mutex
	calls []string
	left  time.Duration
}

func (r *imageRuntime) ReverifyImages(ctx context.Context) {
	r.imu.Lock()
	defer r.imu.Unlock()
	r.calls = append(r.calls, "reverify")
	if d, ok := ctx.Deadline(); ok {
		r.left = time.Until(d)
	}
}

func (r *imageRuntime) ImageStatus() *sample.WorkloadImages {
	r.imu.Lock()
	defer r.imu.Unlock()
	r.calls = append(r.calls, "status")
	return &sample.WorkloadImages{
		Entries: []sample.WorkloadImageEntry{{Image: "op-images.invalid/agent-codex@sha256:" + strings.Repeat("a", 64), State: "present"}},
		Store:   "classic",
	}
}

func (r *imageRuntime) DockerRootDir() string { return r.root }

// TestSampleCarriesWorkloadImages: a runtime with an image status puts it
// in the workload block; one without it leaves no images key.
func TestSampleCarriesWorkloadImages(t *testing.T) {
	poster := &flakyPoster{}
	a := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster, WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: &imageRuntime{}})
	a.collectOnce(context.Background())
	s := poster.samples[0]
	if s.Workload == nil || s.Workload.Images == nil || s.Workload.Images.Store != "classic" || len(s.Workload.Images.Entries) != 1 {
		t.Fatalf("workload block = %+v, want the image status", s.Workload)
	}

	b := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster, WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: &workloadLogRuntime{}})
	b.collectOnce(context.Background())
	s = poster.samples[len(poster.samples)-1]
	if s.Workload == nil || s.Workload.Images != nil {
		t.Fatalf("workload block = %+v, want no images", s.Workload)
	}
	raw, err := json.Marshal(s.Workload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"images"`) {
		t.Errorf("workload block %s carries an images key", raw)
	}
}

// TestSampleReverifiesImages (Review Focus 6): every sample re-verifies the
// image store before it reads the image status, bounded by the sample
// interval, so an image pruned by hand reads missing in the next sample.
func TestSampleReverifiesImages(t *testing.T) {
	poster := &flakyPoster{}
	rt := &imageRuntime{}
	a := NewFromDeps(config.Config{Interval: 7 * time.Second}, Deps{Poster: poster, WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: rt})
	a.collectOnce(context.Background())
	a.collectOnce(context.Background())
	rt.imu.Lock()
	defer rt.imu.Unlock()
	if want := []string{"reverify", "status", "reverify", "status"}; !slices.Equal(rt.calls, want) {
		t.Fatalf("calls %v, want %v", rt.calls, want)
	}
	if rt.left <= 0 || rt.left > 7*time.Second {
		t.Errorf("the re-verification had %v left, want at most the 7s interval", rt.left)
	}
}

// TestSampleCarriesDockerRootDisk: Docker's data root joins the disk
// telemetry as docker_root when the runtime names one, next to the
// configured directories; without one only those are asked for.
func TestSampleCarriesDockerRootDisk(t *testing.T) {
	d := &fakeDisks{}
	poster := &flakyPoster{}
	rt := &imageRuntime{root: t.TempDir()}
	cfg := config.Config{Interval: time.Hour, WorkloadImageDir: "/srv/images"}
	a := NewFromDeps(cfg, Deps{Poster: poster, Disks: d, WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: rt})
	a.collectOnce(context.Background())
	want := []sample.DiskDir{{Kind: sample.DiskKindWorkloadImages, Path: "/srv/images"}, {Kind: sample.DiskKindDockerRoot, Path: rt.root}}
	if !slices.Equal(d.got, want) {
		t.Fatalf("disk dirs %+v, want %+v", d.got, want)
	}

	// No root, or one this host cannot read (Docker Desktop's lies inside
	// its VM): only the configured directories.
	for _, root := range []string{"", filepath.Join(t.TempDir(), "absent")} {
		rt.root = root
		a.collectOnce(context.Background())
		if want := want[:1]; !slices.Equal(d.got, want) {
			t.Fatalf("disk dirs with Docker root %q: %+v, want %+v", root, d.got, want)
		}
	}
	// Docker's root alone is a disk too.
	rt.root = t.TempDir()
	d.got = nil
	c := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster, Disks: d, WorkloadDocs: &fakeWorkloadSource{}, WorkloadRuntime: rt})
	c.collectOnce(context.Background())
	if want := []sample.DiskDir{{Kind: sample.DiskKindDockerRoot, Path: rt.root}}; !slices.Equal(d.got, want) {
		t.Fatalf("disk dirs %+v, want %+v", d.got, want)
	}
}
