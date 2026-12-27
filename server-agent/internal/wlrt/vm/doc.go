// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package vm launches and supervises the per-instance micro-VM processes
// (qemu, virtiofsd, passt): argv builders, a QMP client, CID allocation, the
// instance state dir and the rootfs cache with its preparation VM. Of the
// module's packages it imports only ocipull (the image source) and vmproto
// (the guest protocol).
package vm
