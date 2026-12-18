package workload

import (
	"context"
	"op-ai-server-agent/internal/sample"
	"strings"
)

const kvmDevice = "/dev/kvm"

func qemuArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	}
	return goarch
}

func (p *Prober) probeQEMU(ctx context.Context) *sample.WorkloadKindCaps {
	k := &sample.WorkloadKindCaps{Allowed: true}
	if p.o.GOOS != "linux" {
		k.Reason = ReasonUnsupportedOS
		return k
	}
	if _, err := p.o.Stat(kvmDevice); err != nil {
		k.Reason = ReasonKVMMissing
		return k
	}
	f, err := p.o.OpenRW(kvmDevice)
	if err != nil {
		k.Reason = ReasonKVMNoAccess
		return k
	}
	_ = f.Close()
	bin, err := p.o.LookPath("qemu-system-" + qemuArch(p.o.GOARCH))
	if err != nil {
		k.Reason = ReasonQEMUBinaryMissing
		return k
	}
	k.Available = true
	if out, err := p.o.Version(ctx, bin); err == nil {
		first, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
		k.Version = sanitizeVersion(strings.TrimSpace(first))
	}
	return k
}
