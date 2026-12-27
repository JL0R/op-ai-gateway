package workload

import (
	"context"
	"op-ai-server-agent/internal/sample"
	"regexp"
	"strconv"
	"strings"
)

const (
	kvmDevice       = "/dev/kvm"
	vhostVsockDev   = "/dev/vhost-vsock"
	libexecQEMUKVM  = "/usr/libexec/qemu-kvm"
	minQEMUMajor    = 7
	minQEMUMinor    = 2 // -netdev stream needs QEMU 7.2
)

var (
	qemuVersionRE      = regexp.MustCompile(`^QEMU emulator version (\d+)\.(\d+)`)
	virtiofsdFallbacks = []string{"/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd"}
)

func qemuArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	}
	return goarch
}

// qemuMachine is the machine type the VM runtime uses on goarch.
func qemuMachine(goarch string) string {
	if goarch == "arm64" {
		return "virt"
	}
	return "q35"
}

// findQEMU resolves the binary: qemu-system-<arch> on PATH, else the
// distribution's /usr/libexec/qemu-kvm, else qemu-kvm on PATH.
func (p *Prober) findQEMU() (string, bool) {
	if bin, err := p.o.LookPath("qemu-system-" + qemuArch(p.o.GOARCH)); err == nil {
		return bin, true
	}
	if _, err := p.o.Stat(libexecQEMUKVM); err == nil {
		return libexecQEMUKVM, true
	}
	if bin, err := p.o.LookPath("qemu-kvm"); err == nil {
		return bin, true
	}
	return "", false
}

// findVirtiofsd resolves virtiofsd on PATH, then the known libexec paths.
func (p *Prober) findVirtiofsd() (string, bool) {
	if bin, err := p.o.LookPath("virtiofsd"); err == nil {
		return bin, true
	}
	for _, c := range virtiofsdFallbacks {
		if _, err := p.o.Stat(c); err == nil {
			return c, true
		}
	}
	return "", false
}

// machineAndVersionOK reports whether bin is at least QEMU 7.2 and has the
// VM machine type. A version line that cannot be read fails the check
// (fail closed): nothing shows the binary has -netdev stream.
func (p *Prober) machineAndVersionOK(ctx context.Context, bin, machine, version string) bool {
	m := qemuVersionRE.FindStringSubmatch(version)
	if m == nil {
		return false
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < minQEMUMajor || (major == minQEMUMajor && minor < minQEMUMinor) {
		return false
	}
	out, err := p.o.Run(ctx, bin, "-machine", "help")
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == machine {
			return true
		}
	}
	return false
}

// probeQEMU checks, in order: OS, /dev/kvm, the QEMU binary, its machine type
// and version, vhost-vsock, virtiofsd, passt, then the guest bundle. The first
// failing check names the reason.
func (p *Prober) probeQEMU(ctx context.Context) (*sample.WorkloadKindCaps, VMHost) {
	k := &sample.WorkloadKindCaps{Allowed: true}
	host := VMHost{Arch: qemuArch(p.o.GOARCH), Machine: qemuMachine(p.o.GOARCH)}
	if p.o.GOOS != "linux" {
		k.Reason = ReasonUnsupportedOS
		return k, host
	}
	if _, err := p.o.Stat(kvmDevice); err != nil {
		k.Reason = ReasonKVMMissing
		return k, host
	}
	f, err := p.o.OpenRW(kvmDevice)
	if err != nil {
		k.Reason = ReasonKVMNoAccess
		return k, host
	}
	_ = f.Close()
	bin, ok := p.findQEMU()
	if !ok {
		k.Reason = ReasonQEMUBinaryMissing
		return k, host
	}
	host.QEMU = bin
	var version string
	if out, err := p.o.Version(ctx, bin); err == nil {
		first, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
		first = strings.TrimSpace(first)
		version = first
		k.Version = sanitizeVersion(first)
	}
	if !p.machineAndVersionOK(ctx, bin, host.Machine, version) {
		k.Reason = ReasonMachineUnsupported
		return k, host
	}
	if _, err := p.o.Stat(vhostVsockDev); err != nil {
		k.Reason = ReasonVhostVsockMissing
		return k, host
	}
	vf, err := p.o.OpenRW(vhostVsockDev)
	if err != nil {
		k.Reason = ReasonVhostVsockNoAccess
		return k, host
	}
	_ = vf.Close()
	vfsd, ok := p.findVirtiofsd()
	if !ok {
		k.Reason = ReasonVirtiofsdMissing
		return k, host
	}
	if out, err := p.o.Run(ctx, vfsd, "--help"); err != nil || !strings.Contains(out, "--readonly") {
		k.Reason = ReasonVirtiofsdMissing
		return k, host
	}
	host.Virtiofsd = vfsd
	passt, err := p.o.LookPath("passt")
	if err != nil {
		k.Reason = ReasonPasstMissing
		return k, host
	}
	host.Passt = passt
	if p.o.GuestCheck == nil {
		k.Reason = ReasonGuestMissing
		return k, host
	}
	if r := p.o.GuestCheck(ctx); r != "" {
		k.Reason = r
		return k, host
	}
	k.Available = true
	return k, host
}
