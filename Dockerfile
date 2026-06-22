# Lethe — multi-stage build.
#
# Lethe REQUIRES the system `git` binary at runtime: the gateway resolves
# git-http-backend via `git --exec-path` at startup (Gate D), shells out to
# git fast-export/fast-import/clone/push, and installs pre-receive hooks. A
# distroless/static image will NOT work. The final stage is therefore
# alpine + git. The Go binaries themselves are CGO_ENABLED=0 (pure-Go, no
# libc dependency) so they run on alpine/musl without issue.
#
# Build context = repo root:
#   docker build -t lethe:dev .
#
# Two binaries ship in the image:
#   - lethe-gateway : the long-lived server (ENTRYPOINT). Re-invokes itself as
#     `/proc/self/exe push-hook ...` from the installed pre-receive hook, so it
#     must live at a stable, executable path (/usr/local/bin/lethe-gateway).
#   - lethe-admin   : operator bootstrap CLI (create first tenant/user/token).
#     Run with: docker run --rm --entrypoint lethe-admin lethe:dev ...

# ---------------------------------------------------------------------------
# Stage 0 — node-builder (frontend, BUILD-TIME ONLY)
# ---------------------------------------------------------------------------
# Builds the Vue 3 + Vite admin-console SPA into web/console/dist/. This stage
# exists solely so the Go builder below can embed a FRESH dist/ via
# //go:embed all:dist (web/console/embed.go). Node 22 LTS is pinned to match the
# GitLab CI build-frontend image (.gitlab-ci.yml) so the embedded SPA is
# byte-for-byte reproducible between CI and the image. Node NEVER reaches the
# runtime stage — it is a build-time-only dependency.
# Pinned by digest (WR-04) for reproducible builds; the tag is retained so
# Renovate can bump the digest under review. Digest resolved for node:22-alpine.
FROM node:22-alpine@sha256:968df39aedcea65eeb078fb336ed7191baf48f972b4479711397108be0966920 AS node-builder

WORKDIR /src/web/console

# Dependency layer: copy only the manifest + lockfile first so `npm ci` is
# cached independently of source churn. `npm ci` installs the exact, committed
# package-lock.json tree (reproducible, lockfile-pinned — no unpinned install).
COPY web/console/package.json web/console/package-lock.json ./
RUN npm ci

# Frontend source, then the Vite build. The authoritative dist/ is produced
# HERE, inside the image — never copied from the host build context (a stale or
# tampered host dist/ is excluded by .dockerignore). Output: /src/web/console/dist/.
COPY web/console/ ./
RUN npm run build

# ---------------------------------------------------------------------------
# Stage 1 — builder
# ---------------------------------------------------------------------------
# Pinned by digest (WR-04); tag retained for Renovate. Digest for golang:1.25-alpine.
FROM golang:1.25-alpine@sha256:8d22e29d960bc50cd025d93d5b7c7d220b1ee9aa7a239b3c8f55a57e987e8d45 AS builder

# git lets `go build` stamp VCS info; ca-certificates for module fetches.
RUN apk add --no-cache git ca-certificates

WORKDIR /src

# Dependency layer: copy only the module files first so `go mod download` is
# cached independently of source churn.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Source. The host build context EXCLUDES web/console/dist and node_modules
# (see .dockerignore), so this carries Go source + the committed dist/.gitkeep
# placeholder only — never a developer's stale local dist/.
COPY . .

# Overlay the FRESH frontend build from the node-builder stage so the embedded
# dist/ (//go:embed all:dist in web/console/embed.go) is the just-built SPA, not
# the .gitkeep placeholder, at the moment `go build` runs. This must come AFTER
# `COPY . .` and BEFORE `go build` so the embed sees real assets.
COPY --from=node-builder /src/web/console/dist/ ./web/console/dist/

# Static build of both binaries. CGO disabled → no libc dependency → runs on
# alpine/musl. -s -w strips the symbol table and DWARF to shrink the binaries.
ENV CGO_ENABLED=0 GOOS=linux
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/lethe-gateway ./cmd/lethe-gateway && \
    go build -trimpath -ldflags="-s -w" -o /out/lethe-admin   ./cmd/lethe-admin

# ---------------------------------------------------------------------------
# Stage 2 — runtime (alpine + git)
# ---------------------------------------------------------------------------
# Runtime OS layer pinned by digest (WR-04): a floating alpine:3.21 tag is
# re-published as patch releases land, making "what shipped" non-deterministic
# and undermining the supply-chain reproducibility the rest of the build (npm
# lockfile, go.sum) already guarantees. The tag is kept alongside the digest so
# Renovate bumps it under review. Digest resolved for alpine:3.21.
FROM alpine:3.21@sha256:48b0309ca019d89d40f670aa1bc06e426dc0931948452e8491e3d65087abc07d

# git provides the core binaries. NOTE: on alpine, git-http-backend (the CGI
# the gateway resolves via Gate D) ships in the SEPARATE `git-daemon` package,
# NOT in `git` — it lands at $(git --exec-path)/git-http-backend
# (/usr/libexec/git-core/git-http-backend). ca-certificates is needed for
# cloning https upstreams. tini is a minimal init so signals reach the gateway
# cleanly for graceful shutdown and short-lived git children are reaped.
RUN apk add --no-cache git git-daemon ca-certificates tini && \
    # Sanity-check at build time that git-http-backend is present where the
    # gateway's Gate D will look for it. Fails the build early otherwise.
    test -x "$(git --exec-path)/git-http-backend"

# Non-root runtime user. UID/GID 65532 matches the common "nonroot" convention;
# the cache volume must be writable by this uid (see fsGroup in the Helm chart;
# for compose use a matching volume owner or `--user 65532`).
RUN addgroup -g 65532 -S lethe && \
    adduser  -u 65532 -S lethe -G lethe

COPY --from=builder /out/lethe-gateway /usr/local/bin/lethe-gateway
COPY --from=builder /out/lethe-admin   /usr/local/bin/lethe-admin

# Default paths. LETHE_CACHE_DIR must be writable by the runtime uid; create it
# owned by the non-root user. LETHE_CONFIG_DIR is typically a read-only mount
# (ConfigMap) in Kubernetes; create it so a bare `docker run` does not fail.
ENV LETHE_CACHE_DIR=/var/lib/lethe \
    LETHE_CONFIG_DIR=/etc/lethe \
    LETHE_LISTEN_ADDR=:8080 \
    LETHE_API_ADDR=:8081
RUN mkdir -p "$LETHE_CACHE_DIR" "$LETHE_CONFIG_DIR" && \
    chown -R lethe:lethe "$LETHE_CACHE_DIR" "$LETHE_CONFIG_DIR"

USER lethe:lethe

VOLUME ["/var/lib/lethe"]

# 8080 = git smart-HTTP proxy (always). 8081 = management REST API (multi-tenant).
EXPOSE 8080 8081

# tini reaps the short-lived git child processes the gateway spawns and forwards
# SIGTERM for graceful shutdown.
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/lethe-gateway"]
