#!/usr/bin/env bash
# Builds the jerboa WSL2 rootfs tarball (jerboa-rootfs-amd64.tar.gz).
#
# It stages the linux jerboad binary and the kernel build toolchain into a Docker
# build context, builds the image, and exports its filesystem as the tarball the
# client imports with `wsl --import`.
#
# Usage: distro/build.sh [output.tar.gz]
#
# Requires:
#   - docker
#   - the kernel toolchain built first: `make kernel && make -C kernel tools`
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "${here}/.." && pwd)"
out="${1:-${root}/jerboa-rootfs-amd64.tar.gz}"

# Version stamped into the baked jerboad so `jerboa status` reports the real
# release, not "dev". Source order: $VERSION > repo VERSION file > git > "dev".
version="${VERSION:-}"
if [ -z "${version}" ] && [ -f "${root}/VERSION.md" ]; then
    version="v$(tr -d '[:space:]' < "${root}/VERSION.md")"
fi
if [ -z "${version}" ]; then
    version="$(git -C "${root}" rev-parse --short HEAD 2>/dev/null || echo dev)"
fi

ctx="$(mktemp -d)"
cleanup() { rm -rf "${ctx}"; [ -n "${cid:-}" ] && docker rm -f "${cid}" >/dev/null 2>&1 || true; }
trap cleanup EXIT

cp "${here}/Dockerfile" "${here}/wsl.conf" "${here}/load-kvm.sh" "${ctx}/"
# jerboa's license and notice, and the license texts of the Go modules
# linked into jerboad (THIRD_PARTY_LICENSES-go.txt).
cp "${root}/LICENSE" "${root}/NOTICE" "${root}/THIRD_PARTY_LICENSES-go.txt" "${ctx}/"

echo "==> building linux jerboad (${version})"
# -trimpath/-s -w match the Makefile: symbols and DWARF are dead weight in the
# shipped rootfs (~10MB smaller binary). -X stamps the release version so the
# baked daemon reports it (matches the version the manifest publishes).
if [ -n "${JERBOA_DAEMON_BINARY:-}" ]; then
    cp "${JERBOA_DAEMON_BINARY}" "${ctx}/jerboad"
    chmod +x "${ctx}/jerboad"
    "${ctx}/jerboad" --version | grep -F -- "${version}"
else
    # A release candidate passes its own binary above; a build that sets the
    # stable-manifest floor (release.MinStableGenerated) gets it here too.
    floor="${JERBOA_MIN_STABLE_GENERATED:+ -X github.com/AitorConS/jerboa/internal/release.MinStableGenerated=${JERBOA_MIN_STABLE_GENERATED}}"
    GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -C "${root}" -trimpath \
        -ldflags="-s -w -X main.version=${version}${floor}" \
        -o "${ctx}/jerboad" ./cmd/jerboad
fi

echo "==> staging kernel toolchain"
mkdir -p "${ctx}/tools"
if [ -n "${JERBOA_KERNEL_TOOLSET:-}" ]; then
    # Product candidates use the exact boot-validated files, including FC.
    cp "${JERBOA_KERNEL_TOOLSET}/mkfs-linux-amd64" "${ctx}/tools/mkfs"
    cp "${JERBOA_KERNEL_TOOLSET}/dump-linux-amd64" "${ctx}/tools/dump"
    for name in boot.img kernel.img kernel-fc.img; do
        cp "${JERBOA_KERNEL_TOOLSET}/${name}" "${ctx}/tools/${name}"
    done
    chmod +x "${ctx}/tools/mkfs" "${ctx}/tools/dump"
    kernel_version="$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["kernel_version"])' \
        "${JERBOA_KERNEL_TOOLSET}/toolset.json")"
else
    cp "${root}/kernel/output/tools/bin/mkfs" "${ctx}/tools/mkfs"
    cp "${root}/kernel/output/platform/pc/boot/boot.img" "${ctx}/tools/boot.img"
    cp "${root}/kernel/output/platform/pc/bin/kernel.img" "${ctx}/tools/kernel.img"
    kernel_version="v$(tr -d '[:space:]' < "${root}/kernel/VERSION")"
fi
# The kernel and mkfs contain lwIP, ACPICA and other third-party code whose
# licenses require their texts to travel with the binaries.
cp "${root}/kernel/THIRD_PARTY_LICENSES" "${ctx}/tools/THIRD_PARTY_LICENSES"
# The version marker the daemon reports to `jerboa version`, written the way
# a downloaded toolset carries it.
printf '%s\n' "${kernel_version}" > "${ctx}/tools/kernel-version.txt"

echo "==> building distro image"
docker build -t jerboa-distro:latest "${ctx}"

echo "==> exporting rootfs to ${out}"
cid="$(docker create jerboa-distro:latest)"
docker export "${cid}" | gzip > "${out}"

echo "wrote ${out}"
