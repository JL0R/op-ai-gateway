// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { messages } from '../i18n';
import {
  WorkloadContainerSecrets,
  initialSecretRows,
  rowActionLabel,
  secretChanges,
  type SecretRow,
} from './WorkloadContainerSecrets';

afterEach(cleanup);

describe.each(['de', 'en'] as const)('WorkloadContainerSecrets [%s]', (locale) => {
  const t = messages[locale];

  function renderSecrets(names: string[]) {
    const latest: { rows: SecretRow[] } = { rows: initialSecretRows(names) };
    function Harness() {
      const [rows, setRows] = useState<SecretRow[]>(latest.rows);
      return (
        <WorkloadContainerSecrets
          t={t}
          rows={rows}
          onChange={(next) => {
            latest.rows = next;
            setRows(next);
          }}
        />
      );
    }
    render(<Harness />);
    return latest;
  }

  it('secret rows never render stored values and send clear/replace correctly', () => {
    const latest = renderSecrets(['API_KEY', 'DB_PASSWORD', 'UNTOUCHED']);

    // Stored rows show the name and an empty write-only input, never a value.
    for (const name of ['API_KEY', 'DB_PASSWORD', 'UNTOUCHED']) {
      const row = screen.getByTestId(`workload-secret-${name}`);
      expect(within(row).getByText(name)).toBeInTheDocument();
      const input = within(row).getByLabelText(t.workloadContainerEnvValueLabel);
      expect(input).toHaveAttribute('type', 'password');
      expect((input as HTMLInputElement).value).toBe('');
      expect(input).toHaveAttribute('placeholder', t.workloadContainerSecretStoredPlaceholder);
    }
    expect(secretChanges(latest.rows)).toEqual({ set: {}, clear: [] });

    // Replace one stored secret, clear another, add a new one.
    fireEvent.change(
      within(screen.getByTestId('workload-secret-API_KEY')).getByLabelText(
        t.workloadContainerEnvValueLabel,
      ),
      { target: { value: 'replaced' } },
    );
    fireEvent.click(
      within(screen.getByTestId('workload-secret-DB_PASSWORD')).getByRole('button', {
        name: rowActionLabel(t.workloadContainerSecretClear, 'DB_PASSWORD'),
      }),
    );
    expect(
      within(screen.getByTestId('workload-secret-DB_PASSWORD')).getByText(
        t.workloadContainerSecretCleared,
      ),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerSecretAdd }));
    const fresh = screen.getByTestId('workload-secret-new-0');
    fireEvent.change(within(fresh).getByLabelText(t.workloadContainerEnvNameLabel), {
      target: { value: 'NEW_TOKEN' },
    });
    fireEvent.change(within(fresh).getByLabelText(t.workloadContainerEnvValueLabel), {
      target: { value: 'n3w' },
    });

    expect(secretChanges(latest.rows)).toEqual({
      set: { API_KEY: 'replaced', NEW_TOKEN: 'n3w' },
      clear: ['DB_PASSWORD'],
    });

    // Undo restores the stored secret: nothing is cleared any more.
    fireEvent.click(
      within(screen.getByTestId('workload-secret-DB_PASSWORD')).getByRole('button', {
        name: rowActionLabel(t.workloadContainerSecretUndoClear, 'DB_PASSWORD'),
      }),
    );
    expect(secretChanges(latest.rows).clear).toEqual([]);
  });

  it('drops a new row that is removed or left without a name', () => {
    const latest = renderSecrets([]);
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerSecretAdd }));
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerSecretAdd }));
    const second = screen.getByTestId('workload-secret-new-1');
    fireEvent.change(within(second).getByLabelText(t.workloadContainerEnvValueLabel), {
      target: { value: 'orphan' },
    });
    fireEvent.click(
      within(screen.getByTestId('workload-secret-new-0')).getByRole('button', {
        name: t.workloadContainerEnvRemove,
      }),
    );
    expect(screen.queryByTestId('workload-secret-new-1')).not.toBeInTheDocument();
    expect(secretChanges(latest.rows)).toEqual({ set: {}, clear: [] });
  });

  it('names the variable in the per-row button labels', () => {
    renderSecrets(['API_KEY']);
    expect(
      screen.getByRole('button', { name: `${t.workloadContainerSecretClear}: API_KEY` }),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerSecretAdd }));
    fireEvent.change(
      within(screen.getByTestId('workload-secret-new-0')).getByLabelText(
        t.workloadContainerEnvNameLabel,
      ),
      { target: { value: 'NEW' } },
    );
    expect(
      screen.getByRole('button', { name: `${t.workloadContainerEnvRemove}: NEW` }),
    ).toBeInTheDocument();
  });

  it('flags duplicate secret names instead of collapsing them', () => {
    renderSecrets(['API_KEY']);
    for (const name of ['API_KEY', 'OTHER', 'OTHER']) {
      fireEvent.click(screen.getByRole('button', { name: t.workloadContainerSecretAdd }));
      const rows = screen.getAllByTestId(/^workload-secret-new-/);
      fireEvent.change(
        within(rows[rows.length - 1]).getByLabelText(t.workloadContainerEnvNameLabel),
        { target: { value: name } },
      );
    }
    expect(
      screen.getByText(t.workloadContainerDuplicateNames('API_KEY, OTHER')),
    ).toBeInTheDocument();
  });
});
