#!/usr/bin/env bash
# Builds the jerboa WSL2 rootfs tarball (jerboa-rootfs-amd64.tar.gz).
#
# It stages the linux jerboad binary into a Docker build context, builds the
# image, and exports its filesystem as the tarball the client imports with
# `wsl --import`.
#
# Usage: distro/build.sh [output.tar.gz]
#
# Requires docker.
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

echo "==> building distro image"
docker build -t jerboa-distro:latest "${ctx}"

echo "==> exporting rootfs to ${out}"
cid="$(docker create jerboa-distro:latest)"
docker export "${cid}" | gzip > "${out}"

echo "wrote ${out}"
