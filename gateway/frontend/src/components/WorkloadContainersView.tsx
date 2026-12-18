// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { Translation } from './shared/types';
import { PageTitle } from './shared/PageTitle';

// Placeholder until the container list and editor land.
export function WorkloadContainersView({ t }: Readonly<{ t: Translation }>) {
  return <PageTitle title={t.workloadContainers} subtitle={t.workloadContainersIntro} />;
}
