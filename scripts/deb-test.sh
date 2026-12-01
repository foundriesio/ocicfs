#!/bin/sh
#
# Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
# SPDX-License-Identifier: Apache-2.0
#
# Install-test the built .deb packages, ocicfs and ocicfs-size, on clean
# Debian and Ubuntu containers (Makefile deb-test target). For each distro
# and package: assert the control fields,
# install, check the stamped version, reinstall (the upgrade path), then
# remove and purge. Expects DEB_VERSION and VERSION in the environment and
# the .deb directory as the only argument.
set -eu

out_dir=${1:?usage: deb-test.sh <deb-dir>}
: "${DEB_VERSION:?}" "${VERSION:?}"

arch=$(dpkg --print-architecture 2>/dev/null \
    || uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
for pkg in ocicfs ocicfs-size; do
    deb="$out_dir/${pkg}_${DEB_VERSION}_${arch}.deb"
    [ -f "$deb" ] || { echo "deb-test: missing $deb" >&2; exit 1; }
done

for image in debian:trixie ubuntu:noble; do
    echo "deb-test: $image"
    docker run --rm \
        -v "$(realpath "$out_dir")":/out:ro \
        -e DEB_VERSION -e VERSION -e ARCH="$arch" \
        "$image" bash -s <<'EOF'
set -eux
apt-get update

for pkg in ocicfs ocicfs-size; do
    deb="/out/${pkg}_${DEB_VERSION}_${ARCH}.deb"

    [ "$(dpkg-deb -f "$deb" Package)" = "$pkg" ]
    [ "$(dpkg-deb -f "$deb" Version)" = "$DEB_VERSION" ]
    [ "$(dpkg-deb -f "$deb" Architecture)" = "$ARCH" ]
    if [ "$pkg" = ocicfs ]; then
        dpkg-deb -f "$deb" Recommends | grep -q composefs
    fi

    apt-get install -y --no-install-recommends "$deb"
    "$pkg" --version | grep -F "$pkg ${VERSION}"
    "$pkg" --help >/dev/null

    # Installing the same package again exercises the upgrade path.
    apt-get install -y --reinstall --no-install-recommends "$deb"
    "$pkg" --version >/dev/null

    apt-get remove -y "$pkg"
    ! command -v "$pkg"
    apt-get purge -y "$pkg"
done
EOF
done
echo "deb-test: OK"
