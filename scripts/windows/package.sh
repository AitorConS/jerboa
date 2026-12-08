#!/usr/bin/env bash
# Assemble the native Windows distribution: one zip holding the CLI, the
# daemon, Spark, burrow and the Rust kernel side by side, the layout the
# daemon looks for its VMM, kernel and image tool in, and install.ps1.
#
#   scripts/windows/package.sh OUT.zip SPARK_EXE BURROW_EXE JKERNEL
#
# jerboa.exe and jerboad.exe are built here; Spark, burrow and the kernel
# are built in their own repositories (see docs/windows.md, "Building").
set -euo pipefail
if [ $# -ne 4 ]; then
  echo "usage: $0 OUT.zip SPARK_EXE BURROW_EXE JKERNEL" >&2
  exit 2
fi
out=$1 spark=$2 burrow=$3 kernel=$4
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
version="${VERSION:-$(git -C "$root" describe --tags --always --dirty 2>/dev/null || echo dev)}"
for f in "$spark" "$burrow" "$kernel"; do
  [ -f "$f" ] || { echo "missing $f" >&2; exit 1; }
done
# The kernel must be the x86_64 ELF: Spark on Windows boots nothing else.
if ! head -c 20 "$kernel" | od -An -tx1 | tr -d ' \n' | grep -q '^7f454c46020101.*3e00$'; then
  echo "$kernel is not an x86_64 ELF kernel" >&2
  exit 1
fi
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT
dir="$stage/jerboa"
mkdir -p "$dir"
for cmd in jerboa jerboad; do
  (cd "$root" && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath \
    -ldflags="-s -w -X main.version=$version" -o "$dir/$cmd.exe" "./cmd/$cmd")
done
cp "$spark" "$dir/spark.exe"
cp "$burrow" "$dir/burrow.exe"
cp "$kernel" "$dir/jkernel"
cp "$root/scripts/windows/install.ps1" "$dir/install.ps1"
(cd "$dir" && sha256sum jerboa.exe jerboad.exe spark.exe burrow.exe jkernel install.ps1 > SHA256SUMS 2>/dev/null ||
  shasum -a 256 jerboa.exe jerboad.exe spark.exe burrow.exe jkernel install.ps1 > SHA256SUMS)
rm -f "$out"
(cd "$stage" && zip -qr - jerboa) > "$out"
sums_sha256=$( (sha256sum "$dir/SHA256SUMS" 2>/dev/null || shasum -a 256 "$dir/SHA256SUMS") | cut -d' ' -f1)
echo "$out: jerboa $version for windows/amd64"
# The zip is not signed: whoever installs it checks it with this digest,
# passed to them by a channel they trust (install.ps1 -SumsSha256).
echo "SHA256SUMS sha256: $sums_sha256"
