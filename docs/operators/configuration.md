<!-- generated-by: gsd-doc-writer -->
# Configuration

The gateway is configured through **environment variables** plus a small set of YAML files in `LETHE_CONFIG_DIR`. All environment variables are read once at startup — changing them requires a restart.

## Environment variables

### Core (both modes)

| Variable | Default | Effect |
|---|---|---|
| `LETHE_SECRET` | — | **Required, non-empty.** The master secret. Used as the HMAC seed for deterministic fake-value generation, to derive per-tenant engine secrets (HKDF), and to derive the key that encrypts upstream Git credentials stored in Postgres. Never logged. Generate with `openssl rand -hex 32`. Treat it as immutable: changing it makes stored upstream credentials undecryptable and changes future generated fakes (already-frozen pairs persist in the mapping table and keep round-tripping). |
| `LETHE_LISTEN_ADDR` | `:8080` | Git smart-HTTP listener (clone/push) plus the `/healthz` and `/readyz` probes. Validated at startup — an unparseable address aborts boot. |
| `LETHE_CACHE_DIR` | `/var/lib/lethe` | Writable directory (created `0700`) for the upstream mirrors and anonymized twin repositories. Also hosts the bolt mapping file when `LETHE_MAPPING_BACKEND=bolt`. |
| `LETHE_CONFIG_DIR` | `/etc/lethe` | Directory holding `repos.yaml` (required), `global.yaml`, per-repo overlays, and optionally `tenants.yaml`. See [the config directory](#the-config-directory-lethe-config-dir). |
| `LETHE_MAPPING_BACKEND` | `postgres` | Mapping store backend: `postgres` (the default — an **unset** value selects postgres) or `bolt` (a single file at `$LETHE_CACHE_DIR/mapping.db`). Any other value aborts startup. `bolt` is single-tenant only. |
| `LETHE_TTL_SECONDS` | `30` | Cache freshness TTL: how long a cached anonymized repository is served before the gateway re-fetches from upstream. Freezing new mapping pairs invalidates the cache immediately regardless of TTL. |
| `LETHE_LOCK_REAP_MINUTES` | `5` | Age at which stale `pipeline.lock` files are reaped. An unparseable value falls back to the default, but `0`/negative values are applied verbatim — and reap every lock at boot. |
| `LETHE_PUSH_LOCK_REAP_MINUTES` | `5` | Age at which stale `push.lock` files are reaped. Stricter parsing than its twin: unparseable **and** non-positive values fall back to the default. |
| `LETHE_REMOTE_USER_HEADER` | `X-Forwarded-User` | Header carrying the reverse-proxy-authenticated client identity on pushes. Set to `off` (or `none`, `disabled`, `-`) to disable the requirement for direct-exposure topologies. See [Push identity](#push-identity-lethe-remote-user-header). |
| `LETHE_TLS_CERT` / `LETHE_TLS_KEY` | unset | Paths to a TLS certificate and key for in-process TLS. Both-or-neither — setting only one aborts startup, and both files must exist. Unset → plaintext HTTP (TLS at the ingress/proxy). |
| `LETHE_METRICS_ADDR` | unset | When set (e.g. `:9090`), binds a **separate** ops listener exposing Prometheus metrics at `/metrics`. Unset → metrics fully disabled, no listener bound. |
| `LETHE_LOG_FORMAT` | `json` | Structured log format on stderr: `json` (default) or `text`. |

### Multi-tenant management plane

| Variable | Default | Effect |
|---|---|---|
| `LETHE_MULTI_TENANT` | off | Truthy values (`1`, `true`, `yes`, `on` — case-insensitive) enable the Postgres management plane, the REST API, and the embedded console. **Requires `LETHE_MAPPING_BACKEND=postgres`** — the gateway refuses to start otherwise. |
| `LETHE_API_ADDR` | `:8081` | Listener for the management REST API (`/api/v1/*`) and the embedded console SPA. Only bound in multi-tenant mode. |
| `LETHE_PUBLIC_URL` | unset | Public base URL the console embeds in clone commands (clone button, account page) and reports on the settings page. **Must point at the git listener** (e.g. `https://git.example.com`, routed to `:8080`) — not at the console listener. |
| `LETHE_AUTH_PROVIDER` | `local-password` | Console identity provider. Empty selects `local-password` (argon2id-hashed passwords managed via `lethe-admin` / the console). Recognized-but-unbuilt enterprise names (`oidc`, `ldap`) **fail startup** with an explicit error rather than silently falling back. |
| `LETHE_DEV_INSECURE_COOKIES` | off (Secure ON) | **Dev-only.** Truthy values drop the `Secure` attribute from the session and CSRF cookies so the console works over plain `http://localhost`. Never set in production. |
| `LETHE_TRUST_PROXY_HEADERS` | off | Truthy values make the console login record the session's `client_ip` from `X-Forwarded-For`. Enable **only** behind a trusted proxy that rewrites that header; default records the non-spoofable immediate peer address. |
| `LETHE_PUSH_TRUST_THRESHOLD` | `3` | Number of clean, approved pushes a repository needs (among other signals) before push trust reaches HIGH and pushes forward without a hold. Unset/invalid values fall back to the default. See [Push review](/guide/concepts#push-review). |
| `LETHE_AUDIT_RETENTION_DAYS` | `90` | Retention window for the queryable audit store; older events are purged. Invalid or non-positive values are clamped to the default (retention is never silently disabled). |
| `LETHE_ALLOW_SELF_PROVISION` | off | Truthy values enable the tenant lifecycle endpoints (`POST`/`DELETE /api/v1/tenants`) for tenant admins. Default off (fail-closed): tenants are created via `lethe-admin` or the `tenants.yaml` reconciler. |
| `LETHE_TENANTS_FILE` | unset | Path to a declarative `tenants.yaml` reconciled into the database at boot (GitOps workflow). See [tenants.yaml](#tenants-yaml-multi-tenant-gitops). |
| `LETHE_TENANTS_PRUNE` | off | Set to `1` to delete declared tenants' repos that are absent from `LETHE_TENANTS_FILE` during reconciliation. Off by default. |

### Postgres connection (libpq variables)

Standard libpq environment variables, consumed by the `pgx` driver. Used by the postgres mapping backend, the management plane, and `lethe-admin`.

| Variable | Required | Notes |
|---|---|---|
| `PGHOST` | **Yes** (postgres backend) | Checked at startup — missing aborts boot with an explicit error. |
| `PGDATABASE` | **Yes** (postgres backend) | Same startup check. |
| `PGPORT` | No | libpq default `5432`. |
| `PGUSER` / `PGPASSWORD` | Recommended | libpq defaults apply when unset. |
| `PGSSLMODE` | Recommended | `disable` only for local development. Production: `require` or `verify-full`. |

### Internal / test-only

| Variable | Notes |
|---|---|
| `LETHE_PUSH_SOCKET`, `LETHE_PUSH_REQ_ID` | Set **by the gateway** for its own pre-receive hook subprocess. Never set these yourself. |
| `LETHE_HOOK_EXEC_PATH` | Test-harness override for the binary the pre-receive hook execs. Not for production use. |
| `LETHE_DEMO_UPSTREAM` | Demo seed only (`make demo`): overrides the upstream URL of the seeded demo repository. |

## Mapping store backends

| | `postgres` (default) | `bolt` |
|---|---|---|
| Storage | Postgres tables (single migrator owns the whole schema) | Single file: `$LETHE_CACHE_DIR/mapping.db` |
| Multi-tenant | **Required** | Not supported — startup fails with `LETHE_MULTI_TENANT` |
| Requirements | `PGHOST` + `PGDATABASE` (checked at boot, 5s ping) | A writable `LETHE_CACHE_DIR` |
| Use case | Anything with the console; HA-friendly | Minimal single-tenant deployments |

::: danger The mapping store is the crown jewels
Whatever the backend, the mapping table holds every real↔fake pair. Losing it means previously cloned anonymized repositories **cannot be deanonymized on push**. Back it up — see [Deployment — backups](/operators/deployment#backups). And per the founding principle, it must [never leave the gateway host](/guide/architecture#where-the-mapping-lives).
:::

## The config directory (`LETHE_CONFIG_DIR`)

Layout:

```
/etc/lethe/
├── repos.yaml          # REQUIRED — single-tenant routing table (empty list OK)
├── global.yaml         # optional — org-wide patterns + forced overrides
├── repos/
│   └── <slug>.yaml     # optional per-repo overlays (slug = path with "/" → "-")
└── tenants.yaml        # optional — multi-tenant GitOps registry (LETHE_TENANTS_FILE)
```

### repos.yaml (required)

`repos.yaml` is the **single-tenant routing table**: it maps inbound gateway paths to real upstream URLs. The file must exist and parse at startup in **both** modes — in multi-tenant mode routing lives in Postgres and an empty list satisfies the loader:

```yaml
# Multi-tenant mode: empty list, routing comes from Postgres
repos: []
```

Single-tenant schema — a list of entries with two fields:

```yaml
repos:
  - path: payments/api                                  # inbound URL path on the gateway
    upstream: https://git.internal.example/payments/api.git
  - path: web
    upstream: https://git.internal.example/frontend/web.git
```

| Field | Meaning |
|---|---|
| `path` | The URL path the gateway matches: `git clone http://<gateway>/payments/api`. May contain slashes. `path` and `path.git` are treated as the same inbound route, so declaring both is rejected at startup as ambiguous. |
| `upstream` | The real repository URL. **`https://` only** — any other scheme (`http`, `ssh`, `git`, `file`) aborts startup. |

Routing is **fail-closed**: a request for a path not listed in `repos.yaml` returns 404. Duplicate paths abort startup.

In the Docker image the expected location is `/etc/lethe/repos.yaml` (the compose demo bind-mounts a minimal one read-only; the Helm chart mounts it from a ConfigMap via `configMap.reposYaml`).

### global.yaml (optional)

Org-wide configuration merged at startup; missing file is fine.

```yaml
# global.yaml
patterns:
  extra_fqdn_tlds: [".myco"]            # internal TLD suffixes beyond .internal/.local/.corp/.lan/.priv
  allowlist_additions: ["ci.mycompany.com"]  # values that must never be anonymized
  extra_namespace_suffixes: ["-perf"]   # K8s namespace environment suffixes beyond the built-in set
  custom_terms: ["acme"]                # literal org-specific words to mask (word-boundary, case-insensitive)
overrides:
  payment-service-prod: river-cascade-staging   # forced real → fake pairs
```

- **`overrides`** are written **into the mapping table at startup**, subject to the bijection check — a contradictory pair (same real with a different fake, or a fake already used elsewhere) aborts boot. This is a file-based way to pin specific pairs.
- **`patterns`** tune the engine's pattern configuration (what the analysis treats as internal, what is allowlisted, which literal terms are masked). `custom_terms` additionally trigger an advisory boot-time guardrail: the gateway shallow-clones one configured upstream (30s budget) and refuses terms that would corrupt import paths or selectors, logging each refusal.

### Per-repo overlays (`repos/<slug>.yaml`)

Each entry in `repos.yaml` may have an overlay file with the same shape as `global.yaml` (`patterns` + `overrides`), merged on top of the global file. The slug is the repo path with `/` replaced by `-` (e.g. `payments/api` → `repos/payments-api.yaml`). Missing overlays are not an error.

### tenants.yaml (multi-tenant GitOps)

When `LETHE_TENANTS_FILE` points at a file, the gateway reconciles it into the Postgres registry at boot: missing tenants/repos are created, changed upstreams are updated, and — only with `LETHE_TENANTS_PRUNE=1` — declared tenants' repos absent from the document are deleted. Re-running with the same input is a no-op.

```yaml
tenants:
  - slug: acme            # URL-safe: lowercase alphanumerics + single hyphens
    name: Acme Corp
    repos:
      - path: payments/api
        upstream: https://github.com/acme/payments.git
  - slug: globex
    name: Globex
    repos:
      - path: web
        upstream: https://github.com/globex/web.git
```

The Helm chart wires this via `multiTenant.tenantsFile.enabled` + `configMap.tenantsYaml`.

## Push identity: LETHE_REMOTE_USER_HEADER

Pushes are the operation where mistakes reach the real upstream, so the gateway requires an authenticated client identity on every push — and supports two topologies:

**Behind a trusted reverse proxy (production default).** The proxy authenticates the client, strips any client-supplied copy of the header, and injects the authenticated identity into `X-Forwarded-User` (or the header you name in `LETHE_REMOTE_USER_HEADER`). The gateway enforces **presence** of the header on push routes — a push without it is rejected with:

```
401  remote: lethe: missing client identity header (LETHE_REMOTE_USER_HEADER=X-Forwarded-User)
```

The header value becomes the client identity in the push audit trail. Clone routes are not gated by this header.

**Direct exposure (no proxy).** Set `LETHE_REMOTE_USER_HEADER=off` (also accepted: `none`, `disabled`, `-`). The header requirement is disabled and the push audit identity is derived from the **authenticated PAT principal** instead. This is what the `make demo` stack does.

::: warning Choose deliberately
- If the gateway is directly exposed and the variable is left at its default, **every direct push fails with 401** — even with a valid PAT — because no proxy injects the header.
- If you disable the header while a proxy *is* in front, you lose the proxy-asserted identity in the audit trail (multi-tenant pushes still require a valid PAT; single-tenant pushes lose their only identity gate).
- In single-tenant mode the gateway performs **no client authentication of its own** on the git plane — authentication belongs to the fronting proxy. Do not expose a single-tenant gateway directly with the header check disabled.
:::

## Session and cookie security model

The multi-tenant console uses two credential planes (see [the concepts page](/guide/concepts#git-plane-vs-management-plane)):

- **`lethe_session` cookie** — opaque session ID; `httpOnly`, `Secure`, `SameSite=Strict`. Authenticates human console users. Never honored on git endpoints.
- **`lethe_csrf` cookie + `X-CSRF-Token` header** — double-submit CSRF protection: the SPA reads the JS-readable CSRF cookie and echoes it in the header on every unsafe method (POST/PUT/PATCH/DELETE). PAT-authenticated API requests are CSRF-exempt.
- **Personal Access Tokens (PATs)** — the only credential for `git clone`/`git push` (HTTP Basic, token as password). Also accepted on the management API for automation.

Because `Secure` is on by default, HTTPS must reach the browser — terminate TLS at your ingress/proxy (or use `LETHE_TLS_CERT`/`LETHE_TLS_KEY`). `LETHE_DEV_INSECURE_COOKIES=1` exists solely for plain-HTTP localhost development.

## Logs and metrics

- Logs are structured (`log/slog`) on stderr — JSON by default, `LETHE_LOG_FORMAT=text` for human-readable local output. Secrets, raw tokens, and upstream URLs never appear in logs (upstreams are logged as short hashes).
- `LETHE_METRICS_ADDR` binds a dedicated Prometheus listener (`/metrics`) separate from both the git and management listeners. Metric labels never carry secret material.
- `/healthz` (static liveness) and `/readyz` (store ping; 503 when degraded) live on the git listener and need no credential, even in multi-tenant mode.

The console settings page reports the gateway's effective configuration (mode, TLS posture, public URL) as captured at boot:

![Console settings page](/screenshots/settings.png)
