#!/bin/sh
set -eu
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
repo=$(CDPATH= cd -- "$here/../../.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/virtio-balloon-report.XXXXXX")
trap 'rm -rf "$work"' EXIT HUP INT TERM
# gnu11 for the ", ##__VA_ARGS__" in the closure mock; closures and timers
# ignore some production parameters.
"${CC:-cc}" -std=gnu11 -Wall -Wextra -Werror -Wno-unused-parameter \
    -fsanitize=address,undefined -fno-omit-frame-pointer \
    -I"$repo/kernel/src/virtio" "$here/report_mock.c" -o "$work/report_mock"
"$work/report_mock"
printf 'report_mock: PASS\n'
