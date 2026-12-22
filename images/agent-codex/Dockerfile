# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Codex reference agent image: codex-acp (ACP over stdio) plus git, started by entrypoint.sh.
# Node 24.24.0 slim, pinned by digest (resolved from the Docker Hub registry API).
FROM node:24.24.0-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202

# The exact codex-acp version Task 13 verified CODEX_CONFIG handling against.
ARG CODEX_ACP_VERSION=2.16.1

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && npm install -g --omit=dev "@agentclientprotocol/codex-acp@${CODEX_ACP_VERSION}" \
    && npm cache clean --force

# The base image ships a non-root "node" user (uid 1000); the workspace belongs to it.
RUN mkdir -p /workspace && chown node:node /workspace

COPY --chmod=0755 entrypoint.sh /usr/local/bin/entrypoint.sh

USER node
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
