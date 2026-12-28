package workload

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/sample"
	"strings"
	"testing"
)

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

func qemuOpts() Options {
	return Options{
		AllowQEMU: true, GOOS: "linux", GOARCH: "arm64",
		// Only the device nodes exist; the libexec fallbacks do not.
		Stat: func(p string) (fs.FileInfo, error) {
			if strings.HasPrefix(p, "/dev/") {
				return nil, nil
			}
			return nil, fs.ErrNotExist
		},
		OpenRW:   func(string) (io.Closer, error) { return nopCloser{}, nil },
		LookPath: func(string) (string, error) { return "/usr/bin/qemu", nil },
		Version: func(context.Context, string) (string, error) {
			return "QEMU emulator version 9.1.0\nCopyright (c) 2003-2024\n", nil
		},
		Run: func(_ context.Context, _ string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "-machine" {
				return "Supported machines are:\nvirt                 QEMU 9.1 ARM Virtual Machine\nq35                  Standard PC (Q35)\n", nil
			}
			return "Usage: virtiofsd\n  --readonly  Mark the filesystem read-only\n", nil
		},
		GuestCheck: func(context.Context) string { return "" },
	}
}

func qemuCaps(o Options) *sample.WorkloadKindCaps {
	return New(o).Caps(context.Background()).QEMU
}

func TestQEMUUsable(t *testing.T) {
	o := qemuOpts()
	var looked string
	o.LookPath = func(n string) (string, error) {
		if strings.HasPrefix(n, "qemu") {
			looked = n
		}
		return "/usr/bin/q", nil
	}
	q := qemuCaps(o)
	if !q.Available || q.Version != "QEMU emulator version 9.1.0" || looked != "qemu-system-aarch64" {
		t.Fatalf("qemu = %+v looked=%q", q, looked)
	}
}

func TestQEMUReasons(t *testing.T) {
	cases := map[string]func(*Options){
		"kvm_missing": func(o *Options) {
			o.Stat = func(string) (fs.FileInfo, error) { return nil, fs.ErrNotExist }
		},
		"kvm_no_access": func(o *Options) {
			o.OpenRW = func(string) (io.Closer, error) { return nil, fs.ErrPermission }
		},
		"qemu_binary_missing": func(o *Options) {
			o.LookPath = func(string) (string, error) { return "", errors.New("nope") }
		},
		"unsupported_os": func(o *Options) { o.GOOS = "darwin" },
	}
	for want, mod := range cases {
		o := qemuOpts()
		mod(&o)
		q := qemuCaps(o)
		if q.Available || !q.Allowed || q.Reason != want {
			t.Errorf("%s: qemu = %+v", want, q)
		}
		noSlash(t, q)
	}
}

func TestQEMULongVersionTruncated(t *testing.T) {
	o := qemuOpts()
	long := ""
	for range 100 {
		long += "x"
	}
	o.Version = func(context.Context, string) (string, error) { return long, nil }
	if v := qemuCaps(o).Version; len(v) != 64 {
		t.Fatalf("version length %d", len(v))
	}
}

func vmReason(t *testing.T, o Options) (VMHost, string) {
	t.Helper()
	return New(o).VMHost(context.Background())
}

func TestQEMUBinaryOrder(t *testing.T) {
	o := qemuOpts()
	o.GOARCH = "amd64"
	o.LookPath = func(n string) (string, error) {
		if n == "qemu-system-x86_64" {
			return "/opt/q/qemu-system-x86_64", nil
		}
		return "/usr/bin/" + n, nil
	}
	if h, r := vmReason(t, o); r != "" || h.QEMU != "/opt/q/qemu-system-x86_64" {
		t.Fatalf("host=%+v reason=%q", h, r)
	}
	// Without it, libexec wins over a PATH qemu-kvm.
	o.LookPath = func(n string) (string, error) {
		if n == "qemu-kvm" {
			return "/usr/bin/qemu-kvm", nil
		}
		if n == "qemu-system-x86_64" {
			return "", errors.New("nope")
		}
		return "/usr/bin/" + n, nil
	}
	base := o.Stat
	o.Stat = func(p string) (fs.FileInfo, error) {
		if p == "/usr/libexec/qemu-kvm" {
			return nil, nil
		}
		return base(p)
	}
	if h, _ := vmReason(t, o); h.QEMU != "/usr/libexec/qemu-kvm" {
		t.Fatalf("libexec: %+v", h)
	}
	o.Stat = base
	if h, r := vmReason(t, o); r != "" || h.QEMU != "/usr/bin/qemu-kvm" {
		t.Fatalf("path qemu-kvm: host=%+v reason=%q", h, r)
	}
}

func TestQEMUFindsLibexecQemuKVM(t *testing.T) {
	o := qemuOpts()
	o.GOARCH = "amd64"
	o.LookPath = func(n string) (string, error) {
		if n == "qemu-system-x86_64" || n == "qemu-kvm" {
			return "", errors.New("nope")
		}
		return "/usr/bin/" + n, nil
	}
	o.Stat = func(p string) (fs.FileInfo, error) {
		if strings.HasPrefix(p, "/dev/") || p == "/usr/libexec/qemu-kvm" {
			return nil, nil
		}
		return nil, fs.ErrNotExist
	}
	h, r := vmReason(t, o)
	if h.QEMU != "/usr/libexec/qemu-kvm" || r != "" || !qemuCaps(o).Available {
		t.Fatalf("host=%+v reason=%q", h, r)
	}
	if h.Arch != "x86_64" || h.Machine != "q35" {
		t.Fatalf("arch/machine = %+v", h)
	}
}

func TestQEMUMachineUnsupported(t *testing.T) {
	for goarch, listed := range map[string]string{"amd64": "pc-q35-9.1 something\nvirt x\n", "arm64": "q35 x\nvirt-9.1 x\n"} {
		o := qemuOpts()
		o.GOARCH = goarch
		o.Run = func(context.Context, string, ...string) (string, error) { return listed, nil }
		if q := qemuCaps(o); q.Available || q.Reason != ReasonMachineUnsupported {
			t.Errorf("%s: %+v", goarch, q)
		}
	}
	o := qemuOpts()
	o.Run = func(context.Context, string, ...string) (string, error) { return "", errors.New("boom") }
	if q := qemuCaps(o); q.Reason != ReasonMachineUnsupported {
		t.Errorf("run error: %+v", q)
	}
}

func TestQEMUVersionBelow72IsMachineUnsupported(t *testing.T) {
	for v, want := range map[string]string{
		"QEMU emulator version 7.1.0": ReasonMachineUnsupported,
		"QEMU emulator version 6.2.0": ReasonMachineUnsupported,
		"QEMU emulator version 7.2.0": "",
		"QEMU emulator version 8.0.1": "",
		// An unreadable version fails closed: 7.2 cannot be shown.
		"qemu-kvm (custom build)": ReasonMachineUnsupported,
		"":                        ReasonMachineUnsupported,
	} {
		o := qemuOpts()
		o.Version = func(context.Context, string) (string, error) { return v, nil }
		if q := qemuCaps(o); q.Reason != want {
			t.Errorf("%s: reason %q, want %q", v, q.Reason, want)
		}
	}
}

func TestQEMUVersionErrorIsMachineUnsupported(t *testing.T) {
	o := qemuOpts()
	o.Version = func(context.Context, string) (string, error) { return "", errors.New("exit status 1") }
	if q := qemuCaps(o); q.Reason != ReasonMachineUnsupported {
		t.Fatalf("unreadable version: %+v, want machine_unsupported", q)
	}
}

func TestQEMUVhostVsock(t *testing.T) {
	o := qemuOpts()
	base := o.Stat
	o.Stat = func(p string) (fs.FileInfo, error) {
		if p == "/dev/vhost-vsock" {
			return nil, fs.ErrNotExist
		}
		return base(p)
	}
	if q := qemuCaps(o); q.Reason != ReasonVhostVsockMissing {
		t.Fatalf("missing: %+v", q)
	}
	o = qemuOpts()
	o.OpenRW = func(p string) (io.Closer, error) {
		if p == "/dev/vhost-vsock" {
			return nil, fs.ErrPermission
		}
		return nopCloser{}, nil
	}
	if q := qemuCaps(o); q.Reason != ReasonVhostVsockNoAccess {
		t.Fatalf("no access: %+v", q)
	}
}

func TestQEMUVirtiofsdLocations(t *testing.T) {
	notOnPath := func(n string) (string, error) {
		if n == "virtiofsd" {
			return "", errors.New("nope")
		}
		return "/usr/bin/" + n, nil
	}
	for _, loc := range []string{"/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd"} {
		o := qemuOpts()
		o.LookPath = notOnPath
		base := o.Stat
		o.Stat = func(p string) (fs.FileInfo, error) {
			if p == loc {
				return nil, nil
			}
			return base(p)
		}
		if h, r := vmReason(t, o); r != "" || h.Virtiofsd != loc {
			t.Errorf("%s: host=%+v reason=%q", loc, h, r)
		}
	}
	o := qemuOpts()
	o.LookPath = func(n string) (string, error) { return "/usr/bin/" + n, nil }
	if h, _ := vmReason(t, o); h.Virtiofsd != "/usr/bin/virtiofsd" {
		t.Errorf("PATH: %+v", h)
	}
	o.LookPath = notOnPath
	if q := qemuCaps(o); q.Reason != ReasonVirtiofsdMissing {
		t.Errorf("none: %+v", q)
	}
	o = qemuOpts()
	runMachine := o.Run
	o.Run = func(ctx context.Context, bin string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "--help" {
			return "Usage: virtiofsd (old C implementation)\n", nil
		}
		return runMachine(ctx, bin, args...)
	}
	if q := qemuCaps(o); q.Reason != ReasonVirtiofsdMissing {
		t.Errorf("no --readonly: %+v", q)
	}
}

func TestQEMUPasstMissing(t *testing.T) {
	o := qemuOpts()
	o.LookPath = func(n string) (string, error) {
		if n == "passt" {
			return "", errors.New("nope")
		}
		return "/usr/bin/" + n, nil
	}
	if q := qemuCaps(o); q.Reason != ReasonPasstMissing {
		t.Fatalf("%+v", q)
	}
}

func TestQEMUGuestCheck(t *testing.T) {
	o := qemuOpts()
	o.GuestCheck = nil
	if q := qemuCaps(o); q.Reason != ReasonGuestMissing || q.Available {
		t.Fatalf("nil: %+v", q)
	}
	o.GuestCheck = func(context.Context) string { return ReasonGuestMismatch }
	if q := qemuCaps(o); q.Reason != ReasonGuestMismatch || q.Available {
		t.Fatalf("mismatch: %+v", q)
	}
	o.GuestCheck = func(context.Context) string { return "" }
	if q := qemuCaps(o); !q.Available || q.Reason != "" {
		t.Fatalf("ok: %+v", q)
	}
}

func TestQEMUCheckOrder(t *testing.T) {
	// Every check fails; each row fixes one and asserts the next reason.
	var (
		linux, kvmStat, kvmOpen, binary, machine bool
		vsockStat, vsockOpen, vfsd, passt, guest bool
	)
	build := func() Options {
		o := Options{AllowQEMU: true, GOARCH: "amd64"}
		if linux {
			o.GOOS = "linux"
		} else {
			o.GOOS = "darwin"
		}
		o.Stat = func(p string) (fs.FileInfo, error) {
			if (p == kvmDevice && kvmStat) || (p == vhostVsockDev && vsockStat) {
				return nil, nil
			}
			return nil, fs.ErrNotExist
		}
		o.OpenRW = func(p string) (io.Closer, error) {
			if (p == kvmDevice && kvmOpen) || (p == vhostVsockDev && vsockOpen) {
				return nopCloser{}, nil
			}
			return nil, fs.ErrPermission
		}
		o.LookPath = func(n string) (string, error) {
			if (strings.HasPrefix(n, "qemu") && binary) || (n == "virtiofsd" && vfsd) || (n == "passt" && passt) {
				return "/usr/bin/" + n, nil
			}
			return "", errors.New("nope")
		}
		o.Version = func(context.Context, string) (string, error) { return "QEMU emulator version 9.1.0", nil }
		o.Run = func(_ context.Context, _ string, args ...string) (string, error) {
			if args[0] == "-machine" {
				if machine {
					return "q35 Standard PC\n", nil
				}
				return "none empty\n", nil
			}
			return "--readonly\n", nil
		}
		if guest {
			o.GuestCheck = func(context.Context) string { return "" }
		}
		return o
	}
	steps := []struct {
		fix  func()
		want string
	}{
		{func() {}, ReasonUnsupportedOS},
		{func() { linux = true }, ReasonKVMMissing},
		{func() { kvmStat = true }, ReasonKVMNoAccess},
		{func() { kvmOpen = true }, ReasonQEMUBinaryMissing},
		{func() { binary = true }, ReasonMachineUnsupported},
		{func() { machine = true }, ReasonVhostVsockMissing},
		{func() { vsockStat = true }, ReasonVhostVsockNoAccess},
		{func() { vsockOpen = true }, ReasonVirtiofsdMissing},
		{func() { vfsd = true }, ReasonPasstMissing},
		{func() { passt = true }, ReasonGuestMissing},
		{func() { guest = true }, ""},
	}
	for i, s := range steps {
		s.fix()
		q := qemuCaps(build())
		if q.Reason != s.want || q.Available != (s.want == "") {
			t.Fatalf("step %d: reason %q available %v, want %q", i, q.Reason, q.Available, s.want)
		}
	}
}

func TestVMHostNotAllowed(t *testing.T) {
	o := qemuOpts()
	o.AllowQEMU = false
	o.AllowDocker = true
	if _, r := vmReason(t, o); r != ReasonNotAllowed {
		t.Fatalf("reason %q", r)
	}
}

func TestCapsReportRequireVM(t *testing.T) {
	o := qemuOpts()
	o.RequireVM = true
	if !New(o).Caps(context.Background()).RequireVM {
		t.Fatal("RequireVM not reported")
	}
	o.RequireVM = false
	if New(o).Caps(context.Background()).RequireVM {
		t.Fatal("RequireVM reported without the setting")
	}
}
