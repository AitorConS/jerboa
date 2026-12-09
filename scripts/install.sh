#!/usr/bin/env bash
# Installs Jerboa on Linux x86_64 or macOS 26+ Apple Silicon.
# macOS installs the signed/notarized native bundle (with Spark) and its
# launchd daemon.
# Linux installs jerboa and jerboad from the signed release manifest, and
# Spark, the Rust kernel and burrow pinned by their SHA-256 below, with a
# systemd service that runs the daemon.
#
# The daemon runs as a dedicated, unprivileged `jerboa` user: KVM access
# comes from the `kvm` group, guest networks run on a switch in user space,
# and the only capability the unit grants is CAP_NET_BIND_SERVICE, so that
# a port below 1024 can be published. The daemon listens on loopback TCP
# with a generated token (the Unix socket default is skipped because
# jerboad does not group-share it across users), and that endpoint + token
# are written to the invoking user's config so the `jerboa` CLI connects
# out of the box.
#
# Usage: sudo bash install.sh [--version latest|0.1.0|v0.1.0]
# Piped: curl -fsSL https://jerboa.dev/install.sh | sudo bash -s -- --version 0.1.0
#
# Uninstall: sudo bash install.sh --uninstall [--keep-data]
# removes everything this script installed, and all images, VMs, volumes,
# credentials and settings unless --keep-data is given.
#
# Environment overrides:
#   JERBOA_PORT           daemon loopback TCP port      (default 7890)
#   RELEASE_BASE          release origin (default https://releases.jerboa.dev)
set -euo pipefail

JERBOA_PORT="${JERBOA_PORT:-7890}"
RELEASE_BASE="${RELEASE_BASE:-https://releases.jerboa.dev}"
RELEASE_BASE="${RELEASE_BASE%/}"
VERSION=latest
UNINSTALL=0
KEEP_DATA=0
PUBLIC_KEY="RWQUeMEQrLXFcshAMUevjf6nlhsSB1PuZYt5dFhb0za9aypwSAUMorsH"
# The release that publishes this script sets this to its manifest's
# generation time: no older stable manifest is accepted.
MIN_GENERATED=""

PREFIX=/usr/local/bin
# Spark, the Rust kernel and burrow, where the systemd unit points jerboad.
LIBEXEC=/usr/local/libexec/jerboa
# The Linux x86_64 assets of spark.lock and rust-kernel.lock, the
# versions this Jerboa is built and tested with: each download is refused
# unless its SHA-256 is the one pinned here. scripts/release/test_workflows.py
# keeps these lines equal to the lock files.
SPARK_URL=https://github.com/JerboaVM/Spark/releases/download/v0.2.0/spark-x86_64-unknown-linux-musl.tar.gz
SPARK_SHA256=4fcfc36e563e641007aae0af405dc32f959a59b4ef44ac96047f0eb9907f8a92
KERNEL_URL=https://github.com/JerboaVM/jerboa-kernel/releases/download/v0.2.0/jerboa-kernel-0.2.0-x86_64.boot
KERNEL_SHA256=a4011943e2e37c4c9aee211a3deca1fa73ebcfed165aa05119f8f6f8c0260ef2
BURROW_URL=https://github.com/JerboaVM/jerboa-kernel/releases/download/v0.2.0/burrow-0.2.0-linux-x86_64
BURROW_SHA256=fe89b9d310de0cd8bee8bddbd4c12d32396d2e142cceace738648f7ca3bb858d
# jerboa's license and notice and the license texts of the Go modules linked
# into jerboa and jerboad, published beside each release since 2026-12 and
# checked against its signed inventory.
DOC_DIR=/usr/local/share/doc/jerboa
LICENSE_FILES=(LICENSE NOTICE THIRD_PARTY_LICENSES-go.txt)
JERBOA_USER=jerboa
JERBOA_HOME=/var/lib/jerboa
ENV_DIR=/etc/jerboa
ENV_FILE="${ENV_DIR}/daemon.env"
UNIT=/etc/systemd/system/jerboad.service

die() { echo "error: $*" >&2; exit 1; }
log() { echo "==> $*"; }

# check_channel refuses a signed manifest made for another channel: release
# candidates are signed with the same key, for the candidate channel, and one
# must never be installed as a release. Every release manifest, the one of a
# pinned version included (releases/<version>/manifest.json), says stable.
check_channel() {
	[ "$(jq -r '.channel // empty' "$1")" = stable ] \
		|| die "the release manifest is not signed for the stable channel"
}

# check_fresh refuses a signed manifest for another channel, or one generated
# before this script's release or before the newest one already accepted from
# this origin (recorded in the state file), so a superseded signed manifest
# cannot be served in place of the current one.
check_fresh() {
	local manifest="$1" state="$2" generated last
	check_channel "${manifest}"
	generated="$(jq -r '.generated // empty' "${manifest}")"
	[[ "${generated}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] \
		|| die "the release manifest has no valid generation time"
	[[ ! "${generated}" < "${MIN_GENERATED}" ]] \
		|| die "the release manifest (${generated}) is older than this installer (${MIN_GENERATED})"
	last="$(jq -r --arg k "${RELEASE_BASE} stable" '.[$k] // empty' "${state}" 2>/dev/null || true)"
	[ -z "${last}" ] || [[ ! "${generated}" < "${last}" ]] \
		|| die "the release manifest (${generated}) is older than one already installed (${last})"
	FRESH_GENERATED="${generated}"
}

# record_fresh stores the accepted manifest's generation time in the state
# file, in the format the jerboa CLI uses for its own updates.
record_fresh() {
	local state="$1" seen='{}'
	mkdir -p "$(dirname "${state}")"
	if jq -e 'type == "object"' "${state}" >/dev/null 2>&1; then
		seen="$(cat "${state}")"
	fi
	jq --arg k "${RELEASE_BASE} stable" --arg v "${FRESH_GENERATED}" '.[$k] = $v' <<<"${seen}" > "${state}.tmp"
	mv -f "${state}.tmp" "${state}"
}

usage() {
	cat <<'HELP'
Usage: sudo bash install.sh [--version VERSION]
       sudo bash install.sh --uninstall [--keep-data]

  --version VERSION  Install latest (default), 0.1.0 or v0.1.0.
  --uninstall        Remove Jerboa: the daemon and its service, the binaries
                     and all images, VMs, volumes, credentials and settings.
  --keep-data        With --uninstall, keep the data and settings.
  -h, --help         Show this help without changing the system.

Requires Debian/Ubuntu with systemd and KVM (/dev/kvm) on x86_64 Linux, or
macOS 26+ Apple Silicon. On macOS run without sudo; Homebrew supplies jq and
minisign if missing, and sudo is requested for package installation.
HELP
}

while [ "$#" -gt 0 ]; do
	case "$1" in
		--version)
			[ "$#" -ge 2 ] || die "--version requires a value"
			VERSION="$2"; shift 2 ;;
		--version=*) VERSION="${1#*=}"; shift ;;
		--uninstall) UNINSTALL=1; shift ;;
		--keep-data) KEEP_DATA=1; shift ;;
		-h|--help) usage; exit 0 ;;
		*) die "unknown argument: $1 (see --help)" ;;
	esac
done
[ "${KEEP_DATA}" -eq 0 ] || [ "${UNINSTALL}" -eq 1 ] || die "--keep-data only applies to --uninstall"
[ "${UNINSTALL}" -eq 0 ] || [ "${VERSION}" = latest ] || die "--uninstall does not take --version"
if [ "${VERSION}" != latest ]; then
	VERSION="v${VERSION#v}"
	[[ "${VERSION}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || die "invalid version: ${VERSION}"
fi
[[ "${RELEASE_BASE}" =~ ^https://[^[:space:]]+$ ]] || die "RELEASE_BASE must be an HTTPS origin"
[[ "${JERBOA_PORT}" =~ ^[0-9]{1,5}$ ]] || die "JERBOA_PORT must be between 1 and 65535"
JERBOA_PORT=$((10#${JERBOA_PORT}))
[ "${JERBOA_PORT}" -ge 1 ] && [ "${JERBOA_PORT}" -le 65535 ] || die "JERBOA_PORT must be between 1 and 65535"
# Dispatch before Linux-only validation, dependencies or privileged operations.
install_macos() {
	[ "$(uname -m)" = arm64 ] || die "macOS requires Apple Silicon; run from a native ARM64 terminal (not Rosetta)"
	macos_version="$(sw_vers -productVersion)"
	[ "${macos_version%%.*}" -ge 26 ] || die "Spark requires macOS 26 or newer"
	[ "$(id -u)" -ne 0 ] || die "run the macOS installer without sudo; it requests elevation when installing the package"
	for dependency in jq minisign; do
		if ! command -v "${dependency}" >/dev/null 2>&1; then
			command -v brew >/dev/null 2>&1 || die "install Homebrew and run: brew install jq minisign"
			brew install "${dependency}"
		fi
	done
	tmp="$(mktemp -d)"
	trap 'rm -rf "${tmp}"' EXIT
	fetch() {
		curl --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 300 \
			--retry 3 -fsSL -A jerboa-installer/1.0 "$1" -o "$2"
	}
	# Historical macOS installs require their own signed immutable manifest.
	manifest="${RELEASE_BASE}/channels/stable.json"
	[ "${VERSION}" = latest ] || manifest="${RELEASE_BASE}/releases/${VERSION}/manifest.json"
	fetch "${manifest}" "${tmp}/manifest.json"
	fetch "${manifest}.minisig" "${tmp}/manifest.json.minisig"
	minisign -Vm "${tmp}/manifest.json" -x "${tmp}/manifest.json.minisig" -P "${PUBLIC_KEY}" >/dev/null \
		|| die "release manifest signature verification failed"
	check_channel "${tmp}/manifest.json"
	state="${HOME}/.jerboa/release-state.json"
	[ "${VERSION}" != latest ] || check_fresh "${tmp}/manifest.json" "${state}"
	resolved="$(jq -er '.components.macos.version' "${tmp}/manifest.json")" \
		|| die "this release does not include the native macOS package"
	[[ "${resolved}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || die "invalid macOS release version"
	[ "${VERSION}" = latest ] || [ "${VERSION}" = "${resolved}" ] || die "macOS release version mismatch"
	VERSION="${resolved}"
	url="$(jq -er '.components.macos.platforms["darwin-arm64"].url' "${tmp}/manifest.json")"
	digest="$(jq -er '.components.macos.platforms["darwin-arm64"].sha256' "${tmp}/manifest.json")"
	[[ "${url}" = "${RELEASE_BASE}/macos/${VERSION}/"* ]] || die "unexpected macOS package URL"
	[[ "${digest}" =~ ^[0-9a-fA-F]{64}$ ]] || die "invalid macOS package checksum"
	log "downloading native macOS package ${VERSION}"
	fetch "${url}" "${tmp}/jerboa.pkg"
	printf '%s  %s\n' "${digest}" "${tmp}/jerboa.pkg" | shasum -a 256 -c - \
		|| die "macOS package checksum verification failed"
	pkgutil --check-signature "${tmp}/jerboa.pkg" || die "macOS package signature verification failed"
	spctl --assess --type install "${tmp}/jerboa.pkg" || die "Gatekeeper rejected the macOS package"
	# Stop only the managed user service, after all downloaded bytes are verified.
	if [ -x /usr/local/libexec/jerboa/bin/jerboa ]; then
		/usr/local/libexec/jerboa/bin/jerboa daemon stop
	fi
	sudo installer -pkg "${tmp}/jerboa.pkg" -target /
	# Wrappers preserve the bundle's relative daemon/tools/library lookup.
	for binary in jerboa jerboad; do
		printf '#!/bin/sh\nexec /usr/local/libexec/jerboa/bin/%s "$@"\n' "${binary}" > "${tmp}/${binary}"
		sudo install -d /usr/local/bin
		sudo install -m 0755 "${tmp}/${binary}" "/usr/local/bin/${binary}"
	done
	/usr/local/libexec/jerboa/bin/jerboa daemon start
	[ -z "${FRESH_GENERATED:-}" ] || record_fresh "${state}"
	log "done. Jerboa ${VERSION} with Spark is installed"
	echo "    verify: /usr/local/bin/jerboa status"
}
# remove_user_data deletes one user's ~/.jerboa: images, volumes, snapshots,
# registry credentials and settings.
remove_user_data() {
	local home="$1"
	case "${home}" in
		/?*) ;;
		*) return 0 ;;
	esac
	[ ! -e "${home}/.jerboa" ] || { log "removing ${home}/.jerboa"; rm -rf "${home}/.jerboa"; }
}

uninstall_macos() {
	[ "$(id -u)" -ne 0 ] || die "run the macOS uninstaller without sudo; it requests elevation when needed"
	local desktop="/Applications/Jerboa Desktop.app" binary wrapper
	if [ -d "${desktop}" ]; then
		# Jerboa Desktop runs the same launchd service on the same ~/.jerboa.
		log "Jerboa Desktop is installed: its engine and ~/.jerboa are left to it (uninstall it from its Settings)"
		KEEP_DATA=1
	else
		log "stopping the daemon"
		launchctl bootout "gui/$(id -u)/dev.jerboa.daemon" 2>/dev/null || true
	fi
	for binary in jerboa jerboad; do
		wrapper="/usr/local/bin/${binary}"
		# Only the wrappers this script wrote; Jerboa Desktop's and Homebrew's stay.
		if [ -f "${wrapper}" ] && grep -q "exec /usr/local/libexec/jerboa/bin/${binary} " "${wrapper}"; then
			sudo rm -f "${wrapper}"
		fi
	done
	if [ -d /usr/local/libexec/jerboa ]; then
		log "removing /usr/local/libexec/jerboa"
		sudo rm -rf /usr/local/libexec/jerboa
	fi
	sudo pkgutil --forget dev.jerboa.spark >/dev/null 2>&1 || true
	[ "${KEEP_DATA}" -eq 1 ] || remove_user_data "${HOME:-}"
	log "done. Jerboa is uninstalled"
}

uninstall_linux() {
	[ "$(id -u)" -eq 0 ] || die "run as root: sudo bash install.sh --uninstall"
	if command -v systemctl >/dev/null 2>&1 && [ -e "${UNIT}" ]; then
		log "stopping and removing jerboad.service"
		# Stopping the daemon stops its VMs and removes its network devices.
		systemctl disable --now jerboad.service 2>/dev/null || true
		rm -f "${UNIT}"
		systemctl daemon-reload || true
	fi
	log "removing binaries from ${PREFIX}"
	rm -f "${PREFIX}/jerboa" "${PREFIX}/jerboad"
	rm -rf "${LIBEXEC}"
	rm -rf "${DOC_DIR}"
	rm -f /etc/modules-load.d/jerboa-kvm.conf
	if [ "${KEEP_DATA}" -eq 1 ]; then
		log "keeping ${JERBOA_HOME}, ${ENV_DIR} and ~/.jerboa (--keep-data)"
	else
		log "removing ${JERBOA_HOME} and ${ENV_DIR}"
		rm -rf "${JERBOA_HOME}" "${ENV_DIR}"
		if id "${JERBOA_USER}" >/dev/null 2>&1; then
			userdel "${JERBOA_USER}" 2>/dev/null || true
		fi
		if getent group "${JERBOA_USER}" >/dev/null 2>&1; then
			groupdel "${JERBOA_USER}" 2>/dev/null || true
		fi
		# The CLI configuration of the user who ran sudo, as the installer wrote it.
		remove_user_data "$(getent passwd "${SUDO_USER:-root}" | cut -d: -f6)"
	fi
	log "done. Jerboa is uninstalled"
	echo "    The packages the installer added with apt (curl, jq, minisign…) are"
	echo "    shared with the rest of the system and were left in place."
}

case "$(uname -s)" in
	Darwin)
		if [ "${UNINSTALL}" -eq 1 ]; then uninstall_macos; else install_macos; fi
		exit 0 ;;
	Linux) ;;
	*) die "supported platforms: Linux x86_64 and macOS Apple Silicon" ;;
esac
if [ "${UNINSTALL}" -eq 1 ]; then
	uninstall_linux
	exit 0
fi

[ "$(uname -s)" = Linux ] || die "this installer requires Linux"
[ "$(uname -m)" = x86_64 ] || die "the published Linux daemon currently supports x86_64 only"
[ "$(id -u)" -eq 0 ] || die "run as root: sudo bash install.sh"
command -v apt-get >/dev/null 2>&1 || die "this installer targets Debian/Ubuntu (apt-get not found)"
command -v systemctl >/dev/null 2>&1 || die "systemd is required (systemctl not found)"
[ -d /run/systemd/system ] || die "systemd must be running as the system manager"
# Spark runs guests on KVM and nothing else: without it there is nothing to install.
[ -e /dev/kvm ] || die "/dev/kvm not present: enable virtualization (or nested virtualization in a VM) and run the installer again"

if [ -f "${ENV_FILE}" ]; then
	# Preserve credentials on upgrades; never execute an environment file as shell.
	token="$(sed -n 's/^JERBOA_AUTH_TOKEN=//p' "${ENV_FILE}")"
	[[ "${token}" =~ ^[0-9a-fA-F]{64}$ ]] || die "existing ${ENV_FILE} has an invalid token; refusing to overwrite it"
else
	token="$(head -c32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
fi

log "installing runtime dependencies"
# What the installer itself uses (curl, jq, minisign, kmod for the KVM
# module) and certificates for jerboad's downloads. Spark, the kernel and
# burrow are static and need nothing else.
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends \
	kmod \
	ca-certificates curl jq minisign

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
fetch() {
	curl --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 300 \
		--retry 3 -fsSL -A jerboa-installer/1.0 "$1" -o "$2"
}
# fetch_optional is fetch for a file older releases do not publish: it returns
# 1 when the origin answers 404 and stops on any other failure, so an outage
# is not mistaken for an absent file.
fetch_optional() {
	local code
	code="$(curl --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 300 \
		--retry 3 -sSL -A jerboa-installer/1.0 -w '%{http_code}' "$1" -o "$2")" || die "download failed: $1"
	case "${code}" in
		200) return 0 ;;
		404) return 1 ;;
		*) die "HTTP ${code} from $1" ;;
	esac
}

log "resolving Jerboa ${VERSION}"
fetch "${RELEASE_BASE}/channels/stable.json" "${tmp}/stable.json"
fetch "${RELEASE_BASE}/channels/stable.json.minisig" "${tmp}/stable.json.minisig"
minisign -Vm "${tmp}/stable.json" -x "${tmp}/stable.json.minisig" -P "${PUBLIC_KEY}" >/dev/null \
	|| die "release manifest signature verification failed"
check_fresh "${tmp}/stable.json" "${ENV_DIR}/release-state.json"
if [ "${VERSION}" = latest ]; then
	VERSION="$(jq -er '.components.cli.version' "${tmp}/stable.json")"
	[ "${VERSION}" = "$(jq -er '.components.daemon.version' "${tmp}/stable.json")" ] \
		|| die "stable CLI and daemon versions differ; refusing a mixed installation"
fi
[[ "${VERSION}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || die "invalid release manifest version"

# A version other than the current stable one is checked against the signed
# manifest published with that release.
manifest="${tmp}/stable.json"
if [ "${VERSION}" != "$(jq -er '.components.cli.version' "${tmp}/stable.json")" ]; then
	fetch "${RELEASE_BASE}/releases/${VERSION}/manifest.json" "${tmp}/release.json" \
		|| die "${VERSION} has no signed release manifest; install a newer version"
	fetch "${RELEASE_BASE}/releases/${VERSION}/manifest.json.minisig" "${tmp}/release.json.minisig" \
		|| die "${VERSION} has no signed release manifest; install a newer version"
	minisign -Vm "${tmp}/release.json" -x "${tmp}/release.json.minisig" -P "${PUBLIC_KEY}" >/dev/null \
		|| die "release manifest signature verification failed"
	# Pinned versions skip the freshness check (older releases are older),
	# never the channel.
	check_channel "${tmp}/release.json"
	manifest="${tmp}/release.json"
fi

for component in cli daemon; do
	binary=jerboa
	[ "${component}" != daemon ] || binary=jerboad
	url="${RELEASE_BASE}/${component}/${VERSION}/${binary}-linux-amd64"
	log "downloading ${binary} ${VERSION}"
	[ "${VERSION}" = "$(jq -er --arg c "${component}" '.components[$c].version' "${manifest}")" ] \
		|| die "the signed manifest does not list ${component} ${VERSION}"
	digest="$(jq -er --arg c "${component}" '.components[$c].platforms["linux-amd64"].sha256' "${manifest}")"
	size="$(jq -r --arg c "${component}" '.components[$c].platforms["linux-amd64"].size // empty' "${manifest}")"
	[[ "${digest}" =~ ^[0-9a-fA-F]{64}$ ]] || die "invalid ${component} checksum in manifest"
	# The zstd variant is a third of the size. Its output is capped at the
	# signed size and checked against the signed checksum like the plain
	# binary; any failure falls back to the plain download.
	if ! [[ "${size}" =~ ^[0-9]+$ ]] || ! command -v zstd >/dev/null 2>&1 \
		|| ! fetch "${url}.zst" "${tmp}/${binary}.zst" \
		|| ! zstd -dcq "${tmp}/${binary}.zst" | head -c "$((size + 1))" > "${tmp}/${binary}" \
		|| ! printf '%s  %s\n' "${digest}" "${tmp}/${binary}" | sha256sum -c --status -; then
		fetch "${url}" "${tmp}/${binary}"
	fi
	printf '%s  %s\n' "${digest}" "${tmp}/${binary}" | sha256sum -c - \
		|| die "${binary} checksum verification failed"
done

# fetch_pinned downloads url to out and refuses any bytes whose SHA-256 is
# not the pinned one.
fetch_pinned() {
	local name="$1" url="$2" digest="$3" out="$4"
	log "downloading ${name}"
	fetch "${url}" "${out}"
	printf '%s  %s\n' "${digest}" "${out}" | sha256sum -c - >/dev/null \
		|| die "${name} checksum verification failed"
}
fetch_pinned spark "${SPARK_URL}" "${SPARK_SHA256}" "${tmp}/spark.tar.gz"
tar -xzf "${tmp}/spark.tar.gz" -C "${tmp}" ./spark
[ -f "${tmp}/spark" ] || die "the Spark archive does not contain the spark executable"
fetch_pinned "the jerboa kernel" "${KERNEL_URL}" "${KERNEL_SHA256}" "${tmp}/jkernel"
fetch_pinned burrow "${BURROW_URL}" "${BURROW_SHA256}" "${tmp}/burrow"

# The license texts are listed in the release's inventory, which the release
# signs with the same key as its manifest and a trusted comment naming the
# version. A release published before they were added has none: its install
# goes on without them. Anything published that does not verify stops here,
# before the system is changed.
licenses=()
if fetch_optional "${RELEASE_BASE}/releases/${VERSION}/inventory.json" "${tmp}/inventory.json"; then
	fetch "${RELEASE_BASE}/releases/${VERSION}/inventory.json.minisig" "${tmp}/inventory.json.minisig"
	comment="$(minisign -Q -Vm "${tmp}/inventory.json" -x "${tmp}/inventory.json.minisig" -P "${PUBLIC_KEY}")" \
		|| die "release inventory signature verification failed"
	[[ "${comment}" =~ ^candidate:[0-9A-Za-z_-]+\ version:(.+)$ ]] && [ "${BASH_REMATCH[1]}" = "${VERSION}" ] \
		|| die "the release inventory is not signed for ${VERSION}"
	[ "$(jq -r '.version // empty' "${tmp}/inventory.json")" = "${VERSION}" ] \
		|| die "the release inventory is not the one of ${VERSION}"
	for name in "${LICENSE_FILES[@]}"; do
		key="releases/${VERSION}/${name}"
		digest="$(jq -r --arg k "${key}" '.assets[$k].sha256 // empty' "${tmp}/inventory.json")"
		[ -n "${digest}" ] || continue
		[[ "${digest}" =~ ^[0-9a-f]{64}$ ]] || die "invalid ${name} checksum in the release inventory"
		fetch "${RELEASE_BASE}/${key}" "${tmp}/license-${name}"
		printf '%s  %s\n' "${digest}" "${tmp}/license-${name}" | sha256sum -c - >/dev/null \
			|| die "${name} checksum verification failed"
		licenses+=("${name}")
	done
fi
[ "${#licenses[@]}" -gt 0 ] || log "${VERSION} publishes no license texts to install"

# Stage replacements beside their destination, then rename. Overwriting a
# running executable directly can fail with ETXTBSY during upgrades.
install -d "${PREFIX}"
for binary in jerboa jerboad; do
	stage="$(mktemp "${PREFIX}/.${binary}.XXXXXX")"
	install -m 0755 "${tmp}/${binary}" "${stage}"
	mv -f "${stage}" "${PREFIX}/${binary}"
done
install -d "${LIBEXEC}"
for file in spark:0755 jkernel:0644 burrow:0755; do
	stage="$(mktemp "${LIBEXEC}/.${file%%:*}.XXXXXX")"
	install -m "${file##*:}" "${tmp}/${file%%:*}" "${stage}"
	mv -f "${stage}" "${LIBEXEC}/${file%%:*}"
done
if [ "${#licenses[@]}" -gt 0 ]; then
	log "installing license texts in ${DOC_DIR}"
	install -d "${DOC_DIR}"
	for name in "${licenses[@]}"; do
		install -m 0644 "${tmp}/license-${name}" "${DOC_DIR}/${name}"
	done
fi

log "ensuring KVM module is loaded at boot"
# A stock host usually loads it by itself; persist it so a fresh boot always
# has /dev/kvm for Spark.
install -d /etc/modules-load.d
echo kvm > /etc/modules-load.d/jerboa-kvm.conf

log "creating ${JERBOA_USER} system user"
getent group "${JERBOA_USER}" >/dev/null 2>&1 || groupadd --system "${JERBOA_USER}"
if ! id "${JERBOA_USER}" >/dev/null 2>&1; then
	useradd --system --gid "${JERBOA_USER}" --create-home --home-dir "${JERBOA_HOME}" \
		--shell /usr/sbin/nologin "${JERBOA_USER}"
fi
# KVM access for Spark without root.
getent group kvm >/dev/null 2>&1 || groupadd --system kvm
usermod -aG kvm "${JERBOA_USER}"
install -d -o "${JERBOA_USER}" -g "${JERBOA_USER}" -m 0750 "${JERBOA_HOME}"

log "preparing daemon auth token"
# The daemon binds loopback TCP, reachable by any local process, so it always
# requires a token (jerboad reads JERBOA_AUTH_TOKEN). The same token goes to the
# CLI user's config below so the handshake is transparent.
install -d -m 0750 "${ENV_DIR}"
umask 077
cat > "${ENV_FILE}" <<EOF
JERBOA_AUTH_TOKEN=${token}
EOF
umask 022
chown root:"${JERBOA_USER}" "${ENV_FILE}"
chmod 0640 "${ENV_FILE}"

endpoint="tcp://127.0.0.1:${JERBOA_PORT}"

log "writing systemd unit ${UNIT}"
cat > "${UNIT}" <<EOF
[Unit]
Description=jerboa unikernel engine daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${JERBOA_USER}
SupplementaryGroups=kvm
Environment=HOME=${JERBOA_HOME}
WorkingDirectory=${JERBOA_HOME}
# Guest networks run on a switch in user space: the only privilege left is
# publishing a port below 1024. jerboad drops it before it starts Spark.
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
# The daemon and its VMMs never gain privileges, keep /tmp to themselves and
# cannot modify the OS.
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=full
RestrictSUIDSGID=yes
LockPersonality=yes
# --cpu-shares and --memory-max put each VM's Spark in a cgroup below the
# service's own: the daemon may manage that subtree with these controllers.
Delegate=cpu memory
EnvironmentFile=${ENV_FILE}
ExecStart=${PREFIX}/jerboad --host ${endpoint} --spark-bin ${LIBEXEC}/spark --jerboa-kernel ${LIBEXEC}/jkernel --burrow ${LIBEXEC}/burrow
Restart=on-failure
RestartSec=2

[Install]
WantedBy=multi-user.target
EOF

log "enabling and starting jerboad"
systemctl daemon-reload
systemctl enable jerboad.service
systemctl restart jerboad.service
systemctl is-active --quiet jerboad.service || die "jerboad failed to start; inspect journalctl -u jerboad"
# systemd reports the service active as soon as it starts; the API listens
# a moment later. Wait for it, so a script that runs jerboa next finds it.
for _ in $(seq 60); do
	(exec 3<>"/dev/tcp/127.0.0.1/${JERBOA_PORT}") 2>/dev/null && break
	systemctl is-active --quiet jerboad.service || die "jerboad stopped while starting; inspect journalctl -u jerboad"
	sleep 0.5
done
(exec 3<>"/dev/tcp/127.0.0.1/${JERBOA_PORT}") 2>/dev/null || die "jerboad does not listen on ${endpoint} after 30 seconds; inspect journalctl -u jerboad"
record_fresh "${ENV_DIR}/release-state.json"

# Point the invoking user's CLI at the daemon with the shared token. SUDO_USER
# is the human who ran sudo; fall back to root when invoked as root directly.
target_user="${SUDO_USER:-root}"
target_home="$(getent passwd "${target_user}" | cut -d: -f6)"
target_group="$(id -gn "${target_user}")"
if [ -n "${target_home}" ]; then
	cfg_dir="${target_home}/.jerboa"
	cfg="${cfg_dir}/config.toml"
	if [ -e "${cfg}" ]; then
		log "leaving existing ${cfg} untouched (set [daemon] endpoint/token manually if needed)"
	else
		install -d -o "${target_user}" -g "${target_group}" "${cfg_dir}"
		umask 077
		cat > "${cfg}" <<EOF
[daemon]
endpoint = "${endpoint}"
token = "${token}"
EOF
		chown "${target_user}:${target_group}" "${cfg}"
		chmod 0600 "${cfg}"
		umask 022
		log "wrote ${cfg}"
	fi
fi

echo
log "done. Jerboa ${VERSION}: jerboad is running at ${endpoint} on Spark"
echo "    status:  systemctl status jerboad"
echo "    logs:    journalctl -u jerboad -f"
echo "    verify:  jerboa status"
