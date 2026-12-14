# OP AI Gateway for VS Code

Registers the models of your OP AI Gateway as a language model provider
(vendor `op-ai-gateway`) for GitHub Copilot Chat.

## Sign in

Run `OP AI Gateway: Sign in` from the command palette. If `gateway-connect`
left a handoff file in the extension's global storage it is consumed and
deleted; otherwise you are asked for the gateway URL and your API token. The
token is kept in VS Code's secret storage only.

## Commands

- `OP AI Gateway: Sign in`
- `OP AI Gateway: Sign out`
- `OP AI Gateway: Refresh models`

The model list refreshes on start, every 15 minutes and on demand. While VS
Code is also signed in to GitHub Copilot, a status-bar warning shows that
requests to Copilot's own models bypass the gateway.

## Settings

- `opAiGateway.autoUpdate` (default `true`): install new versions of this
  extension from the gateway, checked on start and daily. Downloads are
  verified against the gateway's SHA-256 checksum.

## License

AGPL-3.0-only.
