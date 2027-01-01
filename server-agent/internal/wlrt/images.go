// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt/docker"
	"slices"
	"strings"
)

// ImageStore is the runtime's view of the image store (wlrt/images.Store):
// the storage-delivered images the agent imported, by reference
// (op-images.invalid/<name>@<index digest>).
type ImageStore interface {
	// DockerImage returns the Docker image ID of ref when the store holds
	// it in Docker.
	DockerImage(ref string) (imageID string, ok bool)
	// Collect removes every image the store imported that keep does not
	// name. It may take the installer's lock and ask the model runtime for
	// the binaries in use, so it runs off the owner (collectImages).
	Collect(ctx context.Context, keep []string)
	// Status returns one entry per distinct reference of refs, sorted.
	Status(refs []string) []sample.WorkloadImageEntry
	// StoreKind is the daemon's Docker image store ("classic",
	// "containerd"; "" without Docker).
	StoreKind() string
}

// verdictDigest completes an image name to a reference for its allowlist
// verdict: the allowlist matches repositories, never digests.
var verdictDigest = "sha256:" + strings.Repeat("0", 64)

// isDelivered reports whether image is on the reserved registry host of
// storage-delivered images: it is never pulled, whatever follows the host.
func isDelivered(image string) bool {
	return strings.HasPrefix(image, ociimage.RegistryHost+"/")
}

// ImageStatus is the image part of the workload sample: one entry per
// storage-delivered reference the host keeps (imageKeep), the allowlist
// verdict per image name (the document's ImageNames and the names of those
// references; the allowlist itself is never reported), and the Docker image
// store. nil without an image store.
func (r *Runtime) ImageStatus() *sample.WorkloadImages {
	st := r.o.Images
	if st == nil {
		return nil
	}
	var keep, names []string
	r.call(func() { keep, names = r.imageKeep(), slices.Clone(r.imageNames) })
	var refs []string
	for _, ref := range keep {
		if name, _, ok := ociimage.ParseImageRef(ref); ok {
			refs = append(refs, ref)
			names = append(names, name)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	verdicts := make([]sample.WorkloadImageVerdict, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		ok, _ := ImagePermitted(ociimage.ImageRef(name, verdictDigest), r.o.AllowedImages, r.o.AllowGatewayImages)
		verdicts = append(verdicts, sample.WorkloadImageVerdict{Name: name, Allowed: ok})
	}
	return &sample.WorkloadImages{Entries: st.Status(refs), Verdicts: verdicts, Store: st.StoreKind()}
}

// imageKeep is every image the host must keep: each current spec's, each
// image a container is held with (running, or being stopped), and each of
// the document's held images; sorted and unique.
func (r *Runtime) imageKeep() []string {
	keep := make([]string, 0, len(r.ctrs)+len(r.heldImages))
	for _, c := range r.ctrs {
		if !c.removed && c.spec.Image != "" {
			keep = append(keep, c.spec.Image)
		}
		if c.runningImage != "" {
			keep = append(keep, c.runningImage)
		}
	}
	for _, h := range r.heldImages {
		if h.Image != "" {
			keep = append(keep, h.Image)
		}
	}
	slices.Sort(keep)
	return slices.Compact(keep)
}

// collectImages runs the image store's collection with imageKeep, off the
// owner: it may wait for the installer's lock and the model runtime, never
// for this runtime. A start of a delivered image that begins meanwhile
// waits for it (startJob.storeGC). One runs at a time; asked again
// meanwhile, it runs once more afterwards with the then current keep set.
// Nothing runs before the first Apply: until then the runtime knows no
// held images.
func (r *Runtime) collectImages() {
	st := r.o.Images
	if st == nil || !r.applied {
		return
	}
	if r.storeGC != nil {
		r.storeGCAgain = true
		return
	}
	keep := r.imageKeep()
	done := make(chan struct{})
	r.storeGC = done
	r.goDocker(func(ctx context.Context) func() {
		st.Collect(ctx, keep)
		close(done)
		return func() {
			r.storeGC = nil
			if r.storeGCAgain {
				r.storeGCAgain = false
				r.collectImages()
			}
		}
	})
}

// createDelivered creates the container of a storage-delivered image by
// the Docker image ID the store holds. It never pulls: an image the store
// does not hold, or one Docker lost since, is image_not_delivered (the
// gateway copies it again).
func createDelivered(ctx context.Context, d backend, job startJob, cfg docker.CreateConfig) (string, error) {
	var id string
	ok := false
	if job.images != nil {
		id, ok = job.images.DockerImage(job.image)
	}
	if !ok {
		return "", startRefusal{reason: ReasonImageNotDelivered}
	}
	cfg.Image = id
	dockerID, err := d.Create(ctx, job.network, cfg)
	if docker.ReasonOf(err) == docker.ReasonNotFound {
		return "", startRefusal{reason: ReasonImageNotDelivered}
	}
	return dockerID, err
}
