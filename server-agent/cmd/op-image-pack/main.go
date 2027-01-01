// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command op-image-pack packs the reference workload images for the
// agent-builder. It has three subcommands:
//
//	op-image-pack pack -descriptor <image.json> -rootfs <platform>=<dir> | -rootfs-tar <platform>=<tar> -out <dir> -entry <f>
//	op-image-pack manifest -entries <dir> -built-at <t> -git-revision <r> -out <manifest.json>
//	op-image-pack docker-archive -layout <dir> -platform <platform> -tag <ref> -out <tar>
//
// pack writes the canonical OCI layout of one image into -out and its
// manifest entry into -entry. -rootfs and -rootfs-tar repeat, one per
// platform. A pack that fails still writes an entry, with an error code, and
// exits 0, so the agent binaries are still built.
//
// manifest collects the *.json entries of -entries, sorted by image name,
// into the schema 1 build manifest, written through a temporary file and a
// rename with mode 0644.
//
// docker-archive writes one platform of a packed layout as the archive
// docker load reads on the classic image store, tagged <ref>, through a
// temporary file and a rename. CI loads the packed image with it.
//
// Usage errors exit 2; a manifest, entry or archive that cannot be written
// exits 1.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"op-ai-server-agent/internal/imagepack"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
)

const usage = "usage: op-image-pack pack|manifest|docker-archive [flags]"

func main() { os.Exit(run(os.Args[1:], os.Stderr)) }

func run(args []string, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "pack":
		return runPack(args[1:], stderr)
	case "manifest":
		return runManifest(args[1:], stderr)
	case "docker-archive":
		return runDockerArchive(args[1:], stderr)
	}
	fmt.Fprintln(stderr, usage)
	return 2
}

func runPack(args []string, stderr io.Writer) int {
	fl := flag.NewFlagSet("pack", flag.ContinueOnError)
	fl.SetOutput(stderr)
	descriptor := fl.String("descriptor", "", "the image descriptor (image.json)")
	out := fl.String("out", "", "the layout directory to write; absent or empty")
	entryFile := fl.String("entry", "", "the manifest entry file to write")
	var inputs []imagepack.Input
	rootfs := func(tar bool) func(string) error {
		return func(v string) error {
			platform, src, ok := strings.Cut(v, "=")
			if !ok || platform == "" || src == "" {
				return errors.New("want <platform>=<path>")
			}
			in := imagepack.Input{Platform: platform, RootfsDir: src}
			if tar {
				in = imagepack.Input{Platform: platform, RootfsTar: src}
			}
			inputs = append(inputs, in)
			return nil
		}
	}
	fl.Func("rootfs", "`platform=dir`: a root filesystem directory (repeatable)", rootfs(false))
	fl.Func("rootfs-tar", "`platform=tar`: a root filesystem tar (repeatable)", rootfs(true))
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *descriptor == "" || *out == "" || *entryFile == "" || len(inputs) == 0 || fl.NArg() > 0 {
		fmt.Fprintln(stderr, "op-image-pack pack: -descriptor, -out, -entry and at least one -rootfs or -rootfs-tar are required")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	entry := pack(ctx, *descriptor, inputs, *out, stderr)
	raw, err := json.Marshal(entry)
	if err == nil {
		err = writeAtomic(*entryFile, append(raw, '\n'))
	}
	if err != nil {
		fmt.Fprintf(stderr, "op-image-pack pack: writing the entry: %v\n", err)
		return 1
	}
	return 0
}

// pack packs one image and returns its manifest entry, which carries an
// error code when the pack failed. Without a readable descriptor the entry
// is named after the out directory, which build-agents.sh names after the
// image.
func pack(ctx context.Context, descriptor string, inputs []imagepack.Input, out string, stderr io.Writer) imagepack.ManifestEntry {
	d, err := imagepack.ReadDescriptor(descriptor)
	if err != nil {
		fmt.Fprintf(stderr, "op-image-pack pack: reading the descriptor: %v\n", err)
		return imagepack.ErrorEntry(filepath.Base(filepath.Clean(out)), err)
	}
	img, err := imagepack.Pack(ctx, d, inputs, out)
	if err != nil {
		e := imagepack.ErrorEntry(d.Name, err)
		fmt.Fprintf(stderr, "op-image-pack pack: %s: %s: %v\n", d.Name, e.Error, err)
		return e
	}
	fmt.Fprintf(stderr, "op-image-pack pack: %s: %s\n", d.Name, img.IndexDigest)
	return imagepack.EntryOf(d, img, out)
}

func runManifest(args []string, stderr io.Writer) int {
	fl := flag.NewFlagSet("manifest", flag.ContinueOnError)
	fl.SetOutput(stderr)
	entries := fl.String("entries", "", "the directory of *.json entries written by pack")
	builtAt := fl.String("built-at", "", "the build time")
	gitRevision := fl.String("git-revision", "", "the git revision of the build; may be empty")
	out := fl.String("out", "", "the manifest file to write")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *entries == "" || *builtAt == "" || *out == "" || fl.NArg() > 0 {
		fmt.Fprintln(stderr, "op-image-pack manifest: -entries, -built-at and -out are required")
		return 2
	}
	images, err := readEntries(*entries)
	if err != nil {
		fmt.Fprintf(stderr, "op-image-pack manifest: %v\n", err)
		return 1
	}
	raw, err := json.Marshal(imagepack.Manifest{
		Schema: imagepack.ManifestSchema, BuiltAt: *builtAt, GitRevision: *gitRevision, Images: images,
	})
	if err == nil {
		err = writeAtomic(*out, append(raw, '\n'))
	}
	if err != nil {
		fmt.Fprintf(stderr, "op-image-pack manifest: writing the manifest: %v\n", err)
		return 1
	}
	return 0
}

func runDockerArchive(args []string, stderr io.Writer) int {
	fl := flag.NewFlagSet("docker-archive", flag.ContinueOnError)
	fl.SetOutput(stderr)
	layout := fl.String("layout", "", "the packed layout directory")
	platform := fl.String("platform", "", "the platform to write (linux/amd64 or linux/arm64)")
	tag := fl.String("tag", "", "the reference docker load tags the image with")
	out := fl.String("out", "", "the archive to write")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *layout == "" || *platform == "" || *tag == "" || *out == "" || fl.NArg() > 0 {
		fmt.Fprintln(stderr, "op-image-pack docker-archive: -layout, -platform, -tag and -out are required")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := writeFileAtomic(*out, func(w io.Writer) error {
		return imagepack.WriteDockerArchive(ctx, *layout, *platform, *tag, w)
	})
	if err != nil {
		fmt.Fprintf(stderr, "op-image-pack docker-archive: %v\n", err)
		return 1
	}
	return 0
}

// readEntries reads every *.json entry in dir, sorted by image name.
func readEntries(dir string) ([]imagepack.ManifestEntry, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	images := make([]imagepack.ManifestEntry, 0, len(files))
	for _, f := range files {
		if f.IsDir() || filepath.Ext(f.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			return nil, err
		}
		var e imagepack.ManifestEntry
		if err := json.Unmarshal(raw, &e); err != nil {
			return nil, fmt.Errorf("entry %s: %w", f.Name(), err)
		}
		images = append(images, e)
	}
	slices.SortStableFunc(images, func(a, b imagepack.ManifestEntry) int { return strings.Compare(a.Name, b.Name) })
	return images, nil
}

// writeAtomic writes data to name through a temporary file in the same
// directory and a rename, with mode 0644, so a reader never sees half a file.
func writeAtomic(name string, data []byte) error {
	return writeFileAtomic(name, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// writeFileAtomic is writeAtomic with the content streamed by write.
func writeFileAtomic(name string, write func(io.Writer) error) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(name), "."+filepath.Base(name)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = write(tmp); err != nil {
		return err
	}
	if err = tmp.Chmod(0o644); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), name)
}
