package workload

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/sample"
	"testing"
)

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

func qemuOpts() Options {
	return Options{
		AllowQEMU: true, GOOS: "linux", GOARCH: "arm64",
		Stat:     func(string) (fs.FileInfo, error) { return nil, nil },
		OpenRW:   func(string) (io.Closer, error) { return nopCloser{}, nil },
		LookPath: func(string) (string, error) { return "/usr/bin/qemu", nil },
		Version: func(context.Context, string) (string, error) {
			return "QEMU emulator version 9.1.0\nCopyright (c) 2003-2024\n", nil
		},
	}
}

func qemuCaps(o Options) *sample.WorkloadKindCaps {
	return New(o).Caps(context.Background()).QEMU
}

func TestQEMUUsable(t *testing.T) {
	o := qemuOpts()
	var looked string
	o.LookPath = func(n string) (string, error) { looked = n; return "/usr/bin/q", nil }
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
