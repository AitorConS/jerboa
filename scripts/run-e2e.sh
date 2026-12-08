#!/usr/bin/env bash
# Runs the end-to-end suite (tests/e2e) against the binaries in dist/.
# Arguments are passed to the test binary, e.g.
#
#   scripts/run-e2e.sh -test.run TestCompose -test.v
#
# The suite runs as the caller: Spark needs /dev/kvm (or the platform's
# hypervisor) and guest networks are switches inside the daemon, so nothing
# needs root. JERBOA_E2E_SPARK, JERBOA_E2E_KERNEL and JERBOA_E2E_BURROW name
# the Spark, Rust kernel and burrow to use (see tests/e2e/harness_test.go).
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${root}"
mkdir -p dist
bin="${root}/dist/e2e.test"
go test -c -tags e2e -o "${bin}" ./tests/e2e
cd tests/e2e
exec "${bin}" -test.count=1 "$@"
