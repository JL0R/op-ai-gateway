# Implementation status: VM isolation (#510)

Branch-local working file of `feat/vm-isolation`; it is removed before the pull request.

## Phase state

| Part | State |
|---|---|
| Gateway: migration 169, isolation on definitions and templates, the server isolation policy route, the document (`isolation`, `isolation_policy`), effective states and proxy reasons | Done |
| Agent: probe fix and VM checks, the six config keys, `workload_vm` (0.42.0), the runtime's two backends, admission, adoption and the settle rule for volumes | Done |
| Agent: `ocipull`, `vmproto`, `opguest` (run and prepare mode), `wlrt/vm` (argv, QMP, CIDs, state, rootfs cache, instance lifecycle, I/O, logs, stats, sweep, `CloseAll`) | Done |
| Guest bundle: `vmguest` checker and builder, `cmd/op-guest-bundle`, pinned locks, agent-builder `guest` stage, gateway download route, CI job `guest-bundle` | Done |
| Portal: isolation select, vCPU line, policy control and mismatch warning, VM badge, reason labels, guest bundle downloads | Done |
| Documentation: arc42 chapters, ADR-192 to ADR-195, reference docs, ServerAgent README (config rows, unit, "VM isolation prerequisites") | Done |
| KVM end-to-end suite (`make test-vm-e2e`, build tag `kvm_e2e`) | Written (Task 21); CI only compiles and lints it |
| Final review and fix wave | Open |

## Open verification

- **No KVM host has run `make test-vm-e2e` yet**, on either architecture. Before the pull request is
  relied on: build a bundle (`make guest-bundle ARCH=amd64`), run the suite on a real Linux host with
  `/dev/kvm`, `/dev/vhost-vsock`, QEMU 7.2 or later, virtiofsd and passt, and repeat on arm64. File a
  hardware-check issue for it with the pull request if it cannot be run before.
- An end-to-end portal run on such a host (a definition with `isolation: vm`, a `vm only` server, an MCP
  and an agent definition in VMs, a volume across a container-to-VM switch) has not been done.

## Follow-ups to file with the pull request

- A Docker Hub `registry-mirrors` equivalent for VM pulls (named as a gap in the docs and in the risks).
- Removal of rootfs images prepared by an earlier agent process.
- Surviving agent updates (detach and re-attach of VMs, prepared by ADR-195).
