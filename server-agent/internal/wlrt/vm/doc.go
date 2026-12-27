// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package vm launches and supervises the per-instance micro-VM processes
// (qemu, virtiofsd, passt): argv builders, a QMP client, CID allocation and
// the instance state dir. It imports no other module package.
package vm
