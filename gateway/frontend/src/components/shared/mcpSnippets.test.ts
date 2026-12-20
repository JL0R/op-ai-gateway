// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { mcpEndpointUrl, mcpSnippets } from './mcpSnippets';

describe('mcpSnippets', () => {
  it('builds exact client snippets without a secret', () => {
    const s = mcpSnippets('https://gw.example');
    expect(s.claudeJson).toBe(
      '{"mcpServers":{"op-gateway":{"type":"http","url":"https://gw.example/mcp","headers":{"Authorization":"Bearer ${OP_GATEWAY_TOKEN}"}}}}',
    );
    expect(s.claudeCli).toBe(
      'claude mcp add --transport http op-gateway https://gw.example/mcp --header "Authorization: Bearer ${OP_GATEWAY_TOKEN}"',
    );
    expect(s.codexToml).toBe(
      '[mcp_servers.op-gateway]\nurl = "https://gw.example/mcp"\nbearer_token_env_var = "OP_GATEWAY_TOKEN"\n',
    );
    expect(JSON.parse(s.vscodeJson).inputs[0]).toEqual({
      type: 'promptString',
      id: 'op-gateway-token',
      description: 'OnPrem AI Gateway token',
      password: true,
    });
    expect(JSON.parse(s.vscodeJson).servers['op-gateway'].headers.Authorization).toBe(
      'Bearer ${input:op-gateway-token}',
    );
    expect(JSON.parse(s.cursorJson).mcpServers['op-gateway'].headers.Authorization).toBe(
      'Bearer ${env:OP_GATEWAY_TOKEN}',
    );
    expect(mcpSnippets('https://gw.example', 'websearch').claudeJson).toContain(
      '"op-gateway-websearch":{"type":"http","url":"https://gw.example/mcp/websearch"',
    );
  });

  it('names the single-server entry and endpoint in every format', () => {
    const s = mcpSnippets('https://gw.example/', 'images');
    expect(s.claudeCli).toContain('op-gateway-images https://gw.example/mcp/images');
    expect(s.codexToml).toContain('[mcp_servers.op-gateway-images]');
    expect(Object.keys(JSON.parse(s.vscodeJson).servers)).toEqual(['op-gateway-images']);
    expect(JSON.parse(s.cursorJson).mcpServers['op-gateway-images'].url).toBe(
      'https://gw.example/mcp/images',
    );
  });

  it('never embeds a token secret', () => {
    const all = Object.values(mcpSnippets('https://gw.example')).join('\n');
    expect(all).not.toMatch(/op_[A-Za-z0-9]{8,}/);
  });

  it('trims trailing slashes of the base', () => {
    expect(mcpEndpointUrl('https://gw.example//')).toBe('https://gw.example/mcp');
  });
});
