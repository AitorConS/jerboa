#!/usr/bin/env bash
# Fetches the Spark VMM this version of Jerboa is pinned to (spark.lock)
# for this host and refuses an archive whose SHA-256 is not the pinned
# one. With gh and a token it also checks the archive's build provenance:
# built by Spark's release workflow at the pinned tag. With
# REQUIRE_PROVENANCE set, missing gh or token is an error.
#
#   scripts/spark.sh DIR
#
# DIR/spark is the executable afterwards (DIR/spark.exe on Windows), and
# DIR/LICENSE its license, which travels with every copy of it.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
lock=$root/spark.lock
dir=${1:?usage: spark.sh DIR}
repo=$(sed -n 's/^repo=//p' "$lock")
version=$(sed -n 's/^version=//p' "$lock")
[ -n "$repo" ] && [ -n "$version" ] || { echo "spark.sh: $lock names no repo or version" >&2; exit 1; }
case $(uname -m) in x86_64|amd64) arch=x86_64 ;; aarch64|arm64) arch=aarch64 ;; *) arch=$(uname -m) ;; esac
exe=
case $(uname -s) in
Linux) name=spark-$arch-unknown-linux-musl.tar.gz ;;
Darwin) name=spark-$arch-apple-darwin.tar.gz ;;
*) name=spark-$arch-pc-windows-msvc.tar.gz exe=.exe ;;
esac
expected=$(awk -v n="$name" '$1 == "asset" && $2 == n { print $3 }' "$lock")
if [ -z "$expected" ]; then
    [ "$name" != spark-x86_64-apple-darwin.tar.gz ] || { echo "spark.sh: Spark runs on Apple Silicon Macs only" >&2; exit 1; }
    echo "spark.sh: $name is not in $lock" >&2
    exit 1
fi

# From standard input: GNU sha256sum escapes a file name that holds a
# backslash, as a Windows path does, and then puts a backslash before the
# digest too.
sha256() { if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi <"$1" | cut -d' ' -f1; }
mkdir -p "$dir"
archive=$dir/$name
if [ ! -f "$archive" ] || [ "$(sha256 "$archive")" != "$expected" ]; then
    curl -fsSL --retry 3 -o "$archive.part" "https://github.com/$repo/releases/download/v$version/$name"
    got=$(sha256 "$archive.part")
    if [ "$got" != "$expected" ]; then
        rm -f "$archive.part"
        echo "spark.sh: $name has SHA-256 $got, the lock pins $expected" >&2
        exit 1
    fi
    mv "$archive.part" "$archive"
fi
if command -v gh >/dev/null && [ -n "${GH_TOKEN:-}" ]; then
    gh attestation verify "$archive" --owner "${repo%%/*}" \
        --signer-workflow "$repo/.github/workflows/release.yml" \
        --source-ref "refs/tags/v$version" >/dev/null
    echo "spark.sh: $name: digest pinned, provenance verified"
elif [ -n "${REQUIRE_PROVENANCE:-}" ]; then
    # Set by the jobs whose runners have gh: there the check must not be skipped.
    echo "spark.sh: $name: REQUIRE_PROVENANCE is set but gh or GH_TOKEN is missing" >&2
    exit 1
else
    echo "spark.sh: $name: digest pinned (provenance not checked: no gh or GH_TOKEN)"
fi
# From inside DIR: GNU tar takes the colon of a Windows path (D:\a\...) for
# a remote host. ./LICENSE is required on every host on purpose: every Spark
# release archive carries it (each asset of v0.1.0 and v0.2.0 lists exactly
# ./LICENSE and the binary), the installers ship it beside Spark, and an
# archive without it should fail here, in validate, before any release.
(cd "$dir" && tar -xzf "$name" "./spark$exe" ./LICENSE)
chmod +x "$dir/spark$exe"
