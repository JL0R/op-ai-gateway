// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Typography } from '@mui/material';
import type { ResourceGroup, WorkloadContainer } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { Panel } from './shared/Panel';

// The workload containers linked into a resource group, read-only: the link is
// owned by the container (its "Resource groups" editor), so this side lists
// what a group exposes. A container the viewer cannot resolve (no workload
// access, or an older server) is listed by its id rather than dropped.
export function ResourceGroupContainersPanel({
  t,
  api,
  group,
}: Readonly<{
  t: Translation;
  api: Partial<Pick<PortalApi, 'listWorkloadContainers'>>;
  group: ResourceGroup;
}>) {
  const ids = group.container_ids;
  const [byId, setById] = useState<ReadonlyMap<string, WorkloadContainer>>(new Map());
  const list = api.listWorkloadContainers;
  useEffect(() => {
    if (!list || ids.length === 0) return;
    let live = true;
    list().then(
      (rows) => {
        if (live) setById(new Map(rows.map((c) => [c.id, c])));
      },
      () => {
        // Unresolvable: the ids are shown.
      },
    );
    return () => {
      live = false;
    };
  }, [list, ids.length]);

  return (
    <Box data-testid="resource-group-containers">
      <Panel
        titleId="resource-group-containers-heading"
        title={t.resourceGroupContainersSectionTitle}
      >
        <Typography variant="body2" color="text.secondary" sx={{ mb: 1 }}>
          {t.resourceGroupContainersHelp}
        </Typography>
        {ids.length === 0 ? (
          <Typography color="text.secondary">{t.resourceGroupContainersEmpty}</Typography>
        ) : (
          <Box component="ul" sx={{ m: 0, pl: 3 }}>
            {ids.map((id) => {
              const c = byId.get(id);
              return <li key={id}>{c ? `${c.name} (${c.slug})` : id}</li>;
            })}
          </Box>
        )}
      </Panel>
    </Box>
  );
}
