<!-- generated-by: gsd-doc-writer -->
# Architecture

## Components

Lethe ships as a single static Go binary with the admin console embedded. Internally it is organized into focused packages:

| Component | Path | Role |
|-----------|------|------|
| **Gateway** | `cmd/lethe-gateway` | The long-lived server: Git smart-HTTP proxy, embedded admin console, management REST API, push hooks. The production binary. |
| **Admin CLI** | `cmd/lethe-admin` | Operator bootstrap CLI (first tenant, user, token). Talks directly to Postgres. |
| **Engine** | `internal/engine` | Applies the frozen mapping table: forward sweep (real→fake) on clone, reverse sweep (fake→real) on push. Longest-match-first, binary gate, deterministic fake generation. |
| **Inspect** | `internal/inspect` | The analysis that produces suggestions, and the freeze bridge that writes approved pairs into the mapping store. |
| **Mapping store** | `internal/mapping` | The persistent frozen table. Postgres in multi-tenant mode, bbolt file in single-tenant mode. |
| **Push verification** | `internal/pushverify` | Push-trust signals and the held-push store behind the hold→approve workflow. |
| **Console** | `web/console` | Vue 3 + Vite SPA, embedded into the gateway binary at build time via Go's `embed.FS`. No separate frontend server. |

## Data flow

```
 Developer machine                  Lethe gateway host                Real upstream
 (talks to the LLM)                                                    (Git server)

┌────────────────┐  git clone/push ┌──────────────────────────┐  fetch  ┌─────────────┐
│  git + editor  │────────────────▶│ :8080  git smart HTTP    │────────▶│  real repo  │
│  + AI tooling  │◀────────────────│   fast-export → engine   │◀────────│ (real       │
└────────────────┘   fake values   │   → fast-import → cache  │  push   │  values)    │
                                   │                          │  (real) └─────────────┘
┌────────────────┐    browser      │ :8081  console + API     │
│     admin      │────────────────▶│                          │
└────────────────┘                 │ ┌──────────────────────┐ │
                                   │ │    mapping store     │ │
                                   │ │  (Postgres / bbolt)  │ │
                                   │ │ NEVER leaves the host│ │
                                   │ └──────────────────────┘ │
                                   └──────────────────────────┘
```

The developer's machine only ever holds fake values. The upstream only ever stores real values. The mapping that connects the two stays on the gateway host.

## The caching rewrite model

::: warning Not a streaming proxy
Lethe is a **caching rewrite proxy**, not a streaming one. This is a consequence of how Git works: object IDs are derived from content, so rewriting a single byte in a blob changes its hash and every tree and commit above it. Content cannot be rewritten incrementally inside a packfile stream.
:::

Instead, the gateway maintains server-side repositories and rewrites whole histories:

1. It mirrors the real upstream into its cache directory (`LETHE_CACHE_DIR`).
2. It rebuilds an **anonymized twin** of the repository: `git fast-export` streams the real history, the engine applies the frozen table to every text blob, and `git fast-import` writes the anonymized history.
3. The anonymized repository is served to clients via the standard `git-http-backend` CGI.

Because every blob, tree, and commit is rewritten, the anonymized repository is a **parallel history** — its object IDs differ from the upstream's. The gateway keeps the correspondence server-side so pushes can be replayed onto the real history.

Lethe shells out to the system `git` binary for all of this (it resolves `git-http-backend` via `git --exec-path` at startup and refuses to start without it). This avoids the memory blow-ups of in-process packfile parsing on large repositories; the container image bundles `git`.

A freshness TTL (`LETHE_TTL_SECONDS`) controls how long a cached anonymized repository is served before the gateway re-fetches from upstream. Freezing new mapping pairs invalidates the cache immediately, so the next clone reflects the updated table.

## Request flow: clone

```
Developer                    Lethe Gateway                  Upstream Git
    |                             |                              |
    |-- git clone (HTTP + PAT) -->|                              |
    |                             |-- fetch (if stale) --------->|
    |                             |<-- real history -------------|
    |                             |                              |
    |                             | fast-export real history     |
    |                             | engine: apply frozen table   |
    |                             |   (real → fake)              |
    |                             | fast-import anonymized twin  |
    |                             |                              |
    |<-- anonymized repository ---|                              |
```

1. The developer's `git clone` reaches the gateway over smart HTTP, authenticated with a PAT.
2. The gateway fetches from the real upstream if its mirror is stale.
3. The engine applies the frozen mapping table to every text blob — a pure table lookup, longest-match-first. **No detection, no new mappings**: values absent from the table pass through unchanged.
4. The developer receives a fully valid Git repository containing the anonymized history.

## Request flow: push

```
Developer                    Lethe Gateway                  Upstream Git
    |                             |                              |
    |-- git push (fake values) -->|                              |
    |                             | receive into shadow repo     |
    |                             | engine: reverse the table    |
    |                             |   (fake → real)              |
    |                             | replay onto real history     |
    |                             |                              |
    |                             |-- push trust HIGH? ----------|
    |                             |   yes: forward upstream ---->|
    |                             |<------------------------- ok |
    |<-- ok ----------------------|                              |
    |                             |                              |
    |                             |   no: HOLD (pending push)    |
    |<-- push held for review ----|        upstream untouched    |
    |                             |                              |
    |          admin approves in console → forward upstream ---->|
```

1. The developer pushes commits containing (possibly edited) fake values. The push lands in a server-side shadow repository; a pre-receive hook hands it to the gateway.
2. The engine reverses the frozen table (fake → real) over the new commits and replays them onto the real history. Because the table is bijective and deterministic, the round-trip is lossless.
3. The push-trust gate decides (multi-tenant deployments): repositories at **HIGH** trust forward transparently; repositories at **LOW** trust have the push **held** — the developer's `git push` reports the hold, the upstream is untouched, and the push waits for an admin to approve or reject it in the console. See [Push review](/guide/concepts#push-review) for the trust rules.

## Where the mapping lives

```
┌──────────────────────────────────────────────────────┐
│                  Lethe gateway host                   │
│                                                       │
│  ┌──────────────┐      ┌───────────────────────────┐  │
│  │  Git proxy   │─────▶│      mapping store        │  │
│  │   (:8080)    │      │ (Postgres / bbolt file)   │  │
│  └──────────────┘      └───────────────────────────┘  │
│  ┌──────────────┐                                     │
│  │ Console+API  │      The mapping NEVER crosses      │
│  │   (:8081)    │      this boundary.                 │
│  └──────────────┘                                     │
└──────────────────────────────────────────────────────┘
          │                              │
     Developer                      Upstream Git
   (sees fakes only)            (stores real values)
```

The mapping table is:

- stored exclusively on the gateway host (Postgres or a local bbolt file),
- never included in any response served to a developer's machine,
- never transmitted to the upstream,
- readable only by the gateway process and, through the management API, by authenticated admin sessions — with real values masked by default and reveals audited.

## Network layout

| Listener | Env var (default) | Traffic | Auth |
|----------|-------------------|---------|------|
| Git smart HTTP + `/readyz` | `LETHE_LISTEN_ADDR` (`:8080`) | `git clone`, `git push`, health probes | PAT only |
| Console + management REST API | `LETHE_API_ADDR` (`:8081`) | Browser SPA, `/api/v1/*` | Session or PAT |
| Metrics (optional) | `LETHE_METRICS_ADDR` (off by default) | Prometheus scrape | — |

::: tip Separate the two planes
In production, expose `:8080` to developers and keep `:8081` on an internal/management network. Developers never need access to the management plane, and a console session is structurally never accepted on git endpoints.
:::

See [Configuration](/operators/configuration) for the full environment variable reference (TLS, logging, cache paths, and more).

## Deployment shape

Lethe is designed for container deployment but has no published artifacts yet — **everything is built from the repository**:

- **Docker** — `docker build -t lethe:dev .` produces a multi-stage image: the SPA is built with Node, the Go binaries are compiled with `CGO_ENABLED=0`, and the runtime stage is Alpine with `git` (and `git-daemon`, which provides `git-http-backend`). The image runs as a non-root user (uid 65532) under `tini`, ships both `lethe-gateway` and `lethe-admin`, and uses a volume at `/var/lib/lethe` for the cache.
- **Docker Compose demo** — `make demo` boots the full multi-tenant stack (Postgres 16, gateway, embedded console) and seeds a demo tenant. Sign in at `http://localhost:8081` with `admin@demo.local` / `demo-password-123`; git traffic goes through `http://localhost:8080`.
- **Helm** — a chart is bundled in the repository at `deployments/helm/lethe` for Kubernetes deployments.
- **From source** — `go build ./cmd/lethe-gateway` works anywhere Go 1.25.3+ and a system `git` are available.

```
                ┌──────────────────────────────────┐
                │       Kubernetes / Docker        │
                │                                  │
  developers ──▶│  lethe-gateway  :8080            │──▶  upstream Git
  admins ──────▶│  lethe-gateway  :8081            │
                │                                  │
                │  postgres (mappings, sessions,   │
                │            tenants, held pushes) │
                └──────────────────────────────────┘
```

- A single `lethe-gateway` container handles both listeners.
- Postgres backs the mapping store, sessions, tenancy, and held pushes in multi-tenant mode. Single-tenant mode can run without Postgres: a `repos.yaml` file routes paths to upstream URLs and a local bbolt file stores the mappings — but bbolt must be selected explicitly with `LETHE_MAPPING_BACKEND=bolt` (the default backend is `postgres` in both modes).
- No sidecars, no service mesh, no additional runtime processes.

For installation steps, see [Installation](/operators/installation). For first-admin bootstrap, see [Bootstrap](/operators/bootstrap).
