# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors

.PHONY: test test-go test-ui test-e2e dev run-gateway fmt lint lint-go lint-docs lint-fix \
	lint-install hooks update-model-prices op-acp test-agent-image-entrypoint test-agent-image-live build-agent-image guest-bundle test-vm-e2e \
	sonar-up sonar-coverage sonar-scan sonar-gate sonar-findings sonar-branch-findings sonar-down

test: test-go test-ui

# --- Formatting & linting (Go: golangci-lint v2 with gofumpt+goimports) ---

# Install the pinned linter (also used by CI). Requires Go on PATH.
lint-install:
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0

# Format all Go modules in place (gofumpt + goimports via golangci-lint).
fmt:
	cd gateway/backend && golangci-lint fmt
	cd server-agent && golangci-lint fmt
	cd gateway-connect && golangci-lint fmt

# Refresh the embedded LiteLLM vendor price snapshot (pinned commit, see script).
update-model-prices:
	./scripts/update-model-prices.sh

# Everything lintable: all Go modules, then the documentation corpus.
lint: lint-go lint-docs

# Lint all Go modules against .golangci.yml.
lint-go:
	cd gateway/backend && golangci-lint run
	cd server-agent && golangci-lint run
	cd gateway-connect && golangci-lint run

# Docs consistency: intra-repo markdown links and anchors, the
# docs/architecture index, and the OpenAPI refs. bash + git + awk only;
# its own failure modes are pinned by scripts/check-docs.test.sh.
lint-docs:
	./scripts/check-docs.sh

# Lint with autofix for the fixable findings.
lint-fix:
	cd gateway/backend && golangci-lint run --fix
	cd server-agent && golangci-lint run --fix
	cd gateway-connect && golangci-lint run --fix

# Install the repo's git hooks (pre-commit: fmt-check + lint).
hooks:
	git config core.hooksPath scripts/git-hooks

# All Go modules, mirroring CI, which tests them in separate steps. The
# name says `go`, not `backend`: a target that silently skipped server-agent
# gave a local run false confidence about the module CI does cover.
# -timeout matches CI (ci.yml): Go's default is 10 minutes per package, which
# internal/gateway once exceeded on a local run.
test-go:
	cd gateway/backend && go test -timeout=25m ./...
	cd server-agent && go test ./...
	cd gateway-connect && go test ./...

# The editor bridge for agent workloads (gateway/backend/cmd/op-acp) -> bin/op-acp.
op-acp:
	cd gateway/backend && go build -o ../../bin/op-acp ./cmd/op-acp

# The VM guest bundle for one architecture (make guest-bundle ARCH=amd64|arm64),
# as the agent-builder image builds it: fetch.sh fetches and verifies the pinned
# upstream inputs and builds the static mke2fs inside the Alpine image
# e2fsprogs.lock pins (needs Docker) into .guest-inputs/<arch>/; then op-guest is
# built and bundled into .guest-bundle/ (op-guest-linux-<arch>.tar.gz, the
# unpacked files under <arch>/, and hashes-<arch>.txt, the value the agent build
# compiles in). For dev and e2e; CI runs it too.
GUEST_ARCHES := amd64 arm64
guest-bundle:
	$(if $(filter $(GUEST_ARCHES),$(ARCH)),,$(error usage: make guest-bundle ARCH=amd64|arm64))
	@for tool in docker go sed awk; do \
	  command -v $$tool >/dev/null 2>&1 || { echo "guest-bundle: needs $$tool on PATH (fetch.sh installs zig, make and binutils inside the pinned Alpine image)" >&2; exit 1; }; \
	done
	@docker info >/dev/null 2>&1 || { echo "guest-bundle: needs a running Docker daemon (fetch.sh runs in the pinned Alpine image)" >&2; exit 1; }
	mkdir -p .guest-inputs .guest-bundle
	image="$$(sed -e 's/#.*//' server-agent/guest/e2fsprogs.lock | awk 'NF == 1 && /@sha256:/ {print $$1}')" && \
	  docker run --rm -v "$(CURDIR)/server-agent/guest:/guest:ro" -v "$(CURDIR)/.guest-inputs:/out" \
	    "$$image" sh /guest/fetch.sh $(ARCH) /out/$(ARCH)
	cd server-agent && CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -trimpath -ldflags="-s -w" \
	  -o ../.guest-bundle/op-guest-$(ARCH) ./cmd/op-guest
	cd server-agent && version="$$(sed -n 's/.*Version = "\(.*\)".*/\1/p' internal/agent/agent.go | head -n1)" && \
	  go run ./cmd/op-guest-bundle -arch $(ARCH) -version "$$version" -inputs ../.guest-inputs/$(ARCH) \
	    -out ../.guest-bundle -opguest ../.guest-bundle/op-guest-$(ARCH) > ../.guest-bundle/hashes-$(ARCH).txt
	@echo "guest-bundle: .guest-bundle/op-guest-linux-$(ARCH).tar.gz, hashes $$(cat .guest-bundle/hashes-$(ARCH).txt)"

# The kvm_e2e suite (server-agent/internal/wlrt/vm/e2e_kvm_test.go) on a KVM
# host: real qemu, virtiofsd and passt, and the guest bundle in
# OP_VM_E2E_BUNDLE=<dir> (default .guest-bundle/<host GOARCH>, from make
# guest-bundle). The test binary gets the bundle's hashes (hashes-<arch>.txt
# next to the <arch> dir, as make guest-bundle lays them out) through -ldflags
# -X, as the agent build does. The user needs read-write access to /dev/kvm and
# /dev/vhost-vsock. Without /dev/kvm every test skips; CI only compiles it.
# Killing the test binary (Ctrl-C twice, a timeout kill, SIGKILL) skips its
# cleanup: the qemu, virtiofsd and passt it started are not tied to its life
# (no Pdeathsig) and keep running, and its temp dirs under $TMPDIR stay. Look
# for them with `pgrep -af 'qemu-system|qemu-kvm|virtiofsd|passt'` and remove
# them by hand.
OP_VM_E2E_BUNDLE ?= .guest-bundle/$(shell go env GOARCH)
test-vm-e2e:
	bundle="$(abspath $(OP_VM_E2E_BUNDLE))" && arch="$$(basename "$$bundle")" && \
	  hashes="$$(cat "$$bundle/../hashes-$$arch.txt")" && \
	  cd server-agent && OP_VM_E2E_BUNDLE="$$bundle" go test -tags kvm_e2e -count=1 -timeout=45m -v \
	    -ldflags "-X op-ai-server-agent/internal/vmguest.expectedHashes=$$hashes" -run '^TestKVM' ./internal/wlrt/vm/

# Entrypoint test of the Codex reference agent image (stub git/codex-acp; no Docker).
test-agent-image-entrypoint:
	sh images/agent-codex/entrypoint_test.sh

# Live check of a built agent image against a stub gateway (needs Docker; IMAGE defaults to the
# dev build): the catalog and features op-codex-setup writes must reach real codex-acp.
test-agent-image-live:
	sh images/agent-codex/livecheck/run.sh $(or $(IMAGE),op-agent-codex:dev)

# Builds the Codex reference agent image. The context is the repository root (the image builds
# op-codex-setup from gateway-connect/); Dockerfile.dockerignore keeps it small.
build-agent-image:
	docker build -f images/agent-codex/Dockerfile -t op-agent-codex:dev .

test-ui:
	cd gateway/frontend && npm test

test-e2e:
	cd gateway/e2e && npm install && npx playwright install chromium && npm run e2e

dev:
	./scripts/dev.sh

run-gateway:
	cd gateway/backend && go run ./cmd/gateway

# --- Local SonarQube quality gate (headless, agent-runnable) ---

sonar-up:
	./scripts/sonar/sonar.sh up

sonar-coverage:
	./scripts/sonar/sonar.sh coverage

sonar-scan:
	./scripts/sonar/sonar.sh scan

sonar-gate:
	./scripts/sonar/sonar.sh gate

sonar-findings:
	./scripts/sonar/sonar.sh findings

# Which of the exported findings sit on lines THIS branch changed (vs origin/main).
# Post-processing only: run sonar-findings first. Exits non-zero when the branch
# owns a finding, so it works as a pre-PR check.
sonar-branch-findings:
	./scripts/sonar/branch-findings.sh

sonar-down:
	./scripts/sonar/sonar.sh down
