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
  canManageAgentTemplates: false,
  filesEnabled: false,
};

describe('agent view gates', () => {
  it('opens the Agents page on the agents probe alone, with the MCP probe reporting false', () => {
    const gate = viewRegistry.agents.gate;
    // A workload-server manager: mcpEnabled and hasWorkloadRight are false (MCP off).
    const manager = {
      ...base,
      mcpEnabled: false,
      hasWorkloadRight: false,
      canManageAgentTemplates: true,
    };
    expect(gate(manager)).toBe(true);
    expect(gate({ ...manager, agentsEnabled: false })).toBe(false);
  });

  it('hides the Agents page from a non-manager without the own-agents right', () => {
    const gate = viewRegistry.agents.gate;
    expect(gate(base)).toBe(false);
    expect(gate({ ...base, hasWorkloadRight: true, isAdmin: false })).toBe(false);
    expect(viewRegistry.myAgents.gate(base)).toBe(false);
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
