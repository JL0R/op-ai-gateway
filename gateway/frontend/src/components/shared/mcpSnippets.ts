// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Ready-made client configurations for the gateway's MCP endpoint (spec 4.5).
// The snippets never embed a token secret: the portal cannot show one after
// creation, so they reference an environment variable or an input prompt.

export type McpSnippets = {
  claudeCli: string;
  claudeJson: string;
  codexToml: string;
  vscodeJson: string;
  cursorJson: string;
};

const ENV_VAR = 'OP_GATEWAY_TOKEN';
const VSCODE_INPUT_ID = 'op-gateway-token';

function trimTrailingSlashes(url: string): string {
  let end = url.length;
  while (end > 0 && url[end - 1] === '/') end--;
  return url.slice(0, end);
}

// The MCP URL of the aggregate endpoint (no slug) or of one server (/mcp/<slug>).
export function mcpEndpointUrl(base: string, slug?: string): string {
  const root = `${trimTrailingSlashes(base)}/mcp`;
  return slug ? `${root}/${slug}` : root;
}

// base is the gateway's public root; slug picks one server's endpoint, which
// also names the entry (op-gateway-<slug>) so several can live side by side.
export function mcpSnippets(base: string, slug?: string): McpSnippets {
  const url = mcpEndpointUrl(base, slug);
  const name = slug ? `op-gateway-${slug}` : 'op-gateway';
  // These ${...} placeholders are literal text for the client to expand, not
  // template-literal substitutions of this file.
  const bearerEnv = `Bearer \${${ENV_VAR}}`;
  return {
    claudeCli: `claude mcp add --transport http ${name} ${url} --header "Authorization: ${bearerEnv}"`,
    claudeJson: JSON.stringify({
      mcpServers: { [name]: { type: 'http', url, headers: { Authorization: bearerEnv } } },
    }),
    codexToml: `[mcp_servers.${name}]\nurl = "${url}"\nbearer_token_env_var = "${ENV_VAR}"\n`,
    vscodeJson: JSON.stringify(
      {
        inputs: [
          {
            type: 'promptString',
            id: VSCODE_INPUT_ID,
            description: 'OnPrem AI Gateway token',
            password: true,
          },
        ],
        servers: {
          [name]: {
            type: 'http',
            url,
            headers: { Authorization: `Bearer \${input:${VSCODE_INPUT_ID}}` },
          },
        },
      },
      null,
      2,
    ),
    // unverified against a real Cursor
    cursorJson: JSON.stringify(
      {
        mcpServers: {
          [name]: { url, headers: { Authorization: `Bearer \${env:${ENV_VAR}}` } },
        },
      },
      null,
      2,
    ),
  };
}
