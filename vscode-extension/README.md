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

## License

AGPL-3.0-only.
