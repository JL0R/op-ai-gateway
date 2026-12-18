// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Box, Table, TableBody, TableCell, TableHead, TableRow, Typography } from '@mui/material';
import type { WorkloadContainerEnergy as ContainerEnergy } from '../api';
import { formatCost } from '../currency';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { SelectField } from './shared/SelectField';
import { useLatestFetch } from './shared/useLatestFetch';
import { formatEnergyWh } from './StatTiles';

const DAY_CHOICES = [7, 30, 90] as const;
const DEFAULT_DAYS = 30;

function sourceLabel(t: Translation, source: string): string {
  switch (source) {
    case 'measured':
      return t.workloadContainerEnergySourceMeasured;
    case 'estimated':
      return t.workloadContainerEnergySourceEstimated;
    case 'unpriced':
      return t.workloadContainerEnergySourceUnpriced;
    default:
      return source;
  }
}

// Costs are in EUR at each day's server price as the backend reads it at
// request time (a price change re-costs past days too), shown as is; zero is
// an em dash, never "0".
const eur = (v: number) => formatCost(v, 'eur', 1);

function Tile({
  testId,
  label,
  wh,
  cost,
}: Readonly<{ testId: string; label: string; wh: number; cost: number }>) {
  return (
    <Box data-testid={testId} sx={{ minWidth: 160 }}>
      <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
        {label}
      </Typography>
      <Typography variant="h6" component="div">
        {formatEnergyWh(wh)}
      </Typography>
      <Typography variant="body2" color="text.secondary">
        {eur(cost)}
      </Typography>
    </Box>
  );
}

// A container's energy: the last 24 hours and 30 days, and the per-day rows
// with the source of each figure (measured, estimated or unpriced).
export function WorkloadContainerEnergy({
  t,
  api,
  containerId,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'workloadContainerEnergy'>;
  containerId: string;
}>) {
  const [days, setDays] = useState(DEFAULT_DAYS);
  const load = useLatestFetch<ContainerEnergy>(
    () => api.workloadContainerEnergy(containerId, days),
    [api, containerId, days],
  );
  const data = load.data;
  return (
    <Panel titleId="workload-container-energy-heading" title={t.workloadContainerEnergyTitle}>
      {load.status === 'error' && (
        <Typography color="error.main" sx={{ mb: 1 }}>
          {formatPortalError(load.error, t)}
        </Typography>
      )}
      {data && (
        <>
          <Box sx={{ display: 'flex', gap: 4, flexWrap: 'wrap', mb: 2 }}>
            <Tile
              testId="workload-energy-24h"
              label={t.workloadContainerEnergy24h}
              wh={data.last_24h_wh}
              cost={data.last_24h_cost_eur}
            />
            <Tile
              testId="workload-energy-30d"
              label={t.workloadContainerEnergy30d}
              wh={data.last_30d_wh}
              cost={data.last_30d_cost_eur}
            />
          </Box>
          <Box sx={{ mb: 2, maxWidth: 160 }}>
            <SelectField
              id="workload-container-energy-days"
              label={t.workloadContainerEnergyDaysLabel}
              value={String(days)}
              onChange={(e) => setDays(Number(e.target.value))}
              size="small"
            >
              {DAY_CHOICES.map((d) => (
                <option key={d} value={String(d)}>
                  {d}
                </option>
              ))}
            </SelectField>
          </Box>
          {data.days.length === 0 ? (
            <Typography color="text.secondary">{t.workloadContainerEnergyEmpty}</Typography>
          ) : (
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>{t.workloadContainerEnergyDate}</TableCell>
                  <TableCell align="right">{t.workloadContainerEnergyWh}</TableCell>
                  <TableCell align="right">{t.workloadContainerEnergyMarginalWh}</TableCell>
                  <TableCell align="right">{t.workloadContainerEnergyCost}</TableCell>
                  <TableCell>{t.workloadContainerEnergySource}</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {data.days.map((d) => (
                  <TableRow key={d.date} data-testid="workload-energy-day">
                    <TableCell>{d.date}</TableCell>
                    <TableCell align="right">{formatEnergyWh(d.energy_wh)}</TableCell>
                    <TableCell align="right">{formatEnergyWh(d.energy_marginal_wh)}</TableCell>
                    <TableCell align="right">{eur(d.cost_eur)}</TableCell>
                    <TableCell>{sourceLabel(t, d.source)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </>
      )}
    </Panel>
  );
}
