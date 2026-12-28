// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"slices"
	"strings"
	"testing"
)

func goldenMachine() MachineSpec {
	return MachineSpec{
		MemoryMB: 256, VCPUs: 2, Mode: "run",
		Disks:     []Disk{{Path: "/v/rootfs/a.img", ReadOnly: true}, {Path: "/v/d1.img"}},
		Shares:    []Share{{Tag: "vol0", Socket: "/s/fs0.sock"}},
		CID:       100002,
		NetSocket: "/s/net.sock", QMPSocket: "/s/qmp.sock",
	}
}

func TestQEMUArgsX86(t *testing.T) {
	got := qemuArgs(Tools{Machine: "q35", Arch: "x86_64", Kernel: "/g/vmlinuz", Initramfs: "/g/init.cpio"}, goldenMachine())
	want := strings.Fields(`-nodefaults -no-user-config -nographic -no-reboot
-machine q35,accel=kvm -cpu host -m 256 -smp 2
-object memory-backend-memfd,id=mem,size=256M,share=on -numa node,memdev=mem
-kernel /g/vmlinuz -initrd /g/init.cpio`)
	want = append(want, "-append", "console=ttyS0 panic=-1 quiet op.mode=run")
	want = append(want, strings.Fields(`-drive file=/v/rootfs/a.img,format=raw,if=none,id=d0,readonly=on -device virtio-blk-pci,drive=d0
-drive file=/v/d1.img,format=raw,if=none,id=d1 -device virtio-blk-pci,drive=d1
-chardev socket,id=fs0,path=/s/fs0.sock -device vhost-user-fs-pci,chardev=fs0,tag=vol0
-device vhost-vsock-pci,guest-cid=100002
-netdev stream,id=n0,server=off,addr.type=unix,addr.path=/s/net.sock -device virtio-net-pci,netdev=n0
-qmp unix:/s/qmp.sock,server=on,wait=off
-chardev ringbuf,id=ser0,size=65536 -serial chardev:ser0`)...)
	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestQEMUArgsAarch64(t *testing.T) {
	m := goldenMachine()
	m.Disks, m.Shares, m.Mode = nil, nil, "prep"
	got := qemuArgs(Tools{Machine: "virt", Arch: "aarch64", Kernel: "K", Initramfs: "I"}, m)
	want := strings.Fields(`-nodefaults -no-user-config -nographic -no-reboot
-machine virt,accel=kvm -cpu host -m 256 -smp 2
-object memory-backend-memfd,id=mem,size=256M,share=on -numa node,memdev=mem
-kernel K -initrd I`)
	want = append(want, "-append", "console=ttyAMA0 panic=-1 quiet op.mode=prep")
	want = append(want, strings.Fields(`-device vhost-vsock-pci,guest-cid=100002
-netdev stream,id=n0,server=off,addr.type=unix,addr.path=/s/net.sock -device virtio-net-pci,netdev=n0
-qmp unix:/s/qmp.sock,server=on,wait=off
-chardev ringbuf,id=ser0,size=65536 -serial chardev:ser0`)...)
	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestQEMUArgsWithoutNetSocketHasNoNIC(t *testing.T) {
	m := goldenMachine()
	m.NetSocket = ""
	got := strings.Join(qemuArgs(Tools{Machine: "q35", Arch: "x86_64"}, m), " ")
	if strings.Contains(got, "-netdev") || strings.Contains(got, "virtio-net-pci") {
		t.Fatalf("argv has a NIC without a net socket: %s", got)
	}
	if !strings.Contains(got, "-device vhost-vsock-pci,guest-cid=100002 -qmp unix:/s/qmp.sock,server=on,wait=off") {
		t.Fatalf("vsock or qmp missing: %s", got)
	}
}

func TestPasstArgsForwardDNS(t *testing.T) {
	got := passtArgs("/s/net.sock", "/s/passt.pid")
	want := strings.Fields(`--foreground --one-off --ipv4-only --no-map-gw -t none -u none -a 10.0.2.15 -n 24 -g 10.0.2.2 --dns-forward 10.0.2.3 --socket /s/net.sock --pid /s/passt.pid --quiet`)
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
	for _, bad := range []string{"-T", "-U"} {
		if slices.Contains(got, bad) {
			t.Fatalf("unexpected inbound forward %s", bad)
		}
	}
}

func TestVirtiofsdArgsReadonly(t *testing.T) {
	rw := virtiofsdArgs("/s/fs0.sock", "/d", false)
	if !slices.Equal(rw, []string{"--socket-path=/s/fs0.sock", "--shared-dir=/d", "--sandbox=none"}) {
		t.Fatalf("rw = %q", rw)
	}
	ro := virtiofsdArgs("/s/fs0.sock", "/d", true)
	if ro[len(ro)-1] != "--readonly" || len(ro) != 4 {
		t.Fatalf("ro = %q", ro)
	}
}

func TestSocketPathsFitSunPath(t *testing.T) {
	dir := "/" + strings.Repeat("d", 63)
	cid := cidBase + cidSpan - 1
	paths := []string{netSocket(dir, cid), qmpSocket(dir, cid), passtPidfile(dir, cid), shareSocket(dir, cid, 31)}
	for _, p := range paths {
		if len(p) >= 108 {
			t.Errorf("%q is %d bytes", p, len(p))
		}
	}
}
