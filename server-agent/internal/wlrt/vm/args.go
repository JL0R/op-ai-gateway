// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"fmt"
	"strconv"
)

// Tools are the host binaries and guest artifacts a VM needs. Arch is the
// VMHost vocabulary: x86_64 or aarch64.
type Tools struct{ QEMU, Virtiofsd, Passt, Machine, Arch, Kernel, Initramfs string }

// Disk is one virtio-blk drive.
type Disk struct {
	Path     string
	ReadOnly bool
}

// Share is one virtiofs share: its guest tag and the virtiofsd socket.
type Share struct{ Tag, Socket string }

// MachineSpec is everything qemuArgs needs for one VM.
type MachineSpec struct {
	MemoryMB, VCPUs int
	Mode            string
	Disks           []Disk
	Shares          []Share
	CID             uint32
	NetSocket       string // "" → no network device (the preparation VM)
	QMPSocket       string
}

func consoleFor(arch string) string {
	if arch == "aarch64" {
		return "ttyAMA0"
	}
	return "ttyS0"
}

// deviceFlag is qemu's option adding a device.
const deviceFlag = "-device"

// qemuArgs builds the pinned qemu argv (the order is a golden test).
func qemuArgs(t Tools, m MachineSpec) []string {
	a := []string{
		"-nodefaults", "-no-user-config", "-nographic", "-no-reboot",
		"-machine", t.Machine + ",accel=kvm", "-cpu", "host",
		"-m", strconv.Itoa(m.MemoryMB), "-smp", strconv.Itoa(m.VCPUs),
		"-object", fmt.Sprintf("memory-backend-memfd,id=mem,size=%dM,share=on", m.MemoryMB),
		"-numa", "node,memdev=mem",
		"-kernel", t.Kernel, "-initrd", t.Initramfs,
		"-append", fmt.Sprintf("console=%s panic=-1 quiet op.mode=%s", consoleFor(t.Arch), m.Mode),
	}
	for i, d := range m.Disks {
		drive := fmt.Sprintf("file=%s,format=raw,if=none,id=d%d", d.Path, i)
		if d.ReadOnly {
			drive += ",readonly=on"
		}
		a = append(a, "-drive", drive, deviceFlag, fmt.Sprintf("virtio-blk-pci,drive=d%d", i))
	}
	for i, s := range m.Shares {
		a = append(a,
			"-chardev", fmt.Sprintf("socket,id=fs%d,path=%s", i, s.Socket),
			deviceFlag, fmt.Sprintf("vhost-user-fs-pci,chardev=fs%d,tag=%s", i, s.Tag))
	}
	a = append(a, deviceFlag, fmt.Sprintf("vhost-vsock-pci,guest-cid=%d", m.CID))
	if m.NetSocket != "" {
		a = append(a,
			"-netdev", "stream,id=n0,server=off,addr.type=unix,addr.path="+m.NetSocket,
			deviceFlag, "virtio-net-pci,netdev=n0")
	}
	// The serial console is a 64 KiB ring inside qemu (QMP ringbuf-read),
	// never a pipe or file of the agent's: the guest cannot fill a host
	// disk through it, and qemu holds no fd that dies with the agent.
	return append(a,
		"-qmp", "unix:"+m.QMPSocket+",server=on,wait=off",
		"-chardev", fmt.Sprintf("ringbuf,id=ser0,size=%d", serialRingBytes), "-serial", "chardev:ser0",
	)
}

// serialRingBytes is the size of the serial console ring (a power of two).
const serialRingBytes = 64 << 10

// virtiofsdArgs builds the virtiofsd argv for one share.
func virtiofsdArgs(socket, dir string, readOnly bool) []string {
	a := []string{"--socket-path=" + socket, "--shared-dir=" + dir, "--sandbox=none"}
	if readOnly {
		a = append(a, "--readonly")
	}
	return a
}

// passtArgs builds the passt argv: IPv4 only, no inbound forwards, DNS
// forwarded at 10.0.2.3.
func passtArgs(socket, pidfile string) []string {
	return []string{
		"--foreground", "--one-off", "--ipv4-only", "--no-map-gw",
		"-t", "none", "-u", "none",
		"-a", "10.0.2.15", "-n", "24", "-g", "10.0.2.2",
		"--dns-forward", "10.0.2.3",
		"--socket", socket, "--pid", pidfile, "--quiet",
	}
}
