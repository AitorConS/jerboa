# Builds the dedicated jerboa WSL2 root filesystem: a self-contained Linux
# environment with jerboad, qemu, firecracker, and the kernel build toolchain.
# distro/build.sh exports this image's filesystem to a tarball that the client
# imports with `wsl --import`, the way Docker Desktop ships its own distro.
# Pinned by digest (the ubuntu:24.04 multi-arch index, as in packages.yml):
# this filesystem is signed into releases, so its base must not change under
# a tag.
FROM ubuntu:24.04@sha256:68ee22004a9109b44973313b02ff7b1de250f1de0f5ecb628d73f579aaff33ac

# The archive's SHA-256 is pinned with its version, as in scripts/install.sh.
ARG FIRECRACKER_VERSION=v1.17.0
ARG FC_ARCH=x86_64
ARG FIRECRACKER_SHA256=06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558

# Runtime deps: qemu, networking for the firecracker tap device, nftables for
# the guest network guard, e2fsprogs for the image build toolchain, and
# certs/curl for runtime downloads.
# Docs, man pages and locales are stripped: this rootfs is a headless daemon
# distro, and `wsl --import` ships the flattened filesystem, so every file
# removed here shrinks the tarball users download. Each package's
# /usr/share/doc/<package>/copyright stays: it holds the license texts (GPL,
# LGPL, BSD and others) that redistributing those binaries requires.
RUN apt-get update && apt-get install -y --no-install-recommends \
        qemu-system-x86 qemu-utils \
        iproute2 iptables nftables \
        e2fsprogs \
        kmod \
        ca-certificates curl \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt \
        /usr/share/man /usr/share/info /usr/share/lintian /usr/share/locale \
    && find /usr/share/doc -mindepth 2 ! -type d ! -name copyright -delete \
    && find /usr/share/doc -mindepth 1 -type d -empty -delete

# Firecracker binary, with the license, notice and third-party texts from its
# release archive (Apache-2.0, plus BSD-licensed Chromium OS code).
RUN curl -fsSL "https://github.com/firecracker-microvm/firecracker/releases/download/${FIRECRACKER_VERSION}/firecracker-${FIRECRACKER_VERSION}-${FC_ARCH}.tgz" \
        -o /tmp/fc.tgz \
    && echo "${FIRECRACKER_SHA256}  /tmp/fc.tgz" | sha256sum -c - \
    && tar -xzf /tmp/fc.tgz -C /tmp \
    && install -m 0755 "/tmp/release-${FIRECRACKER_VERSION}-${FC_ARCH}/firecracker-${FIRECRACKER_VERSION}-${FC_ARCH}" \
        /usr/local/bin/firecracker \
    && install -d /usr/local/share/doc/firecracker \
    && install -m 0644 -t /usr/local/share/doc/firecracker \
        "/tmp/release-${FIRECRACKER_VERSION}-${FC_ARCH}/LICENSE" \
        "/tmp/release-${FIRECRACKER_VERSION}-${FC_ARCH}/NOTICE" \
        "/tmp/release-${FIRECRACKER_VERSION}-${FC_ARCH}/THIRD-PARTY" \
    && rm -rf /tmp/fc.tgz "/tmp/release-${FIRECRACKER_VERSION}-${FC_ARCH}"

# jerboad daemon, staged into the build context by distro/build.sh.
COPY jerboad /usr/local/bin/jerboad
RUN chmod 0755 /usr/local/bin/jerboad
# Jerboa's own license and notice and the license texts of the Go modules
# linked into jerboad, staged by distro/build.sh.
COPY LICENSE NOTICE THIRD_PARTY_LICENSES-go.txt /usr/local/share/doc/jerboa/

# Kernel build toolchain at the daemon's default cache dir (root's home), so
# image builds and the firecracker kernel resolve locally without downloads.
COPY tools/ /root/.jerboa/tools/

# A dedicated interactive user; the daemon itself runs as root for firecracker.
RUN useradd -m -s /bin/bash jerboa
COPY wsl.conf /etc/wsl.conf
# Loads the KVM module at distro boot (referenced by wsl.conf [boot] command).
COPY load-kvm.sh /usr/local/sbin/load-kvm.sh
RUN chmod 0755 /usr/local/sbin/load-kvm.sh

LABEL org.jerboa.distro="jerboa"
CMD ["/bin/bash"]
