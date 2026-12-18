// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { WorkloadContainerEnergy as Energy } from '../api';
import { messages } from '../i18n';
import { WorkloadContainerEnergy } from './WorkloadContainerEnergy';

afterEach(cleanup);

const data: Energy = {
  days: [
    {
      date: '2026-12-17',
      energy_wh: 1500,
      energy_marginal_wh: 900,
      cost_eur: 0.42,
      source: 'measured',
    },
    {
      date: '2026-12-16',
      energy_wh: 12.5,
      energy_marginal_wh: 4,
      cost_eur: 0.0031,
      source: 'estimated',
    },
    { date: '2026-12-15', energy_wh: 0, energy_marginal_wh: 0, cost_eur: 0, source: 'unpriced' },
  ],
  last_24h_wh: 12.5,
  last_30d_wh: 1512.5,
  last_24h_cost_eur: 0,
  last_30d_cost_eur: 0.4231,
};

describe.each(['de', 'en'] as const)('WorkloadContainerEnergy [%s]', (locale) => {
  const t = messages[locale];

  it('energy section shows 24h and 30d energy and cost, with the em dash for zero', async () => {
    const api = { workloadContainerEnergy: vi.fn(async () => data) };
    render(<WorkloadContainerEnergy t={t} api={api} containerId="c1" />);
    const h24 = await screen.findByTestId('workload-energy-24h');
    expect(api.workloadContainerEnergy).toHaveBeenCalledWith('c1', 30);
    expect(within(h24).getByText(t.workloadContainerEnergy24h)).toBeInTheDocument();
    expect(within(h24).getByText('12.5 Wh')).toBeInTheDocument();
    // Zero cost reads as an em dash, never 0.
    expect(within(h24).getByText('—')).toBeInTheDocument();
    const d30 = screen.getByTestId('workload-energy-30d');
    expect(within(d30).getByText('1.51 kWh')).toBeInTheDocument();
    expect(within(d30).getByText('€ 0.4231')).toBeInTheDocument();
  });

  it('lists each day with its source and price', async () => {
    render(
      <WorkloadContainerEnergy
        t={t}
        api={{ workloadContainerEnergy: vi.fn(async () => data) }}
        containerId="c1"
      />,
    );
    const rows = await screen.findAllByTestId('workload-energy-day');
    expect(rows).toHaveLength(3);
    expect(within(rows[0]).getByText('2026-12-17')).toBeInTheDocument();
    expect(within(rows[0]).getByText('1.50 kWh')).toBeInTheDocument();
    expect(within(rows[0]).getByText('900.0 Wh')).toBeInTheDocument();
    expect(within(rows[0]).getByText(t.workloadContainerEnergySourceMeasured)).toBeInTheDocument();
    expect(within(rows[1]).getByText(t.workloadContainerEnergySourceEstimated)).toBeInTheDocument();
    expect(within(rows[2]).getByText(t.workloadContainerEnergySourceUnpriced)).toBeInTheDocument();
    // An unpriced day has neither energy nor cost figure.
    expect(within(rows[2]).getAllByText('—')).toHaveLength(3);
  });

  it('says so when there are no days', async () => {
    const empty: Energy = { ...data, days: [] };
    render(
      <WorkloadContainerEnergy
        t={t}
        api={{ workloadContainerEnergy: vi.fn(async () => empty) }}
        containerId="c1"
      />,
    );
    expect(await screen.findByText(t.workloadContainerEnergyEmpty)).toBeInTheDocument();
  });
});
