// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command op-guest-bundle builds the VM guest bundle for one architecture
// from the inputs server-agent/guest/fetch.sh prepares (the pinned Alpine
// linux-virt kernel package, a static mke2fs and SOURCES) and an op-guest
// binary. It writes <out>/<arch>/{vmlinuz,initramfs,guest.json,SOURCES} and
// <out>/op-guest-linux-<arch>.tar.gz, and prints the bundle hashes in the
// form the agent build compiles in (-X
// op-ai-server-agent/internal/vmguest.expectedHashes=<printed line>).
package main

import (
	"flag"
	"fmt"
	"io"
	"op-ai-server-agent/internal/vmguest"
	"os"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("op-guest-bundle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o vmguest.BundleOptions
	fs.StringVar(&o.Arch, "arch", "", "GOARCH of the bundle: amd64 or arm64")
	fs.StringVar(&o.Version, "version", "", "agent version, written to guest.json")
	fs.StringVar(&o.InputsDir, "inputs", "", "directory with linux-virt.apk, mke2fs and SOURCES for -arch")
	fs.StringVar(&o.OutDir, "out", "", "output directory")
	fs.StringVar(&o.OpGuest, "opguest", "", "op-guest binary built for -arch")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "op-guest-bundle: unexpected arguments %v\n", fs.Args())
		return 2
	}
	h, err := vmguest.BuildBundle(o)
	if err != nil {
		fmt.Fprintf(stderr, "op-guest-bundle: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, h.LDFlag())
	return 0
}
