# syntax=docker/dockerfile:1

# Stage 1a: Build kvr-server from the kvrust repository (pinned to a specific
# commit for supply-chain integrity — a compromised upstream repo would be
# built into every image. Bump the commit when updating kvr-server).
# Last verified: 2026-11-09, commit 9b4c0f9… (tag v0.2.0)
FROM rust:1-bookworm@sha256:77fac8b98f9f46062bb680b6d25d5bcaabfc400143952ebc572e924bcbedc3fa AS kvr-builder
WORKDIR /build
RUN git clone https://github.com/treeol/kvrust.git . \
    && git checkout 9b4c0f95923b5b50fde8e9c004b656af8ab2c7b7
RUN cargo build --release --locked --bin kvr-server

# Sandbox runtime Go toolchain. go.mod (minimum 1.25.0) governs building
# wakil on the host/CI; this image provides the Go toolchain used inside the
# sandbox container by the agent (building user projects, gopls, etc.). It may
# be newer than the go.mod minimum — the Go toolchain is forward-compatible.
# See README "Requirements".
FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS go-toolchain

FROM debian:bookworm-slim@sha256:96e378d7e6531ac9a15ad505478fcc2e69f371b10f5cdf87857c4b8188404716

# Copy the Go toolchain into /usr/local/go (same location as the official image).
COPY --from=go-toolchain /usr/local/go /usr/local/go

# Copy the pre-built kvr-server binary.
COPY --from=kvr-builder /build/target/release/kvr-server /usr/local/bin/kvr-server

# Single apt layer: bootstrap curl/gnupg, add NodeSource 20 LTS repo, the
# Docker apt repo (docker-cli + compose plugin), and the GitHub CLI apt repo,
# then install all dev tools, clean apt caches.
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
           ca-certificates \
           curl \
           gnupg \
    && mkdir -p /etc/apt/keyrings \
    && curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key \
       | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg \
    && echo "deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_20.x nodistro main" \
       > /etc/apt/sources.list.d/nodesource.list \
    && curl -fsSL https://download.docker.com/linux/debian/gpg \
       | gpg --dearmor -o /etc/apt/keyrings/docker.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/debian bookworm stable" \
       > /etc/apt/sources.list.d/docker.list \
    && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
       -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
       > /etc/apt/sources.list.d/github-cli.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
           git \
           jq \
           make \
           build-essential \
           python3 \
           python3-pip \
           python3-venv \
           nodejs \
           docker-ce-cli \
           docker-compose-plugin \
           openssh-client \
           procps \
           chromium \
           fonts-liberation \
           libasound2 \
           libatk-bridge2.0-0 \
           libatk1.0-0 \
           libatspi2.0-0 \
           libcups2 \
           libdbus-1-3 \
           libdrm2 \
           libgbm1 \
           libgtk-3-0 \
           libnss3 \
           libpango-1.0-0 \
           libx11-6 \
           libxcomposite1 \
           libxdamage1 \
           libxext6 \
           libxfixes3 \
           libxrandr2 \
           libxkbcommon0 \
           clangd \
           gh \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

# Backup copy of files needed post-tmpfs-mount, kept outside /etc. The
# sandbox hardening mounts --tmpfs=/etc at container start (see
# internal/exec/exec.go dockerHardeningArgs) for a writable /etc/passwd —
# but a tmpfs mount replaces the ENTIRE /etc directory with an empty
# filesystem, silently wiping everything apt installed there at build time:
#   - /etc/ssl/certs/ca-certificates.crt (apt-get install ca-certificates):
#     every TLS client (curl, git, the headless browser) fails cert
#     verification post-start — curl "error setting certificate file",
#     chromedp "context canceled" on navigation.
#   - /etc/chromium.d/* (apt-get install chromium): the chromium launcher
#     script sources every file in this directory; on an empty tmpfs the
#     glob doesn't expand and `.` (source) fails on the literal string,
#     aborting the launcher before Chromium even starts.
#   - /etc/alternatives/* (dpkg alternatives): Debian manages compiler and
#     utility symlinks (/usr/bin/cc, /usr/bin/c++, /usr/bin/awk, c89, c99)
#     via /usr/bin/<name> -> /etc/alternatives/<name> -> real binary. On an
#     empty tmpfs these all dangle, breaking cc/c++/awk and any build system
#     (cargo, node-gyp, configure) that defaults to cc.
# These backups are restored into the fresh tmpfs by restoreEtcBackups
# (host-side, right after container start) — same pattern as
# ensurePasswdEntry for /etc/passwd.
RUN mkdir -p /usr/local/share/wakil-etc-backup/ssl-certs \
             /usr/local/share/wakil-etc-backup/chromium.d \
             /usr/local/share/wakil-etc-backup/alternatives \
    && cp /etc/ssl/certs/ca-certificates.crt /usr/local/share/wakil-etc-backup/ssl-certs/ \
    && cp -a /etc/chromium.d/. /usr/local/share/wakil-etc-backup/chromium.d/ \
    && cp -a /etc/alternatives/. /usr/local/share/wakil-etc-backup/alternatives/

# Rust: install rustup and the stable toolchain into /usr/local so the
# binaries are never shadowed by a workspace volume mount on /root.
#
# Supply-chain hardening: rustup is pinned to v1.29.0 and verified against
# its published SHA-256 checksum. The binary is downloaded from
# static.rust-lang.org (the same CDN that serves Rust releases) rather than
# the sh.rustup.rs installer script — this eliminates the "curl | sh" blind-
# execute pattern. The checksum is published alongside the binary at the
# .sha256 sibling URL. Bump the version + checksum together when updating.
#
# Previous approach (curl | sh from sh.rustup.rs) is documented as a known
# supply-chain risk by the rustup project itself; this pinned approach is
# the paranoid alternative.
ENV RUSTUP_HOME=/usr/local/rustup \
    CARGO_HOME=/usr/local/cargo
# Multi-arch: the release pipeline builds linux/amd64 and linux/arm64 from this
# file; each arch has its own pinned rustup-init checksum (from the .sha256
# sibling of each binary at static.rust-lang.org).
ARG TARGETARCH
RUN case "${TARGETARCH:-$(dpkg --print-architecture)}" in \
      amd64) ARCH=x86_64-unknown-linux-gnu; \
             RUSTUP_SHA256=4acc9acc76d5079515b46346a485974457b5a79893cfb01112423c89aeb5aa10 ;; \
      arm64) ARCH=aarch64-unknown-linux-gnu; \
             RUSTUP_SHA256=9732d6c5e2a098d3521fca8145d826ae0aaa067ef2385ead08e6feac88fa5792 ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && RUSTUP_VERSION=1.29.0 \
    && curl -fsSL -o /tmp/rustup-init \
       "https://static.rust-lang.org/rustup/archive/${RUSTUP_VERSION}/${ARCH}/rustup-init" \
    && echo "${RUSTUP_SHA256}  /tmp/rustup-init" | sha256sum -c - \
    && chmod +x /tmp/rustup-init \
    && /tmp/rustup-init -y --default-toolchain stable --profile minimal --no-modify-path \
    && /usr/local/cargo/bin/rustup component add rust-analyzer \
    && rm /tmp/rustup-init

# Go workspace also lives outside /root for the same reason.
ENV GOPATH=/usr/local/go-workspace

ENV PATH="/usr/local/go/bin:/usr/local/go-workspace/bin:/usr/local/cargo/bin:${PATH}"

# golangci-lint — pinned to v2.15.0, matching CI (.github/workflows/ci.yml)
# and scripts/golangci_pin.txt. This is the Docker Hub tag digest (the same
# form the old v2.11.1 pin used); scripts/golangci_pin.txt keeps the
# tarball/binary digests for the testbed harness install — the two formats
# are unrelated, the versions must agree.
# Installed via digest-pinned multi-stage COPY from the official image rather
# than curl|sh: this matches the Dockerfile's supply-chain posture (base images
# are digest-pinned, kvrust is commit-pinned) and avoids executing a remote
# script at build time. The version MUST match CI to keep local pre-push lint
# parity — bump both together; scripts/check_go_version_pins.sh enforces all
# four pins (go.mod, this file, .github/workflows/ci.yml, scripts/golangci_pin.txt).
COPY --from=golangci/golangci-lint:v2.15.0@sha256:fbfcfd12a6f8d7f1b97b3362ca80fc2a244d46863148c73cb88e7793af96c481 /usr/bin/golangci-lint /usr/local/bin/golangci-lint

# gopls — pinned to v0.22.0. protocol.go in internal/lsp/ is transcribed from
# gopls v0.22.0 internal/protocol (tsprotocol.go). A version bump here MUST be
# accompanied by a re-diff of the union types (esp. DocumentChange) in protocol.go.
RUN go install golang.org/x/tools/gopls@v0.22.0

# hisn — rootless sandbox backend (github.com/treeol/hisn, pinned to v0.6.7;
# the default backend of release builds when usable).
# Installed into the wakil-dev image so the allow_userns acceptance test can
# run `hisn check` for real instead of skipping. The binary is multi-arch
# (amd64/arm64), downloaded from the GitHub release and SHA256-verified.
# 0.6.7 is the first release whose proxy gates signing by seat role
# (owner/member sign, observer refused SSH_AGENT_FAILURE), with no wire
# change (protocol revision 4, so 0.6.5 clients keep working). It sits on
# 0.6.5, the first release whose open-mode enforcement is sound end-to-end:
# 0.6.1 fixed a policy bypass where network = "open" did not fully enforce
# the network policy for a socket handed to a program before a connect that
# then failed, and 0.6.2 closed the remaining open-mode timing gap (the
# supervisor now executes every listen and INET connect/bind itself, so open
# mode is enforced independently of when the program races a connect). 0.6.2+
# requires Landlock ABI v4 (kernel 6.7) for network = "open". 0.6.0 added
# `network = "open"` (outbound TCP to public
# addresses only) on top
# of 0.5.x's additive ls --json and sessioninfo fields, and 0.4.2's
# `run --detach` contract, supervisor.pid, `ls --prune --name-prefix`,
# named sessions, hisn-ls/v2 states, the client record on control requests,
# `hisn stop`, and 0.3.3's profiles, services, risk labels,
# [home]/[rootfs]/[ssh], src:dst known_hosts mounts. It is the minimum for hisn
# to be the default backend.
#
# This file is the single place the sandbox image's hisn version lives
# (CONTRIBUTING.md points here). Bump HISN_VERSION and both arch SHA256s
# together when updating. The checksums are published at the release page as
# SHA256SUMS.
ARG TARGETARCH
RUN case "${TARGETARCH:-$(dpkg --print-architecture)}" in \
      amd64) HISN_ARCH=x86_64-linux-gnu; \
             HISN_SHA256=d438caaedbd5b56d0b7e7cc34614fa36d5ff1eecf6b3cabd644a67b7be17cb0e ;; \
      arm64) HISN_ARCH=aarch64-linux-gnu; \
             HISN_SHA256=e28b2342332b87269f3b03048dd9d49c16bd375632cec6735ea204b7d4fbe7cd ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && HISN_VERSION=0.6.7 \
    && curl -fsSL -o /tmp/hisn \
       "https://github.com/treeol/hisn/releases/download/v${HISN_VERSION}/hisn-${HISN_ARCH}" \
    && echo "${HISN_SHA256}  /tmp/hisn" | sha256sum -c - \
    && chmod +x /tmp/hisn \
    && mv /tmp/hisn /usr/local/bin/hisn

# Language servers for LSP code intelligence (match defaultLSPServer mappings):
#   - pyright-langserver: Python type checker + LSP server (npm package)
#   - typescript-language-server: TypeScript/JavaScript LSP wrapper (npm package)
# Both require TypeScript for semantic analysis.
RUN npm install -g pyright typescript-language-server typescript

# Entrypoint script: starts kvr-server in the background, then runs the main
# command. Traps SIGTERM to gracefully stop kvr (shutdown snapshot) before
# stopping the main process.
#
# Root rationale: the sandbox runs as root by design. The sandbox must:
#   - Create /etc/passwd entries for workspace users (ensurePasswdEntry)
#   - Manage Docker containers (docker exec, docker cp)
#   - Write to /usr/local/bin and /usr/local/share
#   - Kill processes by PGID (KillPgid)
# A non-root user would require granting specific Linux capabilities
# (CAP_SYS_ADMIN, CAP_KILL, CAP_SETUID) that are effectively equivalent to
# root for this use case. The sandbox is isolated via Docker's own security
# mechanisms (--tmpfs=/etc, read-only mounts, dropped capabilities on child
# containers) — the root user inside the sandbox cannot escalate to the host.
# See SECURITY.md for the full threat model.
#
# Signal handling: entrypoint.sh uses a trap-based approach instead of exec
# because it must run kvr-server in the background AND clean it up on exit.
# The trap catches SIGTERM, signals kvr for graceful shutdown, waits, then
# stops the main process. This is a standard pattern for multi-process
# containers without an init system. If signal forwarding issues arise,
# consider adding tini as PID 1.
COPY docker/entrypoint.sh /usr/local/bin/wakil-entrypoint.sh
RUN chmod +x /usr/local/bin/wakil-entrypoint.sh
