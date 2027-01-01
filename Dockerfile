# SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# This Dockerfile is designed for multi-architecture builds using `docker buildx`.
# Use scripts/build-docker.sh to build this image.
#
# Vendored Go source, runtime package sources and image notices are under
# /usr/share/third_party/.

# Define build arguments for OS, version, and CUDA.
# Example: --build-arg OS_NAME=ubuntu --build-arg OS_VERSION=24.04
ARG OS_NAME="ubuntu"
ARG OS_VERSION="22.04"
ARG CUDA_VERSION="12.4.1"

# ==============================================================================
# Stage 1: Builder - Build gpud binary and vendor Go dependencies
# ==============================================================================
FROM golang:1.27.4 AS builder
ARG TARGETOS
ARG TARGETARCH
ARG BUILDPLATFORM
ARG GPUD_VERSION

WORKDIR /workspace

# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum

# Download dependencies to module cache (for caching)
RUN go mod download

# Copy source code BEFORE vendoring so Go can analyze imports
COPY api/ api/
COPY client/ client/
COPY cmd/ cmd/
COPY components/ components/
COPY docs/ docs/
COPY pkg/ pkg/
COPY version/ version/
COPY Makefile Makefile
COPY notices.go LICENSE NOTICE THIRD-PARTY.txt ./

# Create vendor directory with all source code (for compliance)
# Must be after source code copy so Go can analyze imports
RUN go mod vendor

# Build the binary. The build context intentionally excludes .git, so the
# caller must pass the version resolved from the source checkout.
RUN test -n "${GPUD_VERSION}" && \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} make VERSION="${GPUD_VERSION}"

# ==============================================================================
# Stage 2: Install runtime packages on top of CUDA
# ==============================================================================
FROM nvidia/cuda:${CUDA_VERSION}-runtime-${OS_NAME}${OS_VERSION} AS cuda-base
FROM cuda-base AS runtime
WORKDIR /

# OCI image metadata. Mirrors the Helm chart's Chart.yaml/README so registries
# (e.g. nvcr.io) surface the same description, source, and license for the image.
# ref. https://github.com/opencontainers/image-spec/blob/main/annotations.md
LABEL org.opencontainers.image.title="gpud" \
      org.opencontainers.image.description="GPUd automates monitoring, diagnostics, and issue identification for GPUs" \
      org.opencontainers.image.source="https://github.com/leptonai/gpud" \
      org.opencontainers.image.url="https://github.com/leptonai/gpud" \
      org.opencontainers.image.documentation="https://github.com/leptonai/gpud" \
      org.opencontainers.image.vendor="leptonai" \
      org.opencontainers.image.licenses="Apache-2.0"

# Install required runtime dependencies not included in the NVIDIA CUDA runtime image.
# NOTE: gnupg is installed temporarily for Docker GPG key verification, then purged
# to address CVE-2025-68973 (out-of-bounds write in GnuPG armor_filter before 2.4.9)
# Upgrade apt/libapt-pkg and OpenSSL's installed shared library explicitly;
# Ubuntu 24.04 renamed libssl3 to libssl3t64 and libapt-pkg6.0 to libapt-pkg6.0t64.
RUN apt-get update && \
  apt-get install -y --no-install-recommends \
  apt \
  "$(dpkg-query -W -f='${binary:Package}' 'libapt-pkg6.0*')" \
  ca-certificates \
  curl \
  gnupg \
  openssl \
  "$(dpkg-query -W -f='${binary:Package}' 'libssl3*')" \
  pciutils \
  dmidecode \
  util-linux \
  kmod \
  sudo && \
  # Install Docker from official repository to get patched version (CVE-2024-41110)
  install -m 0755 -d /etc/apt/keyrings && \
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg | gpg --dearmor -o /etc/apt/keyrings/docker.gpg && \
  chmod a+r /etc/apt/keyrings/docker.gpg && \
  echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu \
  $(. /etc/os-release && echo "$VERSION_CODENAME") stable" | tee /etc/apt/sources.list.d/docker.list > /dev/null && \
  apt-get update && \
  # containerd.io is not installed: gpud talks to the host's containerd over
  # its CRI socket, and the package's bundled Go binaries carry unfixed CVEs.
  apt-get install -y --no-install-recommends docker-ce-cli && \
  # Remove gnupg and related packages to address CVE-2025-68973
  # These are only needed for GPG key verification during build, not at runtime
  apt-get purge -y --auto-remove gnupg gnupg-l10n gnupg-utils gpg gpg-agent gpg-wks-client gpg-wks-server gpgconf gpgsm dirmngr && \
  # Fail supported Ubuntu builds unless packages include Ubuntu's
  # CVE-2026-109518 (apt), CVE-2026-45447, and CVE-2026-84782 (openssl) fixes.
  . /etc/os-release && \
  if [ "$VERSION_CODENAME" = "jammy" ]; then \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' apt)" ge "2.4.15ubuntu0.1" && \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' libapt-pkg6.0)" ge "2.4.15ubuntu0.1" && \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' openssl)" ge "3.0.2-0ubuntu1.30" && \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' libssl3)" ge "3.0.2-0ubuntu1.30"; \
  elif [ "$VERSION_CODENAME" = "noble" ]; then \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' apt)" ge "2.8.4ubuntu0.1" && \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' libapt-pkg6.0t64)" ge "2.8.4ubuntu0.1" && \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' openssl)" ge "3.0.13-0ubuntu3.16" && \
    dpkg --compare-versions "$(dpkg-query -W -f='${Version}' libssl3t64)" ge "3.0.13-0ubuntu3.16"; \
  fi && \
  # util-linux provides findmnt, which the disk component shells out to.
  command -v findmnt >/dev/null && \
  findmnt --version >/dev/null && \
  rm -rf /var/lib/apt/lists/*

# ==============================================================================
# Stage 3: Fetch sources for new and upgraded Ubuntu packages
# ==============================================================================
FROM ${OS_NAME}:${OS_VERSION} AS apt-sources
WORKDIR /apt-sources/packages

# Ubuntu 24.04 uses deb822 sources. Ubuntu 22.04 uses sources.list.
RUN if [ -f /etc/apt/sources.list.d/ubuntu.sources ]; then \
      sed -i 's/^Types: deb$/Types: deb deb-src/' /etc/apt/sources.list.d/ubuntu.sources; \
    else \
      sed -i 's/^# deb-src/deb-src/' /etc/apt/sources.list; \
    fi

RUN --mount=type=bind,from=cuda-base,source=/var/lib/dpkg,target=/tmp/base-dpkg \
    --mount=type=bind,from=runtime,source=/var/lib/dpkg,target=/tmp/runtime-dpkg \
    --mount=type=bind,source=scripts/image-notices,target=/tmp/image-notices \
    apt-get update && \
    chown _apt . && \
    bash /tmp/image-notices/apt-sources.sh /tmp/base-dpkg /tmp/runtime-dpkg && \
    chown root:root .

# ==============================================================================
# Stage 4: Add GPUd, source archives and notices to the runtime image
# ==============================================================================
FROM runtime
# Copy the gpud binary
COPY --from=builder /workspace/bin/gpud /usr/local/bin/gpud
COPY LICENSE NOTICE /usr/share/doc/gpud/

# ==============================================================================
# Third-Party Source Code
# ==============================================================================
COPY --from=builder /workspace/vendor /usr/share/third_party/go/vendor
COPY --from=builder /usr/local/go/LICENSE /usr/local/go/VERSION /usr/share/third_party/go/
COPY --from=apt-sources /apt-sources/packages /usr/share/third_party/apt/

# Inventory the target filesystem after package installation and removal.
RUN --mount=type=bind,source=scripts/image-notices,target=/tmp/image-notices \
    --mount=type=bind,source=THIRD-PARTY.txt,target=/tmp/gpud-source-notices.txt \
    gpud licenses THIRD-PARTY.txt > /tmp/gpud-embedded-notices.txt && \
    cmp /tmp/gpud-embedded-notices.txt /tmp/gpud-source-notices.txt && \
    rm /tmp/gpud-embedded-notices.txt && \
    bash /tmp/image-notices/generate.sh /tmp/gpud-source-notices.txt && \
    ln -s MANIFEST.txt /usr/share/third_party/THIRD-PARTY.txt && \
    bash /tmp/image-notices/verify.sh

ENTRYPOINT ["/usr/local/bin/gpud"]
