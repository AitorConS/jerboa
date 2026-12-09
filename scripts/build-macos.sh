#!/bin/sh
set -eu
[ "$#" -eq 0 ] || { echo 'Usage: build-macos.sh' >&2; exit 1; }

# Build jerboa and jerboad as Mach-O ARM64.
case "$(uname -s)/$(uname -m)" in
  Darwin/arm64) ;;
  *) echo 'This build requires macOS on Apple Silicon.' >&2; exit 1 ;;
esac
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
export PATH="/opt/homebrew/bin:$PATH"
for tool in go cc; do
  command -v "$tool" >/dev/null || { echo "Missing build tool: $tool" >&2; exit 1; }
done
cd "$root"
version="v$(tr -d '[:space:]' < VERSION.md)"
dest="$root/dist/macos-arm64"
mkdir -p "$dest"
# A release candidate sets the stable-manifest floor of its binaries (see
# release.MinStableGenerated); other builds keep the value in the source.
floor=${JERBOA_MIN_STABLE_GENERATED:+ -X github.com/AitorConS/jerboa/internal/release.MinStableGenerated=$JERBOA_MIN_STABLE_GENERATED}
CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "-s -w -X main.version=$version$floor" -o "$dest/jerboa" ./cmd/jerboa
CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "-s -w -X main.version=$version$floor" -o "$dest/jerboad" ./cmd/jerboad
file "$dest/jerboa" "$dest/jerboad"
echo "Native build staged in $dest"
