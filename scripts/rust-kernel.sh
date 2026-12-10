#!/usr/bin/env bash
# Fetches the Rust kernel this version of Jerboa is pinned to
# (rust-kernel.lock) and refuses any asset whose SHA-256 is not
# the pinned one. With gh and a token it also checks each asset's build
# provenance: built by the release workflow of the kernel's repository at
# the pinned tag.
# With REQUIRE_PROVENANCE set, missing gh or token is an error.
#
#   scripts/rust-kernel.sh DIR [ASSET...]
#
# ASSET is a name of the lock file; the default is both kernels and the
# burrow of this host. Each lands in DIR under its release name, and
# DIR/jkernel-ARCH.boot and DIR/burrow link to them. On Windows (Git Bash)
# the short names are copies, DIR/burrow.exe among them: a symbolic link
# there is a copy or a failure depending on the account and MSYS settings.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
lock=$root/rust-kernel.lock
dir=${1:?usage: rust-kernel.sh DIR [ASSET...]}
shift
repo=$(sed -n 's/^repo=//p' "$lock")
version=$(sed -n 's/^version=//p' "$lock")
[ -n "$repo" ] && [ -n "$version" ] || { echo "rust-kernel.sh: $lock names no repo or version" >&2; exit 1; }

want() { awk -v n="$1" '$1 == "asset" && $2 == n { print $3 }' "$lock"; }
case $(uname -s) in Linux) os=linux ;; Darwin) os=darwin ;; *) os=windows ;; esac
# An executable's name ends in .exe on Windows, burrow's release asset too.
exe=
[ "$os" != windows ] || exe=.exe
host_burrow() {
    local arch
    case $(uname -m) in x86_64|amd64) arch=x86_64 ;; aarch64|arm64) arch=aarch64 ;; *) arch=$(uname -m) ;; esac
    echo "burrow-$version-$os-$arch$exe"
}
# short NAME LINK gives DIR/NAME its short name DIR/LINK.
short() {
    if [ "$os" = windows ]; then
        cp -f "$dir/$1" "$dir/$2.part" && mv -f "$dir/$2.part" "$dir/$2"
    else
        ln -sf "$1" "$dir/$2"
    fi
}
assets=("$@")
[ ${#assets[@]} -gt 0 ] || assets=("jerboa-kernel-$version-x86_64.boot" "jerboa-kernel-$version-aarch64.boot" "$(host_burrow)")

# From standard input: GNU sha256sum escapes a file name that holds a
# backslash, as a Windows path does, and then puts a backslash before the
# digest too.
sha256() { if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi <"$1" | cut -d' ' -f1; }
mkdir -p "$dir"
for name in "${assets[@]}"; do
    expected=$(want "$name")
    [ -n "$expected" ] || { echo "rust-kernel.sh: $name is not in $lock" >&2; exit 1; }
    out=$dir/$name
    if [ ! -f "$out" ] || [ "$(sha256 "$out")" != "$expected" ]; then
        curl -fsSL --retry 3 -o "$out.part" "https://github.com/$repo/releases/download/v$version/$name"
        got=$(sha256 "$out.part")
        if [ "$got" != "$expected" ]; then
            rm -f "$out.part"
            echo "rust-kernel.sh: $name has SHA-256 $got, the lock pins $expected" >&2
            exit 1
        fi
        mv "$out.part" "$out"
    fi
    if command -v gh >/dev/null && [ -n "${GH_TOKEN:-}" ]; then
        # By owner, not --repo: GitHub keeps an attestation under the owner
        # that made it, so a release signed before the repository moved is
        # not found by its new name. --signer-workflow still pins the
        # repository and workflow the certificate names.
        gh attestation verify "$out" --owner "${repo%%/*}" \
            --signer-workflow "$repo/.github/workflows/release.yml" \
            --source-ref "refs/tags/v$version" >/dev/null
        echo "rust-kernel.sh: $name: digest pinned, provenance verified"
    elif [ -n "${REQUIRE_PROVENANCE:-}" ]; then
        # Set by the jobs whose runners have gh: there the check must not be skipped.
        echo "rust-kernel.sh: $name: REQUIRE_PROVENANCE is set but gh or GH_TOKEN is missing" >&2
        exit 1
    else
        echo "rust-kernel.sh: $name: digest pinned (provenance not checked: no gh or GH_TOKEN)"
    fi
    case $name in
    jerboa-kernel-*-x86_64.boot) short "$name" jkernel-x86_64.boot ;;
    jerboa-kernel-*-aarch64.boot) short "$name" jkernel-aarch64.boot ;;
    burrow-*) chmod +x "$out"; short "$name" "burrow$exe" ;;
    esac
done
