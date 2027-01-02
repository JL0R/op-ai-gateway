// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { IMAGE_REGISTRY_HOST, type WorkloadImageProblem } from '../api';
import type { MessageKey, Translation } from './shared/types';

// The localized remedies, by code and then by kind, mirroring imageProblemRemedies and
// imageProblemKindRemedies of portal/service_workload_image_problems.go. A code or kind
// outside both tables shows the server's own (English) text.
const REMEDY_BY_CODE: Record<string, MessageKey> = {
  'image.server_offline': 'workloadImageRemedyServerOffline',
  'copy.agent_too_old': 'workloadImageRemedyAgentTooOld',
  'copy.kind_not_configured': 'workloadImageRemedyKindNotConfigured',
  'image.no_platform': 'workloadImageRemedyNoPlatform',
  'install.no_space': 'workloadImageRemedyNoSpace',
  'image.no_source': 'workloadImageRemedyNoSource',
  'image.copy_stalled': 'workloadImageRemedyCopyStalled',
  'image.drift_retries_exhausted': 'workloadImageRemedyDriftExhausted',
  'image.switch_waiting_idle': 'workloadImageRemedySwitchWaitingIdle',
  'image.newer_version_available': 'workloadImageRemedyNewerVersionAvailable',
  'workload_image.reference_build_invalid': 'workloadImageRemedyReferenceBuildInvalid',
  'import.entry_invalid': 'workloadImageRemedyImportEntryInvalid',
  'image.storage_images_unsupported': 'workloadImageRemedyStorageImagesUnsupported',
};

const REMEDY_BY_KIND: Record<string, MessageKey> = {
  build_error: 'workloadImageRemedyKindBuildError',
  import_failed: 'workloadImageRemedyKindImportFailed',
  copy_failed: 'workloadImageRemedyKindCopyFailed',
  auto_rollback: 'workloadImageRemedyKindAutoRollback',
  predicted_refusal: 'workloadImageRemedyKindPredictedRefusal',
  switch_blocked: 'workloadImageRemedyKindSwitchBlocked',
  no_image_storage: 'workloadImageRemedyKindNoImageStorage',
};

export function problemRemedy(t: Translation, p: WorkloadImageProblem): string {
  if (p.code === 'image.not_allowed' && p.image) {
    return t.workloadImageRemedyNotAllowed(`${IMAGE_REGISTRY_HOST}/${p.image}`);
  }
  const key = REMEDY_BY_CODE[p.code] ?? REMEDY_BY_KIND[p.kind];
  return key ? (t[key] as string) : p.remedy;
}
