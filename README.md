<!-- generated-by: gsd-doc-writer -->
# Lethe

Self-hosted Git gateway that anonymizes code on clone and deanonymizes on push.

Like git-crypt in reverse, built for the LLM era.

Anonymization is driven by a **frozen mapping table** that you curate: Lethe
analyzes a repository and suggests infrastructure identifiers, an admin reviews
them in the console and freezes the approved real↔fake pairs. Only frozen
values are ever substituted — **nothing is anonymized until you freeze it**.
The mapping table lives on the gateway server and never touches the machine
that talks to the LLM.

## How it works

1. **Deploy** the gateway — Docker, Helm, or the one-command `make demo` stack
   (see below).
2. **Add a repository** pointing at its real upstream (admin console in
   multi-tenant mode, `repos.yaml` in single-tenant mode).
3. **Analyze, review, freeze** — Lethe scans the upstream and suggests
   identifiers (FQDNs, private IPs, Kubernetes namespaces, hostnames, custom
   terms); an admin reviews the suggestions and freezes the approved real↔fake
   pairs. Until a mapping is frozen, clones pass through unchanged.
4. **Developers clone through the gateway** — every frozen value arrives as a
   plausible, deterministic fake (`app.prod.company.internal` →
   `atlas.north.horizon.local`).
5. **Push back** — the gateway restores the real values and forwards the push
   upstream. In multi-tenant mode, pushes are held for admin approval until the
   repository has earned push trust.

## Documentation

Full documentation lives under `docs/` (a VitePress site): user guide,
operator installation and configuration, admin console walkthrough, and
developer workflow. Serve it locally with:

```sh
cd docs && npm install && npm run dev
```

Start with [What is Lethe?](docs/guide/introduction.md) and
[Core concepts](docs/guide/concepts.md).

## License

Apache 2.0

## Deployment

There are no published container images or binary releases yet — Lethe is
installed from source: `git clone` + `go build`, the bundled `Dockerfile`, or
the in-repo Helm chart.

Lethe ships as a single container image holding two binaries: `lethe-gateway`
(the long-lived server) and `lethe-admin` (the operator bootstrap CLI). The
image is **alpine + git** — Lethe shells out to the system `git` binary and
resolves `git-http-backend` at startup, so a distroless/static base will not
work.

### Docker

```sh
# Build (context = repo root)
docker build -t lethe:dev .

# Run single-tenant with the bolt mapping store (no Postgres needed)
docker run --rm -p 8080:8080 \
  -e LETHE_SECRET="$(openssl rand -hex 32)" \
  -e LETHE_MAPPING_BACKEND=bolt \
  -v lethe-cache:/var/lib/lethe \
  -v "$PWD/.lethe-config:/etc/lethe:ro" \
  lethe:dev
```

In single-tenant mode the routing table is `repos.yaml` inside the mounted
config directory: each entry maps an inbound gateway path to the real upstream
URL. Unknown paths fail closed (404).

```yaml
# .lethe-config/repos.yaml
repos:
  - path: payments/api
    upstream: https://git.example.com/payments/api.git
```

The gateway then serves each declared path at
`http://<gateway>:8080/<path>`.

The image runs as non-root (uid 65532); the cache volume must be writable by
that uid. The resulting image is ~68MB (alpine base + git + git-daemon, which
provides `git-http-backend` + the two Go binaries).

### Helm

A complete chart lives under `deployments/helm/lethe`.

```sh
# Single-tenant (bolt or external postgres)
helm install lethe deployments/helm/lethe \
  --set secret.letheSecret="$(openssl rand -hex 32)" \
  --set lethe.mappingBackend=bolt

# Multi-tenant (requires postgres — point at managed/CNPG)
helm install lethe deployments/helm/lethe \
  --set secret.letheSecret="$(openssl rand -hex 32)" \
  --set secret.pgPassword="$PGPASSWORD" \
  --set multiTenant.enabled=true \
  --set postgres.host=my-pg.example.internal \
  --set postgres.database=lethe_mapping --set postgres.user=lethe
```

The chart does **not** deploy Postgres — supply connection values
(`postgres.host/port/database/user` + the password via `secret.pgPassword` or
`secret.existingSecret`) for an external/managed instance. `multiTenant.enabled`
toggles `LETHE_MULTI_TENANT`, the management-API Service/port (8081), and the
optional declarative `tenants.yaml` reconcile.

### Environment variables

| Env var | Helm value | Default | Notes |
|---------|-----------|---------|-------|
| `LETHE_SECRET` | `secret.letheSecret` / `secret.existingSecret` | — | **Required.** HMAC pepper; from a Secret. |
| `LETHE_CACHE_DIR` | `lethe.cacheDir` | `/var/lib/lethe` | Anonymized bare-repo cache; needs a writable volume/PVC. |
| `LETHE_CONFIG_DIR` | `lethe.configDir` | `/etc/lethe` | `global.yaml`/`repos.yaml`/`tenants.yaml` (ConfigMap). |
| `LETHE_LISTEN_ADDR` | `service.port` (`:PORT`) | `:8080` | Git smart-HTTP listener. |
| `LETHE_TLS_CERT` / `LETHE_TLS_KEY` | `lethe.tls.*` | unset | Both-or-neither; in-pod TLS (else terminate at Ingress). |
| `LETHE_TTL_SECONDS` | `lethe.ttlSeconds` | `30` | Cache freshness TTL. |
| `LETHE_LOCK_REAP_MINUTES` | `lethe.lockReapMinutes` | `5` | Stale `pipeline.lock` reap age. |
| `LETHE_PUSH_LOCK_REAP_MINUTES` | `lethe.pushLockReapMinutes` | `5` | Stale `push.lock` reap age. |
| `LETHE_REMOTE_USER_HEADER` | `lethe.remoteUserHeader` | `X-Forwarded-User` | Proxy-injected identity header. |
| `LETHE_MAPPING_BACKEND` | `lethe.mappingBackend` | `postgres` | `postgres` or `bolt`. MT requires `postgres`. |
| `PGHOST` | `postgres.host` | — | libpq (postgres backend). |
| `PGPORT` | `postgres.port` | `5432` | libpq. |
| `PGDATABASE` | `postgres.database` | — | libpq. |
| `PGUSER` | `postgres.user` | — | libpq. |
| `PGPASSWORD` | `secret.pgPassword` / `secret.existingSecret` | — | libpq; from a Secret. |
| `PGSSLMODE` | `postgres.sslMode` | `require` | Use `verify-full` in production. |
| `LETHE_MULTI_TENANT` | `multiTenant.enabled` | unset | Truthy enables the management plane (**requires postgres**). |
| `LETHE_API_ADDR` | `apiService.port` (`:PORT`) | `:8081` | Management REST API listener (separate port). |
| `LETHE_ALLOW_SELF_PROVISION` | via `extraEnv` | unset (off) | Truthy lets a tenant-admin create/delete tenants via the API. Off by default: tenant lifecycle is managed out-of-band (lethe-admin CLI / GitOps reconcile). |
| `LETHE_TENANTS_FILE` | `multiTenant.tenantsFile.enabled` + `configMap.tenantsYaml` | unset | Declarative `tenants.yaml` reconciled at boot. |
| `LETHE_TENANTS_PRUNE` | `multiTenant.tenantsFile.prune` | unset | `1` prunes declared-tenant repos absent from the doc. |

### Multi-tenant bootstrap recipe

`lethe-admin` connects directly to Postgres (PG* env) and runs migrations, so
it can create the first tenant before any API credential exists.

```sh
# 1. Start Postgres (compose for local) and bootstrap a tenant + user + repo + grant + token
docker compose up -d --wait postgres
docker run --rm --network host --entrypoint lethe-admin \
  -e PGHOST=localhost -e PGUSER=lethe -e PGPASSWORD=lethe -e PGDATABASE=lethe_mapping -e PGSSLMODE=disable \
  lethe:dev tenant create --slug acme --name "Acme Corp"
#    ...then: user create / repo create / grant create / token create (PAT printed ONCE)

# 2. Run the gateway in multi-tenant mode (postgres backend + LETHE_MULTI_TENANT=1)
docker run --rm --network host \
  -e LETHE_SECRET="$(openssl rand -hex 32)" -e LETHE_MULTI_TENANT=1 \
  -e PGHOST=localhost -e PGUSER=lethe -e PGPASSWORD=lethe -e PGDATABASE=lethe_mapping -e PGSSLMODE=disable \
  lethe:dev

# 3. Clone through the gateway — username = tenant slug, password = the PAT
git clone http://acme:<PAT>@localhost:8080/acme/<repo-path>
```

## Local demo (Docker Compose)

Boot the **full product** — Postgres + the multi-tenant gateway + the embedded
admin console — and auto-seed a demo tenant, in one command:

```
make demo
```

This builds the image, starts Postgres and the gateway, waits for the gateway to
become healthy, then seeds a `demo` tenant and prints a **DEMO READY** block with
working credentials. It is zero-config (no `.env` needed).

- **Console:** http://localhost:8081 — login `admin@demo.local` / `demo-password-123`
- **Clone token:** the seed prints a fresh clone/push token each run, e.g.

  ```
  git clone http://<TOKEN>@localhost:8080/demo/demoapp
  ```

  Tokens are never retrievable after creation; the seed also writes the block to
  `/var/lib/lethe/demo-credentials.txt` inside the `lethe_cache` volume.

**Use your own upstream** by setting `LETHE_DEMO_UPSTREAM` before `make demo`:

```
LETHE_DEMO_UPSTREAM=https://github.com/you/your-repo.git make demo
```

**Manage the stack:**

- `make demo-down` — stop the containers, keep the data (Postgres + cache volumes)
- `make demo-clean` — full greenfield reset (wipes Postgres + cache volumes)
- `make demo-logs` — tail the gateway logs

> **Migration note:** the DB migration runner moved to golang-migrate (the
> `schema_migrations` table was reshaped), so a Postgres volume created by an
> OLDER build is incompatible. If the gateway fails to start with a migration /
> dirty error on a reused volume, run `make demo-clean` for a fresh start.

## Development

### Local Postgres for development

Lethe uses Postgres for the mapping store by default.
Bring up a local Postgres in one command:

```
docker compose up -d --wait postgres
cp .env.example .env
go test ./...
```

`compose.yaml` runs `postgres:16-alpine` on `localhost:5432` with
`user=lethe / password=lethe / database=lethe_mapping`. `.env.example`
points at these defaults — copy it to `.env` (which is gitignored) and you
are ready.

### The LETHE_MAPPING_BACKEND=bolt escape hatch

If you do not want to run Postgres for a quick experiment, set:

```
export LETHE_MAPPING_BACKEND=bolt
```

and the gateway will use the bbolt-backed mapping store at
`${LETHE_CACHE_DIR}/mapping.db` instead. Unset means **postgres** —
the gateway will fail fast at startup if `PGHOST` and `PGDATABASE`
are not set. This is deliberate: production deployments target managed
Postgres, and silent fallback to bbolt would mask the misconfiguration.

### Resetting Postgres state

Mappings persist across `docker compose down` via the `lethe_pgdata`
named volume. To start clean:

```
docker compose down
docker volume rm lethe_lethe_pgdata
```

### Running the Postgres integration tests

The V-1..V-6 integration tests (`internal/mapping/postgres_test.go`)
gate behind `LETHE_TEST_POSTGRES_DSN`. With the compose stack up and
`.env` sourced, the DSN is already exported — `go test -race -count=1
./...` runs the full suite. Without a DSN, the Postgres tests skip
cleanly while the rest of the suite (bbolt + engine + pipeline) still
runs.
