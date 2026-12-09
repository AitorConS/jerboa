#!/usr/bin/env bash
# The nightly image benchmark: a daemon from this commit on Spark and the
# Rust kernel, then jerboa-bench against it (and Docker, when the runner
# has it).
#
#   scripts/nightly-image-bench.sh start      start the daemon, create its network
#   scripts/nightly-image-bench.sh run        build and run jerboa-bench
#   scripts/nightly-image-bench.sh stop       remove VMs and the network, stop the daemon
#   scripts/nightly-image-bench.sh diagnose   print the daemon and VM logs
#   scripts/nightly-image-bench.sh clean      remove the benchmark directory
#
# start takes Spark, the Rust kernel and burrow from SPARK_BIN, JERBOA_KERNEL
# and BURROW. Guest networks are switches inside the daemon: nothing runs as
# root. start records BENCH_ROOT and SPARK_PID in $GITHUB_ENV for the later
# steps.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${root}"

start() {
	: "${SPARK_BIN:?the Spark executable}" "${JERBOA_KERNEL:?the Rust kernel}" "${BURROW:?the burrow tool}"
	# Named so that scripts/release/kvm-runner-cleanup.py recognises the
	# daemon and VMMs of a run that was cancelled by their HOME.
	BENCH_ROOT="$(mktemp -d /tmp/jb-bench-XXXXXX)"
	mkdir -p "${BENCH_ROOT}/spark"
	echo "BENCH_ROOT=${BENCH_ROOT}" >>"${GITHUB_ENV:-/dev/null}"
	env "HOME=${BENCH_ROOT}/spark" ./dist/jerboad \
		--host "unix://${BENCH_ROOT}/spark.sock" --spark-bin "${SPARK_BIN}" \
		--jerboa-kernel "${JERBOA_KERNEL}" --burrow "${BURROW}" \
		--store "${BENCH_ROOT}/spark/images" >"${BENCH_ROOT}/spark.log" 2>&1 &
	echo "SPARK_PID=$!" >>"${GITHUB_ENV:-/dev/null}"

	for _ in $(seq 1 120); do
		[ -S "${BENCH_ROOT}/spark.sock" ] && break
		sleep 1
	done
	[ -S "${BENCH_ROOT}/spark.sock" ] || { cat "${BENCH_ROOT}/spark.log"; exit 1; }
	jerboa network create bench --subnet 10.231.0.0/24
}

# jerboa ARGS... runs the CLI against the daemon.
jerboa() {
	env "HOME=${BENCH_ROOT}/spark" ./dist/jerboa --host "unix://${BENCH_ROOT}/spark.sock" "$@"
}

run() {
	: "${BENCH_ROOT:?run start first}"
	go build -o dist/jerboa-bench ./cmd/jerboa-bench
	local runtimes=(
		--runtime "spark=jerboa,host=unix://${BENCH_ROOT}/spark.sock,network=bench,store=${BENCH_ROOT}/spark/images"
	)
	if docker info >/dev/null 2>&1; then
		runtimes+=(--runtime docker=docker)
	else
		echo "::notice::docker unavailable on this runner; benchmarking Jerboa only"
	fi
	# pipefail: a failed benchmark fails the step, not only the summary.
	./dist/jerboa-bench --jerboa ./dist/jerboa "${runtimes[@]}" \
		--runs 30 --warmup 3 --seed "${GITHUB_RUN_ID:-1}" \
		--idle-sample 5s --load-duration 5s --load-concurrency 16 --load-direct \
		--out bench-image.json | tee bench-summary.txt
}

stop() {
	if [ -n "${BENCH_ROOT:-}" ] && [ -S "${BENCH_ROOT}/spark.sock" ]; then
		local id
		for id in $(jerboa --output json ps 2>/dev/null |
			python3 -c 'import json,sys; [print(v["id"]) for v in json.load(sys.stdin) or []]' 2>/dev/null); do
			jerboa stop --force "${id}" >/dev/null 2>&1 || true
			jerboa rm "${id}" >/dev/null 2>&1 || true
		done
		jerboa network rm bench || true
	fi
	[ -n "${SPARK_PID:-}" ] && kill "${SPARK_PID}" 2>/dev/null || true
	return 0
}

diagnose() {
	[ -n "${BENCH_ROOT:-}" ] && [ -d "${BENCH_ROOT}" ] || { echo "no benchmark directory"; return 0; }
	echo "::group::daemon log (last 200 lines)"
	tail -n 200 "${BENCH_ROOT}/spark.log" || true
	echo "::endgroup::"
	# The VM console logs, wherever the daemon keeps them.
	while IFS= read -r -d '' log; do
		echo "::group::${log#"${BENCH_ROOT}/"} (last 80 lines)"
		tail -n 80 "${log}" || true
		echo "::endgroup::"
	done < <(find "${BENCH_ROOT}/spark" -type f -name '*.log' -size -4M -print0 2>/dev/null)
}

clean() {
	# Only the directory this job made: it holds the daemon's home.
	if [ -n "${BENCH_ROOT:-}" ] && [ -d "${BENCH_ROOT}/spark" ]; then
		rm -rf -- "${BENCH_ROOT}"
	fi
}

case "${1:-}" in
start | run | stop | diagnose | clean) "$1" ;;
*)
	echo "usage: $0 start|run|stop|diagnose|clean" >&2
	exit 2
	;;
esac
