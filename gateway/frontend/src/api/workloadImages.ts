// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The Workload images catalog: container images stored as verified OCI
// archives on storage servers, merged by name. Read-only; uploads and deletes
// go through the storage routes. Mirrors the Go DTOs in
// portal/service_workload_images.go.

import { type Fetcher, request } from './transport';
import type { StorageImage } from './storage';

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
  };
}
