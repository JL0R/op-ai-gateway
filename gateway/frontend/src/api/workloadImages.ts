// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The Workload images catalog: container images stored as verified OCI
// archives on storage servers, merged by name. Read-only; uploads and deletes
// go through the storage routes. Mirrors the Go DTOs in
// portal/service_workload_images.go.

import { type Fetcher, request } from './transport';
import type { StorageImage } from './storage';

// The host of a storage-delivered image reference (op-images.invalid/<name>@<digest>).
// Mirrors routing.ImageRegistryHost of the gateway; the agent never pulls it.
export const IMAGE_REGISTRY_HOST = 'op-images.invalid';

// One image of the list: its latest ready version ('' while none is ready),
// the platforms of that version and how many of the caller's container
// definitions run one of its versions.
export interface WorkloadImage {
  name: string;
  latest_version: string;
  // The index digest (sha256:<hex>) of the latest version; '' while none is ready.
  latest_index_digest: string;
  versions: number;
  platforms: string[];
  in_use: number;
}

// One copy of a version: the image package on a storage server.
export interface WorkloadImageCopy {
  server_id: string;
  server_name: string;
  package_id: string;
  // ready, ingesting, failed ... typed wide on purpose.
  state: string;
}

// A container definition that runs a version.
export interface WorkloadImageUser {
  container_id: string;
  name: string;
  workload_type: string;
  server_id: string;
  server_name: string;
}

// The state of a version on one workload server (the matrix cell).
// queued, copying, verifying, importing, preparing, ready, failed ... typed
// wide on purpose.
export interface WorkloadImageServer {
  server_id: string;
  server_name: string;
  // The storage server of the cell's copy job; set only when the caller may
  // read it, so the job can be opened there.
  source_server_id?: string;
  state: string;
  // The failure code of a failed state; '' otherwise.
  code: string;
  job_id: string;
  bytes_done: number;
  bytes_total: number;
  since: string;
}

// One server of a rollout: the image platform it would receive, that
// platform's bytes, and whether it can take the copy. reason is the refusal
// code when it cannot, remedy what an operator does about it. job_id is the
// queued copy of a confirmed rollout.
export interface ImageRolloutTarget {
  server_id: string;
  server_name: string;
  platform: string;
  bytes: number;
  eligible: boolean;
  reason?: string;
  remedy?: string;
  job_id?: string;
}

// A version without metadata (still ingesting, failed) has an empty
// index_digest and reference and a zeroed image.
export interface WorkloadImageVersion {
  version: string;
  reference: string;
  index_digest: string;
  image: StorageImage;
  created_at: string;
  storage: WorkloadImageCopy[];
  used_by: WorkloadImageUser[];
  // The version's state on each workload server that has one (the matrix).
  servers: WorkloadImageServer[];
}

// The versions are newest first.
export interface WorkloadImageDetail {
  name: string;
  latest_version: string;
  versions: WorkloadImageVersion[];
}

export function workloadImagesApi(fetcher: Fetcher) {
  return {
    listWorkloadImages: async (): Promise<WorkloadImage[]> => {
      const res = await request<{ data: WorkloadImage[] }>(fetcher, '/api/portal/workload-images');
      return res.data;
    },
    // 404 workload_image.not_found.
    getWorkloadImage: (name: string) =>
      request<WorkloadImageDetail>(
        fetcher,
        `/api/portal/workload-images/${encodeURIComponent(name)}`,
      ),
    // Without confirm the per-server preview with the predicted refusals; with
    // confirm the queued copies (job_id set). 400 workload_image.rollout_invalid,
    // 404 workload_image.not_found.
    rolloutWorkloadImage: async (
      name: string,
      version: string,
      serverIds: string[],
      confirm: boolean,
    ): Promise<ImageRolloutTarget[]> => {
      const res = await request<{ data: ImageRolloutTarget[] }>(
        fetcher,
        `/api/portal/workload-images/${encodeURIComponent(name)}/versions/${encodeURIComponent(version)}/rollouts${confirm ? '?confirm=1' : ''}`,
        { method: 'POST', body: { server_ids: serverIds } },
      );
      return res.data;
    },
  };
}
