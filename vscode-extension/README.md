# OP AI Gateway for VS Code

Registers the models of your OP AI Gateway as a language model provider
(vendor `op-ai-gateway`) for GitHub Copilot Chat. Every chat model the gateway
lists for your API token appears in the Copilot Chat model picker under
"OP AI Gateway" and works in chat and agent mode, with tool calls, streaming
and, for vision models, image input. Each model is called on the wire the
gateway serves it on natively (Anthropic Messages, OpenAI Responses or Chat
Completions). Tool calls, and the signed thinking blocks a model returns on
the Messages wire, are passed back unchanged in the next turn; reasoning on
the Responses and Chat Completions wires is shown but not sent back. The
extension itself does not ask for thinking or a reasoning effort.

Requires VS Code 1.104 or newer. GitHub sign-in is not needed.

## Install

The extension is not on the Marketplace; your gateway serves it. The usual
way is `gateway-connect vscode setup --mode extension`, which downloads it
from the gateway with your API token, installs it with the `code` command and
hands the token over. To install it by hand, download
`/api/connect/v1/download/vscode-extension` from your gateway with your token
(`Authorization: Bearer …`) and run `code --install-extension` on the file.

## Sign in

Run `OP AI Gateway: Sign in` from the command palette. If `gateway-connect`
left a handoff file in the extension's global storage it is consumed and
deleted; otherwise you are asked for the gateway URL and your API token. The
token is kept in VS Code's secret storage only. A handoff file is refused
when it is a symbolic link and, outside Windows, when it belongs to another
user or others can read it (it must be 0600).

The gateway URL must use `https://`; plain `http://` is accepted only for a
gateway on this machine (`localhost`, `*.localhost`, `127.0.0.0/8`, `[::1]`).
It must not contain credentials, a query or a fragment. A pasted `/v1`,
`/v1/models` or `/anthropic/v1` suffix is removed.

## Commands

- `OP AI Gateway: Sign in`
- `OP AI Gateway: Sign out`
- `OP AI Gateway: Refresh models`

The model list refreshes on start, every 15 minutes and on demand. While VS
Code is also signed in to GitHub Copilot, a status-bar warning shows that
requests to Copilot's own models bypass the gateway; sign out of GitHub
Copilot in VS Code (Accounts menu) to use the gateway only.

## Settings

- `opAiGateway.autoUpdate` (default `true`): install new builds of this
  extension from the gateway, checked on start and daily. The extension
  follows the gateway's build, not just its version: a build is installed
  whenever its SHA-256 checksum differs from the installed build's (which
  `gateway-connect` hands over and each update records), so a rebuilt VSIX
  of the same version is picked up too. While the installed build is
  unknown (a first install by hand), a build is installed when its version
  differs from the running one. A VSIX installed by hand over a known build
  keeps that build's checksum, so the next update comes with the gateway's
  next build. Downloads are verified against the gateway's SHA-256 checksum.

## Security note

The update check compares the downloaded file with the SHA-256 checksum and
size the gateway publishes. That protects against a corrupt, truncated or
mismatched download, not against a compromised gateway: the gateway serves
the checksum and the file alike, and the extension is not signed. Your
gateway is the trust anchor; install and update the extension only from a
gateway you trust. The extension talks plain `http://` only to a loopback
gateway; any other gateway needs `https://`.

## License

AGPL-3.0-only.
