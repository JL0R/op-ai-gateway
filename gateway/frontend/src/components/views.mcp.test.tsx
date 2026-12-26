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
  mcpEnabled: true,
  hasWorkloadRight: false,
  agentsEnabled: false,
  canCreateOwnAgents: false,
  canManageAgentTemplates: false,
  filesEnabled: false,
};

describe('MCP view gates', () => {
  it('opens the MCP servers page to admins and workload-right holders only', () => {
    const gate = viewRegistry.mcpServers.gate;
    expect(gate({ ...base, isAdmin: true })).toBe(true);
    expect(gate({ ...base, hasWorkloadRight: true })).toBe(true);
    expect(gate(base)).toBe(false);
    expect(gate({ ...base, isAdmin: true, mcpEnabled: false })).toBe(false);
    expect(gate({ ...base, hasWorkloadRight: true, mcpEnabled: false })).toBe(false);
  });

  it('opens my MCP connections to everyone while the module is on', () => {
    const entry = viewRegistry.mcpConnections;
    expect(entry.href).toBe('/mcp-connections');
    expect(entry.gate(base)).toBe(true);
    expect(entry.gate({ ...base, mcpEnabled: false })).toBe(false);
  });
});
