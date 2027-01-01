# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Codex reference agent image: codex-acp (ACP over stdio) plus git and op-codex-setup,
# started by entrypoint.sh. The build context is the repository root (the Go stage needs
# gateway-connect/); Dockerfile.dockerignore keeps it to gateway-connect/ and
# images/agent-codex/. Build it with:
#   docker build -f images/agent-codex/Dockerfile -t op-agent-codex:dev .
#
# The block between the BEGIN and END markers is byte-identical to the same block in
# gateway/deploy/Dockerfile.agent-builder, which builds this rootfs for the reference image
# (images/agent-codex/dockerfile_sync_test.sh checks it). Change both together.
#
# Go 1.26, pinned by digest (the multi-arch index digest, resolved from the Docker Hub
# registry API on 2026-12-31). The Go stage runs on the build platform and cross-compiles,
# so a build for another architecture needs no emulation.
# BEGIN agent-codex stages
FROM --platform=$BUILDPLATFORM golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS agent-codex-setup-build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src/gateway-connect
COPY gateway-connect/go.mod gateway-connect/go.sum ./
RUN go mod download
COPY gateway-connect/ ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -o /out/op-codex-setup ./cmd/op-codex-setup

# Node 24.24.0 slim, pinned by digest (resolved from the Docker Hub registry API).
FROM node:24.24.0-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202 AS agent-codex

# The exact codex-acp version Task 13 verified CODEX_CONFIG handling against.
ARG CODEX_ACP_VERSION=2.16.1
ARG TARGETARCH
# The Docker-built image carries the same version label as the packed descriptor
# (images/agent-codex/image.json).
LABEL org.opencontainers.image.version=${CODEX_ACP_VERSION}

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && npm install -g --omit=dev "@agentclientprotocol/codex-acp@${CODEX_ACP_VERSION}" \
    && npm cache clean --force

# The Codex binary codex-acp vendors for this architecture, under a stable path that
# CODEX_PATH can name (ENV cannot branch on TARGETARCH). The build fails if it is missing.
RUN case "$TARGETARCH" in \
      amd64) pkg=codex-linux-x64; triple=x86_64-unknown-linux-musl ;; \
      arm64) pkg=codex-linux-arm64; triple=aarch64-unknown-linux-musl ;; \
      *) echo "unsupported architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac \
    && codex="/usr/local/lib/node_modules/@agentclientprotocol/codex-acp/node_modules/@openai/$pkg/vendor/$triple/bin/codex" \
    && test -x "$codex" \
    && ln -s "$codex" /usr/local/bin/codex-vendored
ENV CODEX_PATH=/usr/local/bin/codex-vendored

# The base image ships a non-root "node" user (uid 1000); the workspace belongs to it.
RUN mkdir -p /workspace && chown node:node /workspace

COPY --from=agent-codex-setup-build /out/op-codex-setup /usr/local/bin/op-codex-setup
COPY --chmod=0755 images/agent-codex/entrypoint.sh /usr/local/bin/entrypoint.sh

USER node
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
# END agent-codex stages
