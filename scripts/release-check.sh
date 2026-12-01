#!/bin/sh
#
# Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
# SPDX-License-Identifier: Apache-2.0
#
# Validate release artifacts before anything publishes — runnable locally
# and per-arch in the release workflow.
#
# Usage:
#   release-check.sh binary <arch> [<name>]
#                                        validate bin/<name>, ocicfs unless
#                                        named; expects EXPECTED_VERSION and
#                                        EXPECTED_REVISION in the environment
#   release-check.sh archive <tar.gz> <arch>
#   release-check.sh install <tar.gz>    run INSTALL.md's archive steps on
#                                        clean containers (needs docker)
#
# An archive is named after the one binary it holds: ocicfs or ocicfs-size.
set -eu

fail() { echo "release-check: $*" >&2; exit 1; }

binary() {
    arch=${1:?usage: release-check.sh binary <arch> [<name>]}
    name=${2:-ocicfs}
    : "${EXPECTED_VERSION:?}" "${EXPECTED_REVISION:?}"
    bin=bin/$name
    [ -f "$bin" ] || fail "missing $bin"

    case "$arch" in
    amd64) want=x86-64 ;;
    arm64) want=aarch64 ;;
    *) fail "unknown arch: $arch" ;;
    esac
    desc=$(file -b "$bin")
    case "$desc" in
    *ELF*"$want"*) ;;
    *) fail "not an ELF $want binary: $desc" ;;
    esac

    # A static binary makes ldd exit non-zero; the message is the check.
    ldd_out=$(ldd "$bin" 2>&1) || true
    case "$ldd_out" in
    *"not a dynamic executable"* | *"statically linked"*) ;;
    *) fail "not statically linked: $ldd_out" ;;
    esac

    ver_out=$("$bin" --version)
    want_ver="$name ${EXPECTED_VERSION} (${EXPECTED_REVISION})"
    [ "$ver_out" = "$want_ver" ] \
        || fail "--version mismatch: got '$ver_out', want '$want_ver'"
    case "$ver_out" in
    *-dirty*) fail "binary was built from a dirty tree: $ver_out" ;;
    esac

    "$bin" --help >/dev/null || fail "--help failed"
    echo "release-check: binary OK ($name, $arch, $ver_out)"
}

archive() {
    tarball=${1:?usage: release-check.sh archive <tar.gz> <arch>}
    arch=${2:?usage: release-check.sh archive <tar.gz> <arch>}
    [ -f "$tarball" ] || fail "missing $tarball"
    base=$(basename "$tarball" .tar.gz)
    name=${base%%_*}
    case "$name" in
    ocicfs) files="ocicfs LICENSE README.md INSTALL.md" ;;
    ocicfs-size) files="ocicfs-size LICENSE ocicfs-size.md" ;;
    *) fail "unknown archive name: $tarball" ;;
    esac

    # Every entry must live under the single top-level directory.
    if tar -tzf "$tarball" | grep -qv "^$base/"; then
        fail "entries outside $base/ in $tarball"
    fi

    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    tar -C "$tmp" -xzf "$tarball"
    want=0
    for f in $files; do
        [ -f "$tmp/$base/$f" ] || fail "missing $f in $tarball"
        want=$((want + 1))
    done
    count=$(find "$tmp/$base" -type f | wc -l)
    [ "$count" -eq "$want" ] || fail "unexpected files in $tarball ($count != $want)"
    [ -x "$tmp/$base/$name" ] || fail "$name is not executable in $tarball"

    "$tmp/$base/$name" --version >/dev/null \
        || fail "archived $name --version failed"
    echo "release-check: archive OK ($tarball)"
}

# The archive install steps exactly as INSTALL.md documents them, on clean
# containers: debian:trixie for the glibc world, alpine for a libc-free
# proof that the binary really is static.
install_test() {
    tarball=${1:?usage: release-check.sh install <tar.gz>}
    [ -f "$tarball" ] || fail "missing $tarball"
    dir=$(realpath "$(dirname "$tarball")")
    file=$(basename "$tarball")

    for image in debian:trixie alpine:3.22; do
        echo "release-check: install test on $image"
        docker run --rm -v "$dir":/rel:ro -e FILE="$file" -e BIN="${file%%_*}" "$image" sh -s <<'EOF'
set -eux
cd /tmp
tar -xzf "/rel/$FILE"
install -m 0755 "$(basename "$FILE" .tar.gz)/$BIN" "/usr/local/bin/$BIN"
"$BIN" --version
"$BIN" --help >/dev/null
EOF
    done
    echo "release-check: install OK ($tarball)"
}

case "${1:?usage: release-check.sh binary|archive|install ...}" in
binary) shift; binary "$@" ;;
archive) shift; archive "$@" ;;
install) shift; install_test "$@" ;;
*) fail "unknown mode: $1" ;;
esac
