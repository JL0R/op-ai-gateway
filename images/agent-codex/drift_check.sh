#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Checks that the Docker-built agent image and the packed reference image have not drifted:
#
#   drift_check.sh <image> <image.json> <packed layout dir>
#   drift_check.sh --self-test
#
# 1. docker image inspect <image> against the descriptor: Entrypoint, User and WorkingDir
#    equal, Env equal as sets, the descriptor's labels a subset of the image's.
# 2. The docker export listing of <image> against the packed layer of the layout for the
#    image's platform: path, type, mode, uid, gid, size and link target of every entry; a
#    hard link lists as the entry it names, through any chain of links. The export is packed with op-image-pack first,
#    so VolatilePaths are stripped exactly as in the packed layer. The paths a container's init layer adds
#    (/.dockerenv, /etc/hostname, /etc/hosts, /etc/resolv.conf, /etc/mtab, /dev, /proc,
#    /sys) are left out on both sides.
#
# Exit 0: no drift; 1: drift; 2: usage or tool error. Needs docker and python3. The packer
# is $OP_IMAGE_PACK; unset, it is built from server-agent/ with go. --self-test runs the
# check against a stub docker and small root filesystems and never touches Docker.

here=$(cd "$(dirname "$0")" && pwd)

die() {
	echo "drift_check: $*" >&2
	exit 2
}

# packer: prints the op-image-pack binary, building it into $1 when OP_IMAGE_PACK is unset.
packer() {
	if [ -n "${OP_IMAGE_PACK:-}" ]; then
		printf '%s\n' "$OP_IMAGE_PACK"
		return 0
	fi
	(cd "$here/../../server-agent" && go build -o "$1/op-image-pack" ./cmd/op-image-pack) || return 1
	printf '%s\n' "$1/op-image-pack"
}

# compare <config.json> <descriptor> <exported layout> <packed layout> <platform>
compare() {
	python3 - "$@" <<'PY'
import gzip, json, os, sys, tarfile

RUNTIME = {".dockerenv", "etc/hostname", "etc/hosts", "etc/resolv.conf", "etc/mtab"}
RUNTIME_TREES = ("dev", "proc", "sys")
TYPES = {tarfile.REGTYPE: "file", tarfile.DIRTYPE: "dir", tarfile.SYMTYPE: "symlink",
         tarfile.LNKTYPE: "hardlink", tarfile.FIFOTYPE: "fifo"}


def config_drift(config_file, descriptor_file):
    with open(config_file) as f:
        cfg = json.load(f) or {}
    with open(descriptor_file) as f:
        want = json.load(f)
    wcfg = want.get("config", {})
    drift = []
    for key in ("Entrypoint", "User", "WorkingDir"):
        got, exp = cfg.get(key) or None, wcfg.get(key) or None
        if got != exp:
            drift.append("config %s: image %s, descriptor %s" % (key, json.dumps(got), json.dumps(exp)))
    got_env, want_env = set(cfg.get("Env") or []), set(wcfg.get("Env") or [])
    drift += ["config Env: descriptor only: %s" % e for e in sorted(want_env - got_env)]
    drift += ["config Env: image only: %s" % e for e in sorted(got_env - want_env)]
    labels = cfg.get("Labels") or {}
    for k, v in sorted((want.get("labels") or {}).items()):
        if labels.get(k) != v:
            drift.append("label %s: image %s, descriptor %s" % (k, json.dumps(labels.get(k)), json.dumps(v)))
    return drift


def blob(layout, digest):
    return os.path.join(layout, "blobs", "sha256", digest.split(":", 1)[1])


def listing(layout, platform):
    """path -> "type mode uid gid size link" of the platform's layers, init-layer paths left out."""
    with open(os.path.join(layout, "index.json")) as f:
        top = json.load(f)
    with open(blob(layout, top["manifests"][0]["digest"])) as f:
        index = json.load(f)
    os_, arch = platform.split("/")[:2]
    for m in index["manifests"]:
        p = m.get("platform") or {}
        if p.get("os") == os_ and p.get("architecture") == arch:
            break
    else:
        raise ValueError("%s has no %s image" % (layout, platform))
    with open(blob(layout, m["digest"])) as f:
        manifest = json.load(f)
    out, seen = {}, {}
    for layer in manifest["layers"]:
        with tarfile.open(blob(layout, layer["digest"]), "r:*") as tf:
            for ti in tf:
                name = ti.name.rstrip("/")
                if ti.type == tarfile.LNKTYPE and ti.linkname in seen:
                    # A hard link lists as the entry it names (a file, a symlink, ...):
                    # one build may write a copy where the other writes a link. seen
                    # holds resolved entries, so a link to a link resolves too.
                    ti = seen[ti.linkname]
                seen[name] = ti
                if name in RUNTIME or name.split("/")[0] in RUNTIME_TREES:
                    continue
                kind = TYPES.get(ti.type, "type-%r" % ti.type)
                link = ti.linkname if ti.type in (tarfile.SYMTYPE, tarfile.LNKTYPE) else ""
                size = ti.size if ti.type == tarfile.REGTYPE else 0
                out[name] = "%s mode=%04o uid=%d gid=%d size=%d link=%s" % (kind, ti.mode, ti.uid, ti.gid, size, link)
    return out


def main(config_file, descriptor_file, exported, packed, platform):
    drift = config_drift(config_file, descriptor_file)
    image, packed_list = listing(exported, platform), listing(packed, platform)
    for name in sorted(set(image) | set(packed_list)):
        a, b = image.get(name), packed_list.get(name)
        if a != b:
            drift.append("/%s: image %s, packed %s" % (name, a or "absent", b or "absent"))
    for line in drift[:200]:
        print("DRIFT " + line)
    if len(drift) > 200:
        print("DRIFT ... and %d more" % (len(drift) - 200))
    return 1 if drift else 0


try:
    rc = main(*sys.argv[1:])
except Exception as e:  # a tool error, never drift
    print("drift_check: %s" % e, file=sys.stderr)
    rc = 2
sys.exit(rc)
PY
}

# check <image> <descriptor> <packed layout>
check() {
	image=$1 descriptor=$2 packed=$3
	[ -f "$descriptor" ] || die "no descriptor $descriptor"
	[ -f "$packed/index.json" ] || die "no layout at $packed"
	work=$(mktemp -d "${TMPDIR:-/tmp}/drift.XXXXXX") || die "mktemp failed"
	cid=""
	trap 'if [ -n "$cid" ]; then docker rm -f "$cid" >/dev/null 2>&1; fi; rm -rf "$work"' EXIT
	trap 'exit 2' INT TERM
	pack=$(packer "$work") || die "cannot build op-image-pack"
	docker image inspect --format '{{json .Config}}' "$image" > "$work/config.json" || die "docker image inspect $image failed"
	platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image") || die "docker image inspect $image failed"
	cid=$(docker create "$image") || die "docker create $image failed"
	docker export -o "$work/export.tar" "$cid" || die "docker export failed"
	"$pack" pack -descriptor "$descriptor" -rootfs-tar "$platform=$work/export.tar" -out "$work/exported" -entry "$work/entry.json" ||
		die "op-image-pack pack failed"
	# A failed pack still writes an entry (with an error code) and exits 0.
	[ -f "$work/exported/index.json" ] || die "packing the export failed: $(cat "$work/entry.json")"
	compare "$work/config.json" "$descriptor" "$work/exported" "$packed" "$platform"
	rc=$?
	case $rc in
	0) echo "ok: $image matches $descriptor and $packed" ;;
	1) echo "FAIL: $image has drifted from $descriptor or $packed" >&2 ;;
	*) die "the comparison failed" ;;
	esac
	return "$rc"
}

# ---- self-test -------------------------------------------------------------------------

# st_rootfs <tar> <mode of usr/local/bin/entrypoint.sh> [extra]: a small root filesystem
# (entrypoint.sh and a copy of it as run.sh, the symlink codex and a second one as
# codex-link, and etc/codex.conf); "extra" makes run.sh and codex-link hard links instead and
# adds what a container export adds on top: the init-layer paths and a
# volatile log file.
st_rootfs() {
	python3 - "$@" <<'PY'
import io, sys, tarfile
out, mode, extra = sys.argv[1], int(sys.argv[2], 8), sys.argv[3:] == ["extra"]
with tarfile.open(out, "w") as tf:
    def add(name, data=b"", kind=tarfile.REGTYPE, m=0o644, uid=0, link=""):
        ti = tarfile.TarInfo(name)
        ti.type, ti.mode, ti.uid, ti.gid, ti.linkname, ti.mtime = kind, m, uid, uid, link, 1700000000
        ti.size = len(data) if kind == tarfile.REGTYPE else 0
        tf.addfile(ti, io.BytesIO(data) if kind == tarfile.REGTYPE else None)
    for d in ("usr", "usr/local", "usr/local/bin", "etc", "var", "var/log"):
        add(d, kind=tarfile.DIRTYPE, m=0o755)
    add("usr/local/bin/entrypoint.sh", b"#!/bin/sh\nexec codex-acp\n", m=mode)
    add("etc/codex.conf", b"model = x\n", m=0o644, uid=1000)
    add("usr/local/bin/codex", kind=tarfile.SYMTYPE, m=0o777, link="codex-vendored")
    if extra:
        # The export links what the packed rootfs copies: a file and a symlink.
        add("usr/local/bin/run.sh", kind=tarfile.LNKTYPE, link="usr/local/bin/entrypoint.sh")
        add("usr/local/bin/codex-link", kind=tarfile.LNKTYPE, link="usr/local/bin/codex")
    else:
        add("usr/local/bin/run.sh", b"#!/bin/sh\nexec codex-acp\n", m=mode)
        add("usr/local/bin/codex-link", kind=tarfile.SYMTYPE, m=0o777, link="codex-vendored")
    if extra:
        add(".dockerenv", m=0o755)
        add("etc/hosts", m=0o755)
        add("etc/mtab", kind=tarfile.SYMTYPE, m=0o777, link="/proc/mounts")
        for d in ("dev", "dev/pts", "proc", "sys"):
            add(d, kind=tarfile.DIRTYPE, m=0o755)
        add("var/log/dpkg.log", b"installed\n")
PY
}

# st_config <file> <user> <label value>: a docker inspect .Config; Env in another order than
# the descriptor's and an extra label, both of which are no drift.
st_config() {
	cat > "$1" <<EOF
{"User":"$2","WorkingDir":"/workspace","Entrypoint":["/usr/local/bin/entrypoint.sh"],
 "Env":["B=2","PATH=/usr/bin:/bin"],"Cmd":null,
 "Labels":{"org.opencontainers.image.version":"$3","org.example.extra":"y"}}
EOF
}

# st_case <name> <want exit> <config user> <label> <export entrypoint mode>
st_case() {
	name=$1 want=$2
	st_config "$st/stub/config.json" "$3" "$4"
	st_rootfs "$st/stub/export.tar" "$5" extra || return 1
	out=$(PATH="$st/bin:$PATH" OP_IMAGE_PACK="$pack" sh "$here/drift_check.sh" op-agent-test:ci "$st/image.json" "$st/packed" 2>&1)
	got=$?
	if [ "$got" -eq "$want" ]; then
		echo "ok   $name (exit $got)"
	else
		echo "FAIL $name: exit $got, want $want" >&2
		printf '%s\n' "$out" >&2
		st_failed=1
	fi
}

self_test() {
	st=$(mktemp -d "${TMPDIR:-/tmp}/drift-st.XXXXXX") || exit 2
	trap 'rm -rf "$st"' EXIT
	trap 'exit 2' INT TERM
	mkdir -p "$st/bin" "$st/stub" || exit 2
	pack=$(packer "$st") || die "cannot build op-image-pack"
	# A stub docker: inspect answers from stub/config.json, export copies stub/export.tar.
	cat > "$st/bin/docker" <<EOF
#!/bin/sh
case "\$1 \$2" in
"image inspect")
	case "\$4" in
	*Os*) echo linux/amd64 ;;
	*) cat "$st/stub/config.json" ;;
	esac ;;
"create "*) echo stubcid ;;
"export -o") cp "$st/stub/export.tar" "\$3" ;;
"rm "*) ;;
*) echo "stub docker: unexpected \$*" >&2; exit 2 ;;
esac
EOF
	chmod +x "$st/bin/docker"
	cat > "$st/image.json" <<'EOF'
{"name":"agent-test","config":{"User":"node","WorkingDir":"/workspace",
 "Entrypoint":["/usr/local/bin/entrypoint.sh"],"Env":["PATH=/usr/bin:/bin","B=2"]},
 "labels":{"org.opencontainers.image.version":"1.0.0"}}
EOF
	st_rootfs "$st/rootfs.tar" 0755 || exit 2
	"$pack" pack -descriptor "$st/image.json" -rootfs-tar "linux/amd64=$st/rootfs.tar" -out "$st/packed" -entry "$st/entry.json" 2>/dev/null &&
		[ -f "$st/packed/index.json" ] || die "self-test: packing failed"

	st_failed=0
	st_case "no drift (Env order, extra label, hard link, init-layer and volatile paths)" 0 node 1.0.0 0755
	st_case "descriptor mismatch: User" 1 root 1.0.0 0755
	st_case "descriptor mismatch: version label" 1 node 2.0.0 0755
	st_case "rootfs mismatch: entrypoint.sh mode" 1 node 1.0.0 0700
	[ "$st_failed" -eq 0 ] || { echo "FAIL: drift_check self-test" >&2; exit 1; }
	echo "ok: drift_check self-test"
}

case "${1:-}" in
--self-test)
	[ "$#" -eq 1 ] || die "usage: drift_check.sh --self-test"
	self_test
	;;
*)
	[ "$#" -eq 3 ] || die "usage: drift_check.sh <image> <image.json> <packed layout dir> | --self-test"
	check "$1" "$2" "$3"
	;;
esac
