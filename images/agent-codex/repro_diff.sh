#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Explains why two builds of the same image packed to different index digests:
#
#   repro_diff.sh <a.tar> <b.tar>
#   repro_diff.sh --self-test
#
# a.tar and b.tar are tars (plain or gzip) of the two builds; CI passes the packed layers,
# which carry neither VolatilePaths nor mtimes. Every path whose type, mode, uid, gid, link
# target or content differs, or that only one side has, is listed.
#
# Exit 0 only when every difference is tolerated: var/lib/dpkg/status, or an npm
# package.json under usr/local/lib/node_modules, present on both sides with other
# content. Exit 1 for any other difference, and for no file difference at all (the
# digests then differ in the config or the manifest). Exit 2: usage or tool error.
# Needs python3.

here=$(cd "$(dirname "$0")" && pwd)

die() {
	echo "repro_diff: $*" >&2
	exit 2
}

diff_tars() {
	python3 - "$@" <<'PY'
import hashlib, posixpath, sys, tarfile

TYPES = {tarfile.REGTYPE: "file", tarfile.DIRTYPE: "dir", tarfile.SYMTYPE: "symlink",
         tarfile.LNKTYPE: "hardlink", tarfile.FIFOTYPE: "fifo"}


def entries(name):
    """path -> (type, metadata, content sha256) of a tar; a later entry replaces an earlier one."""
    out = {}
    with tarfile.open(name, "r:*") as tf:
        for ti in tf:
            kind = TYPES.get(ti.type, "type-%r" % ti.type)
            link = ti.linkname if ti.type in (tarfile.SYMTYPE, tarfile.LNKTYPE) else ""
            digest = ""
            if ti.type == tarfile.REGTYPE:
                h = hashlib.sha256()
                f = tf.extractfile(ti)
                for chunk in iter(lambda: f.read(1 << 20), b""):
                    h.update(chunk)
                digest = h.hexdigest()
            out[posixpath.normpath("/" + ti.name).lstrip("/")] = (kind, "mode=%04o uid=%d gid=%d link=%s" % (ti.mode, ti.uid, ti.gid, link), digest)
    return out


def tolerated(name):
    return name == "var/lib/dpkg/status" or (
        name.startswith("usr/local/lib/node_modules/") and name.rsplit("/", 1)[-1] == "package.json")


def main(a_name, b_name):
    a, b = entries(a_name), entries(b_name)
    rc, n = 0, 0
    for name in sorted(set(a) | set(b)):
        ea, eb = a.get(name), b.get(name)
        if ea == eb:
            continue
        n += 1
        if ea is None or eb is None:
            what = "only in " + ("b" if ea is None else "a")
        elif ea[:2] != eb[:2]:
            what = "a %s %s, b %s %s" % (ea[0], ea[1], eb[0], eb[1])
        else:
            what = "content differs"
        ok = ea is not None and eb is not None and ea[:2] == eb[:2] and tolerated(name)
        if not ok:
            rc = 1
        print("%s /%s: %s" % ("tolerated" if ok else "DIFF     ", name, what))
    if n == 0:
        print("no file differs: the difference is in the image config or manifest")
        return 1
    return rc


try:
    rc = main(*sys.argv[1:])
except Exception as e:  # a tool error, never a verdict
    print("repro_diff: %s" % e, file=sys.stderr)
    rc = 2
sys.exit(rc)
PY
}

# ---- self-test -------------------------------------------------------------------------

# st_tar <out> <dpkg status> <package.json version> <binary>: a small rootfs tar.
st_tar() {
	python3 - "$@" <<'PY'
import io, sys, tarfile
out, status, version, binary = sys.argv[1:]
with tarfile.open(out, "w:gz") as tf:
    def add(name, data=None, m=0o644):
        ti = tarfile.TarInfo(name)
        ti.mode = m
        if data is None:
            ti.type = tarfile.DIRTYPE
            tf.addfile(ti)
        else:
            ti.size = len(data)
            tf.addfile(ti, io.BytesIO(data))
    add("usr/"); add("usr/bin/")
    add("usr/bin/codex", binary.encode(), 0o755)
    add("usr/local/lib/node_modules/@agentclientprotocol/codex-acp/package.json", ('{"version":"%s"}' % version).encode())
    add("var/lib/dpkg/status", status.encode())
PY
}

# st_case <name> <want exit> <b's dpkg status> <b's package.json version> <b's binary>
st_case() {
	name=$1 want=$2
	st_tar "$st/b.tar" "$3" "$4" "$5" || exit 2
	out=$(sh "$here/repro_diff.sh" "$st/a.tar" "$st/b.tar" 2>&1)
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
	st=$(mktemp -d "${TMPDIR:-/tmp}/repro-st.XXXXXX") || exit 2
	trap 'rm -rf "$st"' EXIT
	trap 'exit 2' INT TERM
	st_tar "$st/a.tar" "Package: git" 1.0.0 ELF-1 || exit 2
	st_failed=0
	st_case "dpkg status changed" 0 "Package: git (rebuilt)" 1.0.0 ELF-1
	st_case "npm package.json changed" 0 "Package: git" 1.0.1 ELF-1
	st_case "a binary changed" 1 "Package: git" 1.0.0 ELF-2
	st_case "dpkg status and a binary changed" 1 "Package: git (rebuilt)" 1.0.0 ELF-2
	st_case "no file differs" 1 "Package: git" 1.0.0 ELF-1
	[ "$st_failed" -eq 0 ] || { echo "FAIL: repro_diff self-test" >&2; exit 1; }
	echo "ok: repro_diff self-test"
}

case "${1:-}" in
--self-test)
	[ "$#" -eq 1 ] || die "usage: repro_diff.sh --self-test"
	self_test
	;;
*)
	[ "$#" -eq 2 ] || die "usage: repro_diff.sh <a.tar> <b.tar> | --self-test"
	[ -f "$1" ] && [ -f "$2" ] || die "no such tar: $1 or $2"
	diff_tars "$1" "$2"
	;;
esac
