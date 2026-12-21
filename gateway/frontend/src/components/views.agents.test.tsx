// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { viewRegistry, type ViewGateCtx } from './views';

const base: ViewGateCtx = {
  isAdmin: false,
  systemAdminMode: false,
  netbirdModuleEnabled: false,
  certificatesModuleEnabled: false,
  vendorAccountsEnabled: false,
  storageEnabled: false,
  mirrorEnabled: false,
  workloadEnabled: true,
  mcpEnabled: false,
  hasWorkloadRight: false,
  agentsEnabled: true,
  canCreateOwnAgents: false,
};

describe('agent view gates', () => {
  it('opens the Agents page to admins and workload-right holders while the module is on', () => {
    const gate = viewRegistry.agents.gate;
    expect(gate(base)).toBe(false);
    expect(gate({ ...base, isAdmin: true })).toBe(true);
    expect(gate({ ...base, hasWorkloadRight: true })).toBe(true);
    expect(gate({ ...base, isAdmin: true, agentsEnabled: false })).toBe(false);
  });

  it('opens My agents to holders of the own-agents right only', () => {
    const gate = viewRegistry.myAgents.gate;
    expect(gate(base)).toBe(false);
    expect(gate({ ...base, canCreateOwnAgents: true })).toBe(true);
    expect(gate({ ...base, isAdmin: true })).toBe(false);
    expect(gate({ ...base, canCreateOwnAgents: true, agentsEnabled: false })).toBe(false);
  });

  it('opens the vault to everyone and the shared vault to elevated system admins', () => {
    expect(viewRegistry.vault.gate(base)).toBe(true);
    expect(viewRegistry.vault.gate({ ...base, agentsEnabled: false })).toBe(false);
    expect(viewRegistry.sharedVault.gate(base)).toBe(false);
    expect(viewRegistry.sharedVault.gate({ ...base, isAdmin: true })).toBe(false);
    expect(viewRegistry.sharedVault.gate({ ...base, systemAdminMode: true })).toBe(true);
  });
});
