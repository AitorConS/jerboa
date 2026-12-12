#!/usr/bin/env bash
# Record the Linux upgrade fixture of a released version in a container, on a
# Linux host with KVM (x86_64 for the fixture CI restores), without installing
# anything on it but Docker. Spark runs the guests on the host's /dev/kvm,
# which is the only device and privilege the container gets: the daemon's
# networks are a switch in user space.
#
# Usage: scripts/upgrade/make-fixture-docker.sh v0.1.0
set -euo pipefail
version="${1:?released version, e.g. v0.1.0}"
repo="$(cd "$(dirname "$0")/../.." && pwd)"
[ -c /dev/kvm ] || { echo "error: /dev/kvm is missing: record the fixture on a Linux host with KVM" >&2; exit 1; }
image=jerboa-upgrade-fixture
# No bubblewrap: an unprivileged container cannot create its namespaces, and
# jerboa build runs the Go build directly without it.
docker build -q -t "${image}" - <<'DOCKERFILE' >/dev/null
FROM ubuntu:24.04
RUN apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    curl ca-certificates python3 procps zstd golang-go minisign \
    && rm -rf /var/lib/apt/lists/*
DOCKERFILE
# As the invoking user, so the fixture it writes into the checkout is theirs,
# with the group that owns /dev/kvm.
docker run --rm --device /dev/kvm --group-add "$(stat -c %g /dev/kvm)" --user "$(id -u):$(id -g)" \
	-v "${repo}:/repo:ro" -v "${repo}/internal/upgradetest/testdata:/out" \
	"${image}" python3 /repo/scripts/upgrade/make-fixture.py --version "${version}" --out /out
