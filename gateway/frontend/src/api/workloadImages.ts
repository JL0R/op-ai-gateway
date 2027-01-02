// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The Workload images catalog: container images stored as verified OCI
// archives on storage servers, merged by name. Read-only; uploads and deletes
// go through the storage routes. Mirrors the Go DTOs in
// portal/service_workload_images.go.

import { type Fetcher, request, requestNoContent } from './transport';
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
  // Open problems (severity "problem") of the image's versions; info rows are not counted.
  problems?: number;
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
  image_auto_update: boolean;
  latest_applied_switch?: WorkloadImageSwitchRef;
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

// One version the picker offers: its label, the reference an editor writes,
// its build time and whether it is the latest (portal.WorkloadImageChoiceVersionDTO).
export interface WorkloadImageChoiceVersion {
  version: string;
  reference: string;
  built_at: string;
  latest: boolean;
}

// An image of the picker with its ready versions, newest first.
export interface WorkloadImageChoice {
  name: string;
  versions: WorkloadImageChoiceVersion[];
}

// The "new version available" hint of a definition on an older catalogued version.
export interface WorkloadImageHint {
  name: string;
  current_version: string;
  latest_version: string;
  latest_reference: string;
  ready_on_server: boolean;
}

// The "move to the catalog image" offer of a definition whose registry image
// matches a catalog image.
export interface WorkloadImageMove {
  name: string;
  latest_version: string;
  latest_reference: string;
}

// The definition's latest applied image switch while still in effect: the one
// a rollback reverses. Versions are empty for a reference the catalog does not know.
export interface WorkloadImageSwitchRef {
  id: string;
  mode: string;
  from_version?: string;
  to_version?: string;
  from_image: string;
  to_image: string;
  applied_at?: string;
}

// The image fields a container definition DTO and an agent template's container carry.
export interface WorkloadImageFields {
  // Always set by the gateway; optional here so a fixture may leave it out.
  image_auto_update?: boolean;
  image_update?: WorkloadImageHint;
  image_move?: WorkloadImageMove;
  latest_applied_switch?: WorkloadImageSwitchRef;
}

// POST .../workload-images/switches body (portal.ImageSwitchRequest); an empty
// to_version means the latest.
export interface ImageSwitchRequest {
  definition_ids: string[];
  name: string;
  to_version: string;
  // Set: the switch also turns the definitions' auto-update on or off; left
  // out, it stays as it is. A move sends true.
  image_auto_update?: boolean;
}

// One definition of a switch preview. wait_reason (image.not_ready_on_server)
// says the switch waits for the copy; refusal (image.no_platform,
// image.not_allowed) says the server can never take the target.
export interface ImageSwitchPreview {
  definition_id: string;
  definition_name: string;
  // generic, mcp or agent: an agent definition waits for idle, any other ends
  // its live instances when the switch applies.
  workload_type: string;
  server_id: string;
  server_name: string;
  from_image: string;
  from_version: string;
  to_image: string;
  to_version: string;
  ready_on_server: boolean;
  wait_reason?: string;
  live_sessions: number;
  live_instances: number;
  refusal?: string;
}

// The states of a recorded switch, typed wide on purpose (queued, waiting_idle,
// applied, failed, rolled_back, superseded, cancelled).
export interface WorkloadImageSwitch {
  id: string;
  container_id: string;
  server_id: string;
  image_name: string;
  from_image: string;
  from_version: string;
  to_image: string;
  to_version: string;
  // manual, auto, rollback, move.
  mode: string;
  state: string;
  initiated_by: string;
  error_code: string;
  created_at: string;
  updated_at: string;
  applied_at: string | null;
}

// One image storage server of the import state.
export interface ReferenceImportServer {
  server_id: string;
  server_name: string;
}

// An image's import onto one image storage server. state: imported, importing,
// backoff or pending (typed wide on purpose); code is the last failure's code
// and retry_at when the next attempt is due (backoff).
export interface ReferenceImageServerImport {
  server_id: string;
  state: string;
  job_id?: string;
  failures: number;
  code?: string;
  retry_at?: string;
}

// One image of the reference build. error is the build's code for an image it
// could not build (then it has no servers).
export interface ReferenceImageImport {
  name: string;
  version?: string;
  index_digest?: string;
  error?: string;
  servers: ReferenceImageServerImport[];
}

// GET /api/portal/workload-image-imports (portal.WorkloadImageImportsDTO). A
// caller who may read no image storage server gets only auto_import. The build
// fields are empty before the gateway read a build manifest; manifest_error is
// the code of a build manifest it could not read since (stale then marks the
// shown build as the last good one); problem stops every import
// (image.no_storage_server, image.storage_images_unsupported).
export interface WorkloadImageImports {
  auto_import: boolean;
  built_at?: string;
  git_revision?: string;
  manifest_error?: string;
  stale?: boolean;
  problem?: string;
  can_import?: boolean;
  servers?: ReferenceImportServer[];
  images?: ReferenceImageImport[];
}

// The actions a problem offers (portal.ProblemAction*).
// switch opens the switch dialog for definition_id and latest_version (an
// old_version row); switch_now forces a switch waiting for idle.
export type WorkloadImageProblemAction = 'retry' | 'switch_now' | 'switch' | 'dismiss';

// One open problem of the workload images (portal.WorkloadImageProblemDTO).
// key names the problem and its occurrence (kind|server|subject|code|id, with
// "|"); remedy is a fixed English text; severity "info" rows are listed but not
// counted. switch_id is set for the switch_now action.
export interface WorkloadImageProblem {
  key: string;
  kind: string;
  severity: 'problem' | 'info' | (string & {});
  code: string;
  server_id?: string;
  server_name?: string;
  image?: string;
  version?: string;
  definition_id?: string;
  // The definition the row is about (switch and old_version rows).
  definition_name?: string;
  // The catalog's latest version (an old_version row), the target of its switch action.
  latest_version?: string;
  job_id?: string;
  switch_id?: string;
  remedy: string;
  since: string;
  actions: WorkloadImageProblemAction[];
  // When the backoff lets the next automatic attempt run (an import failure).
  retry_at?: string;
}

const switchesPath = '/api/portal/workload-images/switches';
const problemsPath = '/api/portal/workload-image-problems';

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
    // The state of the reference image import (the build, its images, their
    // state per image storage server).
    getWorkloadImageImports: () =>
      request<WorkloadImageImports>(fetcher, '/api/portal/workload-image-imports'),
    // "Import now" (202): plans the uploads at once, they stream in the
    // background. 409 workload_image.no_reference_build, image.no_storage_server,
    // image.storage_images_unsupported; 403 storage.manage_forbidden.
    importWorkloadImagesNow: (): Promise<void> =>
      requestNoContent(fetcher, '/api/portal/workload-image-imports', { method: 'POST' }),
    // Marks (or unmarks) a storage server as an image storage server (204);
    // needs the manage right on it.
    setStorageServerWorkloadImages: (serverId: string, enabled: boolean): Promise<void> =>
      requestNoContent(
        fetcher,
        `/api/portal/storage-servers/${encodeURIComponent(serverId)}/workload-images`,
        { method: 'PUT', body: { enabled } },
      ),
    // The images and ready versions the definition editors' picker offers,
    // newest first (the route is beside the catalog, not under it).
    listWorkloadImageChoices: async (): Promise<WorkloadImageChoice[]> => {
      const res = await request<{ data: WorkloadImageChoice[] }>(
        fetcher,
        '/api/portal/workload-image-choices',
      );
      return res.data;
    },
    // The per-definition preview of a switch; nothing is written. 400
    // workload_image.switch_invalid, 404 workload_image.not_found or container.not_found.
    previewWorkloadImageSwitch: async (body: ImageSwitchRequest): Promise<ImageSwitchPreview[]> => {
      const res = await request<{ data: ImageSwitchPreview[] }>(fetcher, switchesPath, {
        method: 'POST',
        body,
      });
      return res.data;
    },
    // The recorded switches (one per definition that was not refused).
    applyWorkloadImageSwitch: async (body: ImageSwitchRequest): Promise<WorkloadImageSwitch[]> => {
      const res = await request<{ data: WorkloadImageSwitch[] }>(
        fetcher,
        `${switchesPath}?confirm=1`,
        { method: 'POST', body },
      );
      return res.data;
    },
    // Back to the image the switch left. 404 workload_image.switch_not_found,
    // 409 workload_image.rollback_not_latest.
    rollbackWorkloadImageSwitch: (id: string) =>
      request<WorkloadImageSwitch>(fetcher, `${switchesPath}/${encodeURIComponent(id)}/rollback`, {
        method: 'POST',
      }),
    // "Switch now" on a switch waiting for its definition to be idle: ends the
    // live work. 404 workload_image.switch_not_found, 409 workload_image.switch_not_waiting.
    forceWorkloadImageSwitch: (id: string) =>
      request<WorkloadImageSwitch>(fetcher, `${switchesPath}/${encodeURIComponent(id)}/force`, {
        method: 'POST',
      }),
    // The open problems of the workload images the caller sees (problems first,
    // then info rows; the server orders them).
    listWorkloadImageProblems: async (): Promise<WorkloadImageProblem[]> => {
      const res = await request<{ data: WorkloadImageProblem[] }>(fetcher, problemsPath);
      return res.data;
    },
    // Retry / dismiss a problem by its key (204). 404 workload_image.problem_not_found,
    // 409 workload_image.problem_action_unavailable or workload_image.retry_refused.
    retryWorkloadImageProblem: (key: string): Promise<void> =>
      requestNoContent(fetcher, `${problemsPath}/${encodeURIComponent(key)}/retry`, {
        method: 'POST',
      }),
    dismissWorkloadImageProblem: (key: string): Promise<void> =>
      requestNoContent(fetcher, `${problemsPath}/${encodeURIComponent(key)}/dismiss`, {
        method: 'POST',
      }),
  };
}
