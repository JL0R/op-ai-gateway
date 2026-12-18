package agent

import (
	"context"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/sample"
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
