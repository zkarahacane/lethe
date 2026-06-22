<!-- generated-by: gsd-doc-writer -->
# Installation

Lethe ships as two Go binaries built from this repository:

- **`lethe-gateway`** — the long-lived server: Git smart-HTTP proxy, management REST API, and the embedded admin console SPA.
- **`lethe-admin`** — a short-lived operator CLI that talks directly to Postgres, used to bootstrap the first tenant, user, and token.

::: warning Build from source — there are no published artifacts
Lethe currently has **no published container images and no binary releases**. Every installation path below builds from the repository: `go build`, `docker build` with the bundled `Dockerfile`, the in-repo Helm chart at `deployments/helm/lethe`, or the one-command `make demo` stack.
:::

## Prerequisites

| Requirement | Notes |
|---|---|
| **Go 1.25+** | Required to build the binaries (`go.mod` declares `go 1.25.3`). Not needed at runtime, and not needed for the Docker path — the image builds itself. |
| **`git` >= 2.35.0 on PATH** | Required at **runtime**: the gateway shells out to `git` and resolves `git-http-backend` via `git --exec-path` at startup, and refuses to start without it. The Docker image bundles `git` + `git-daemon`. |
| **Postgres** | Required for the mapping store with the default `postgres` backend and for the multi-tenant management plane. The demo stack runs `postgres:16-alpine`. |
| **Docker 24+ / Compose** | For `make demo` and for building the container image. |
| **Node 22** | Only if you build the admin console SPA outside Docker (the Docker build runs it for you). |

## Fastest path — `make demo`

`make demo` builds the image, starts Postgres + the gateway (with the embedded console), waits for `/readyz`, then runs an idempotent seed that creates a demo tenant and prints working credentials.

```bash
git clone <your-clone-url-for-this-repository>
cd lethe
make demo
```

After the build and health wait, the seed prints:

```
===== LETHE DEMO READY =====
Console: http://localhost:8081  (login: admin@demo.local / demo-password-123)
Token:   lethe_<raw-token>
Clone:   git clone http://lethe_<raw-token>@localhost:8080/demo/demoapp
Creds file: /var/lib/lethe/demo-credentials.txt (inside the lethe_cache volume)
============================
```

- Git traffic goes through `http://localhost:8080`; the console is at `http://localhost:8081`.
- The demo repo's upstream defaults to a public sample repository; override it with `LETHE_DEMO_UPSTREAM=<https-url>` in a `.env` file before running `make demo`.
- Re-running the seed is safe: existing entities are reused and a fresh token is minted each run (raw tokens are never retrievable).

::: tip Nothing is anonymized yet
A freshly added repository has an **empty mapping table** — clones pass through in clear until an admin runs the analyze → review → **freeze** workflow. See [Core concepts](/guide/concepts#nothing-is-anonymized-until-you-freeze-it).
:::

Lifecycle helpers:

```bash
make demo-down    # stop containers, KEEP volumes (Postgres + cache)
make demo-clean   # full reset — wipe Postgres + cache volumes
make demo-logs    # tail the gateway logs
```

## Build from source

Useful when iterating on the gateway without rebuilding Docker images.

### 1. Build the binaries

```bash
go build -o lethe-gateway ./cmd/lethe-gateway
go build -o lethe-admin   ./cmd/lethe-admin
```

For a static, CGO-free build matching the Docker image:

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o lethe-gateway ./cmd/lethe-gateway
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o lethe-admin   ./cmd/lethe-admin
```

::: info Console SPA when building outside Docker
The admin console is embedded into the gateway binary via `go:embed` from `web/console/dist/`. To get a working console in a from-source build, build the SPA first (`cd web/console && npm ci && npm run build`), then `go build` the gateway. The Docker build does this automatically.
:::

### 2. Start Postgres

```bash
docker compose up -d postgres
```

This exposes `postgres:16-alpine` on `localhost:5432` with user/password/database `lethe`/`lethe`/`lethe_mapping`.

### 3. Prepare the config directory

The config loader requires `repos.yaml` to exist at boot — **even in multi-tenant mode**, where repository routing lives in Postgres. An empty list is valid:

```bash
mkdir -p /tmp/lethe-config /tmp/lethe-cache
printf 'repos: []\n' > /tmp/lethe-config/repos.yaml
```

### 4. Run the gateway

::: warning Local-development flags
`LETHE_DEV_INSECURE_COOKIES=1` drops the `Secure` flag on console cookies so they work over plain `http://localhost` — **never set it in production**. `LETHE_REMOTE_USER_HEADER=off` disables the reverse-proxy identity-header requirement on pushes because there is no proxy in front of you locally — see [Configuration — push identity](/operators/configuration#push-identity-lethe-remote-user-header).
:::

```bash
export LETHE_SECRET=local-dev-secret-change-me
export LETHE_MULTI_TENANT=1
export LETHE_MAPPING_BACKEND=postgres
export LETHE_LISTEN_ADDR=:8080
export LETHE_API_ADDR=:8081
export LETHE_PUBLIC_URL=http://localhost:8080   # base for clone URLs → the GIT listener, not the console
export LETHE_CONFIG_DIR=/tmp/lethe-config
export LETHE_CACHE_DIR=/tmp/lethe-cache
export LETHE_DEV_INSECURE_COOKIES=1
export LETHE_REMOTE_USER_HEADER=off

export PGHOST=localhost
export PGPORT=5432
export PGDATABASE=lethe_mapping
export PGUSER=lethe
export PGPASSWORD=lethe
export PGSSLMODE=disable

./lethe-gateway
```

Database migrations are applied automatically at startup (embedded golang-migrate); there is no separate migrate step.

## Build the Docker image

The bundled multi-stage `Dockerfile` builds everything — Node builds the console SPA, Go builds both binaries, and the runtime stage is Alpine with `git`, `git-daemon`, and `tini`:

```bash
docker build -t lethe:dev .
```

The resulting image runs as non-root (uid 65532), ships both `lethe-gateway` (entrypoint) and `lethe-admin` (`docker run --rm --entrypoint lethe-admin lethe:dev ...`), declares a volume at `/var/lib/lethe`, and exposes ports 8080 (git) and 8081 (management API + console). See [Deployment](/operators/deployment#docker-image) for details.

## Install with Helm (Kubernetes)

The chart lives in-repo at `deployments/helm/lethe`. It is not published to any chart repository — install from the source tree:

```bash
# Build and push the image to a registry your cluster can pull from first:
docker build -t registry.example.com/your-org/lethe:dev .
docker push registry.example.com/your-org/lethe:dev

# Then, from the repo root:
helm upgrade --install lethe deployments/helm/lethe \
  --namespace lethe --create-namespace \
  --set image.repository=registry.example.com/your-org/lethe \
  --set image.tag=dev \
  -f my-values.yaml
```

::: warning Override the image
The chart's default `image.repository` points at a registry where **no image is published**. You must build the image yourself and set `image.repository`/`image.tag` to your own registry.
:::

See [Deployment](/operators/deployment#helm-chart) for production values (Postgres, persistence, ingress, secrets).

## Single-tenant install (no Postgres)

For a minimal single-team deployment without the console, the gateway can run with the file-based bolt mapping store and `repos.yaml` routing:

```bash
export LETHE_SECRET=change-me
export LETHE_MAPPING_BACKEND=bolt        # explicit — the default backend is postgres
export LETHE_CONFIG_DIR=/etc/lethe       # must contain repos.yaml
export LETHE_CACHE_DIR=/var/lib/lethe
./lethe-gateway
```

In this mode there is no admin console, no PAT authentication on the git plane, and no push review — the gateway is designed to sit behind a reverse proxy that authenticates clients and injects an identity header on pushes. See [Configuration](/operators/configuration#repos-yaml-required) for the `repos.yaml` schema and [the mode comparison](/guide/concepts#single-tenant-vs-multi-tenant).

## Verify

```bash
curl -sf http://localhost:8080/readyz && echo OK
```

`/readyz` returns `200` when the mapping store is reachable (it pings the Postgres pool with the postgres backend) and `503` when degraded. `/healthz` on the same port is a static liveness probe. Then open the console at `http://localhost:8081`.

::: info No admin user yet?
Console login requires a user with a local password. Run the [bootstrap procedure](/operators/bootstrap) to create the first tenant and admin.
:::

## Next steps

- [Configuration reference](/operators/configuration) — every environment variable and config file
- [Bootstrap (first admin)](/operators/bootstrap) — create the first tenant, user, token, repo, and grant
- [Deployment](/operators/deployment) — production guidance (TLS, Helm, Postgres, backups)
