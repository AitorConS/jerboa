#!/usr/bin/env bash
# The Rust kernel under a real daemon: jerboad with --jerboa-kernel builds an
# image of jerboa-bench's test app for it, runs it with a published port,
# waits for the app to answer, stops it and removes it. Nothing touches the
# caller's ~/.jerboa: the daemon gets a HOME of its own.
#
#   scripts/rust-kernel-e2e.sh --kernel KERNEL --burrow BURROW
#       [--hypervisor qemu|firecracker|spark] [--fc-bin PATH]
#       [--bin DIR] [--app BINARY] [--work DIR] [--runs N]
#
# --bin holds jerboa and jerboad (default: make build into the work
# directory); --app is the static Linux test app (default: built from
# cmd/jerboa-bench/testapp). It prints one "ok:" line per check and exits non-zero on the
# first that fails, leaving the daemon's log in the work directory.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
kernel= burrow= hypervisor=qemu fcbin= bin= app= work= runs=3
while [ $# -gt 0 ]; do
    case $1 in
    --kernel) kernel=$2; shift 2 ;;
    --burrow) burrow=$2; shift 2 ;;
    --hypervisor) hypervisor=$2; shift 2 ;;
    --fc-bin) fcbin=$2; shift 2 ;;
    --bin) bin=$2; shift 2 ;;
    --app) app=$2; shift 2 ;;
    --work) work=$2; shift 2 ;;
    --runs) runs=$2; shift 2 ;;
    *) echo "rust-kernel-e2e.sh: unknown argument $1" >&2; exit 2 ;;
    esac
done
[ -f "$kernel" ] && [ -x "$burrow" ] || { echo "rust-kernel-e2e.sh: --kernel and --burrow are required" >&2; exit 2; }
kernel=$(cd "$(dirname "$kernel")" && pwd)/$(basename "$kernel")
burrow=$(cd "$(dirname "$burrow")" && pwd)/$(basename "$burrow")
[ -n "$work" ] || work=$(mktemp -d)
mkdir -p "$work"
work=$(cd "$work" && pwd)
ok() { echo "ok: $*"; }
ns() { python3 -c 'import time; print(time.time_ns())'; }
fail() { echo "FAIL: $*" >&2; [ -f "$work/daemon.log" ] && tail -40 "$work/daemon.log" >&2; exit 1; }

if [ -z "$bin" ]; then
    make -C "$root" build BUILD_DIR="$work/bin" >/dev/null
    bin=$work/bin
fi
if [ -z "$app" ]; then
    case $(uname -m) in x86_64|amd64) goarch=amd64 ;; *) goarch=arm64 ;; esac
    (cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -trimpath -o "$work/testapp" ./cmd/jerboa-bench/testapp)
    app=$work/testapp
fi

# A socket path in a temporary directory can be longer than a socket
# allows: the daemon runs in its HOME and the path is relative.
home=$work/home
mkdir -p "$home" "$work/tools"
export JERBOA_AUTH_TOKEN=rust-kernel-e2e
daemon_args=(--host unix://d.sock --hypervisor "$hypervisor" --tools-dir "$work/tools"
             --jerboa-kernel "$kernel" --burrow "$burrow")
[ -n "$fcbin" ] && daemon_args+=(--fc-bin "$fcbin")
(cd "$home" && HOME=$home exec "$bin/jerboad" "${daemon_args[@]}" >"$work/daemon.log" 2>&1) &
daemon=$!
trap 'kill $daemon 2>/dev/null || true; wait $daemon 2>/dev/null || true' EXIT
j() { (cd "$home" && HOME=$home "$bin/jerboa" --host unix://d.sock "$@"); }
for _ in $(seq 1 100); do j images >/dev/null 2>&1 && break; sleep 0.1; done
j images >/dev/null 2>&1 || fail "the daemon did not come up"
ok "jerboad ($hypervisor) with $(basename "$kernel")"

out=$(j build "$app" --name rk-e2e --tag 1 --port 8080 --memory 128M --kernel jerboa 2>&1) || fail "build: $out"
ok "image built for the Rust kernel"

port=18089
for i in $(seq 1 "$runs"); do
    start=$(ns)
    id=$(j run rk-e2e:1 --name "rk$i" -p "127.0.0.1:$port:8080" -e "RK_RUN=$i" | tail -1) || fail "run $i"
    up=
    for _ in $(seq 1 300); do
        if curl -fsS -o /dev/null "http://127.0.0.1:$port/ready"; then up=1; break; fi
        sleep 0.1
    done
    [ -n "$up" ] || { j logs "rk$i" >&2 || true; fail "run $i: the app did not answer on the published port"; }
    now=$(ns)
    body=$(curl -fsS "http://127.0.0.1:$port/") || fail "run $i: GET /"
    j stop "rk$i" >/dev/null || fail "run $i: stop"
    j rm "rk$i" >/dev/null || fail "run $i: rm"
    ok "run $i: answered in $(( (now - start) / 1000000 )) ms, ${#body} bytes from /, stopped and removed"
done
echo "rust-kernel-e2e: ok"
