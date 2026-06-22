<!-- generated-by: gsd-doc-writer -->
# Deployment

Production guidance for running Lethe. The gateway is a single static Go binary (no CGO) whose only runtime dependency beyond Postgres is the system `git` binary (>= 2.35.0, with `git-http-backend` resolvable via `git --exec-path`). No telemetry, no phone-home, no outbound connections except to the upstream Git remotes you configure.

::: warning No published artifacts
There is no public container registry or release feed for Lethe yet. You build the image from the repository (`docker build`) and push it to **your own registry**; the in-repo Helm chart then deploys it. See [Installation](/operators/installation).
:::

## Architecture overview

```
Browser / git client
        │
        ▼ HTTPS (TLS at ingress / reverse proxy)
   ┌────────────┐
   │  Ingress / │   pushes: proxy authenticates the client and
   │  LB/proxy  │   injects LETHE_REMOTE_USER_HEADER
   └─────┬──────┘
         │ HTTP (plaintext inside the cluster)
   ┌─────▼────────────────────────────────┐
   │  lethe-gateway                       │
   │  :8080  — git smart-HTTP proxy       │
   │           + /healthz /readyz         │
   │  :8081  — REST API + console SPA     │
   │  :9090  — /metrics (optional)        │
   └─────┬────────────────────────────────┘
         │ libpq
   ┌─────▼──────┐      ┌──────────────────┐
   │  Postgres  │      │  Cache volume    │
   │  mappings, │      │  upstream mirrors│
   │  tenants,  │      │  + anonymized    │
   │  sessions, │      │  twin repos      │
   │  held      │      └──────────────────┘
   │  pushes,   │
   │  audit     │
   └────────────┘
```

See [Architecture](/guide/architecture) for the data flow and the caching rewrite model.

## Reverse proxy and push identity

Two deployment topologies exist, controlled by `LETHE_REMOTE_USER_HEADER` ([full semantics](/operators/configuration#push-identity-lethe-remote-user-header)):

- **Behind a trusted proxy (recommended):** the proxy authenticates clients, strips any client-supplied `X-Forwarded-User`, and injects the authenticated identity. Leave the variable at its default. Pushes without the header are rejected 401.
- **Direct exposure:** set `LETHE_REMOTE_USER_HEADER=off`; the push audit identity is derived from the authenticated PAT. Without this, every direct push fails 401.

Network split: expose `:8080` (git) to developers; keep `:8081` (console + management API) on an internal or admin network. A console session is structurally never accepted on git endpoints, but limiting exposure of the management plane is still good practice.

## TLS and cookie security

TLS normally terminates at the ingress/load balancer; the gateway serves plaintext HTTP inside the cluster. The console's session and CSRF cookies are `Secure` by default, so HTTPS **must** reach the browser for the console to work.

::: warning Never disable Secure cookies in production
`LETHE_DEV_INSECURE_COOKIES` exists only for plain-HTTP localhost development. It must never appear in a production environment.
:::

In-process TLS is available for mesh/mTLS scenarios: set `LETHE_TLS_CERT`/`LETHE_TLS_KEY` (or `lethe.tls.enabled=true` with an existing `kubernetes.io/tls` Secret in the Helm chart).

## Docker image

Build from the repository root:

```bash
docker build -t registry.example.com/your-org/lethe:<tag> .
docker push registry.example.com/your-org/lethe:<tag>
```

The multi-stage build produces (~68 MB):

- **Stage 0** — Node 22 builds the Vue 3 + Vite console SPA (build-time only; Node never reaches the runtime image).
- **Stage 1** — Go (alpine) builds `lethe-gateway` and `lethe-admin` with `CGO_ENABLED=0`.
- **Stage 2** — `alpine:3.21` + `git` + `git-daemon` (provides `git-http-backend`) + `ca-certificates` + `tini`. The build fails early if `git-http-backend` is missing.

Runtime properties:

- Non-root user `lethe` (uid/gid **65532**); `LETHE_CACHE_DIR` (`/var/lib/lethe`, a declared volume) must be writable by that uid — the Helm chart sets `fsGroup: 65532`, plain `docker run` can use a named volume or `--user 65532`.
- `tini` is PID 1: it reaps the short-lived `git` child processes and forwards SIGTERM for graceful shutdown.
- Entrypoint is `lethe-gateway`; run the bootstrap CLI with `--entrypoint lethe-admin`.
- Exposes 8080 (git) and 8081 (management API + console).

## Helm chart

The chart lives at `deployments/helm/lethe/` in the repository (not published to a chart repository — install from the source tree):

```bash
helm upgrade --install lethe deployments/helm/lethe \
  --namespace lethe --create-namespace \
  -f my-values.yaml
```

### Minimum production values

```yaml
# my-values.yaml
image:
  repository: registry.example.com/your-org/lethe   # REQUIRED — your self-built image
  tag: "<tag>"

lethe:
  mappingBackend: postgres        # the default; multi-tenant requires it

multiTenant:
  enabled: true
  apiAddr: ":8081"

postgres:
  host: "lethe-postgres.lethe.svc.cluster.local"
  database: "lethe_mapping"
  user: "lethe"
  sslMode: "verify-full"          # chart default is "require"; never "disable" in production

secret:
  # Prefer a pre-existing Secret (External Secrets Operator / Vault)
  existingSecret: "lethe-secrets"
  secretKey: "lethe-secret"       # key holding LETHE_SECRET
  pgPasswordKey: "pg-password"    # key holding PGPASSWORD

configMap:
  reposYaml: |
    repos: []                     # required by the config loader even in multi-tenant mode

persistence:
  enabled: true
  storageClass: ""                # your StorageClass
  size: 20Gi                      # chart default is 10Gi — size for your repos

ingress:
  enabled: true
  className: nginx
  hosts:
    - host: git.acme.example
      paths:
        - path: /
          pathType: Prefix
  tls:
    - secretName: lethe-tls
      hosts: [git.acme.example]

extraEnv:
  - name: LETHE_PUBLIC_URL
    value: "https://git.acme.example"   # the GIT host — used in console clone commands
```

### What the chart wires (and what it does not)

The deployment template sets these environment variables from values: `LETHE_LISTEN_ADDR`, `LETHE_CACHE_DIR`, `LETHE_CONFIG_DIR`, `LETHE_MAPPING_BACKEND`, `LETHE_TTL_SECONDS`, `LETHE_LOCK_REAP_MINUTES`, `LETHE_PUSH_LOCK_REAP_MINUTES`, `LETHE_REMOTE_USER_HEADER`, `LETHE_SECRET`, `LETHE_TLS_CERT`/`KEY`, `PG*`, `LETHE_MULTI_TENANT`, `LETHE_API_ADDR`, `LETHE_TENANTS_FILE`, `LETHE_TENANTS_PRUNE`.

Everything else — notably `LETHE_PUBLIC_URL`, `LETHE_METRICS_ADDR`, `LETHE_LOG_FORMAT`, `LETHE_AUDIT_RETENTION_DAYS`, `LETHE_PUSH_TRUST_THRESHOLD`, `LETHE_AUTH_PROVIDER`, `LETHE_ALLOW_SELF_PROVISION`, `LETHE_TRUST_PROXY_HEADERS` — goes through `extraEnv`. See the [configuration reference](/operators/configuration#environment-variables).

Key chart knobs (full reference: `deployments/helm/lethe/values.yaml`):

| Value | Purpose |
|---|---|
| `replicaCount` | Default `1`. The cache PVC is `ReadWriteOnce` and the Deployment strategy is `Recreate` (two pods must not race for the volume). Running `>1` replicas requires a `ReadWriteMany` volume or accepting per-pod caches. |
| `lethe.tls.enabled` | In-pod TLS from an existing TLS Secret. Default `false` (TLS at the ingress). |
| `multiTenant.tenantsFile.enabled` / `.prune` | Mount and reconcile a declarative `tenants.yaml` at boot; prune is opt-in. |
| `configMap.globalYaml` / `.reposYaml` / `.tenantsYaml` | Contents of the config-dir files, mounted at `lethe.configDir`. |
| `persistence.enabled` | PVC for the cache dir (default `10Gi`). `false` → `emptyDir` (cache rebuilt from upstream after each restart — acceptable for dev). |
| `secret.existingSecret` | Use a pre-provisioned Secret for `LETHE_SECRET` + `PGPASSWORD` instead of chart-created values. Recommended with an External Secrets Operator. |
| `service.port` / `apiService.port` | Service (and container) ports for the git and management planes — keep aligned with `lethe.listenAddr` / `multiTenant.apiAddr`. |
| `podSecurityContext` | Defaults to `runAsNonRoot` with uid/gid/fsGroup 65532, matching the image. |

The chart configures the liveness probe on `GET /healthz` and the readiness probe on `GET /readyz` automatically (both on the git port, both unauthenticated). Its post-install notes include a ready-to-paste `kubectl run` command for the [first-admin bootstrap](/operators/bootstrap#running-lethe-admin-in-containers).

## Postgres

With the (default) postgres backend, Postgres holds the mapping tables, tenants/users/tokens/grants, console sessions, held pushes, and the audit store. The schema is owned by embedded migrations applied automatically at startup by both `lethe-gateway` and `lethe-admin` (golang-migrate; concurrent first-boot pods are serialized via an advisory lock). The chart **does not deploy Postgres** — point it at an external, managed, or operator-run instance. The demo stack and development setup use Postgres 16.

### CloudNativePG (example)

[CloudNativePG](https://cloudnative-pg.io/) works well for in-cluster Postgres:

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: lethe-postgres
  namespace: lethe
spec:
  instances: 3
  storage:
    size: 20Gi
  bootstrap:
    initdb:
      database: lethe_mapping
      owner: lethe
      secret:
        name: lethe-postgres-app
  monitoring:
    enablePodMonitor: true
```

Set `postgres.sslMode` to `verify-full` in the Helm values. Writes must go to the primary — do not point the gateway at a read replica.

## Backups

::: danger Back up Postgres — the mapping table is irreplaceable
The database contains the **entire frozen mapping table** (real↔fake pairs). If it is lost, code sitting on developer machines as anonymized clones **cannot be deanonymized on push** — that work is unrecoverable. Use base backups plus continuous WAL archiving, and test your restores.
:::

| Data | Where | Priority |
|---|---|---|
| Mapping tables | Postgres | **Critical** |
| Tenants, users, tokens, grants, held pushes, audit | Postgres | High |
| Cache volume (`LETHE_CACHE_DIR`) | PVC / volume | Low — mirrors and anonymized twins are rebuilt from upstream + the mapping table |
| `repos.yaml` / `global.yaml` / `tenants.yaml` | ConfigMap / git | Low — declarative, re-apply from source |
| Bolt file (`mapping.db`, bolt backend only) | `LETHE_CACHE_DIR` | **Critical** — it *is* the mapping table in single-tenant bolt mode; back up this file specifically |

- **CNPG**: enable `backup.barmanObjectStore` (S3/GCS/Azure) for automated base backups + WAL archiving.
- **Managed Postgres**: enable automated snapshots and point-in-time recovery.

## Observability

| Endpoint | Listener | Auth | Purpose |
|---|---|---|---|
| `GET /healthz` | git listener (`:8080`) | None | Static liveness — 200 regardless of DB state. |
| `GET /readyz` | git listener (`:8080`) | None | Readiness — pings the mapping store (Postgres pool with a bounded timeout; 503 when degraded; bolt: 200 while open). |
| `GET /metrics` | `LETHE_METRICS_ADDR` (opt-in) | None | Prometheus metrics on a dedicated ops listener; disabled when unset. |

Logs are structured JSON on stderr by default (`LETHE_LOG_FORMAT=text` for local use) — ship them to your log stack as-is. Push verdicts are also mirrored to the queryable audit store (retention: `LETHE_AUDIT_RETENTION_DAYS`, default 90 days), browsable in the console.

## Single-binary and sovereignty properties

- **Static binary, no CGO** — runs on alpine/musl; the only system dependency is `git`.
- **No telemetry, no phone-home** — the gateway initiates no outbound connections of its own; all network I/O serves incoming git/console requests or fetches the upstreams you configured.
- **Self-contained data plane** — gateway + Postgres can run entirely on-premises or in a single region of your choice; the mapping never leaves that boundary. See [the founding thesis](/guide/introduction#the-founding-thesis).

## Upgrades

1. Back up Postgres.
2. Build and push the new image; update `image.tag`; `helm upgrade`.
3. Migrations apply automatically when the new pod starts.
4. The Deployment strategy is `Recreate` (RWO cache volume): the old pod stops before the new one starts — expect a brief window where clones/pushes fail. For zero-downtime, use a `ReadWriteMany` cache volume and switch the strategy to `RollingUpdate`.

Rollback: redeploy the previous image tag (`helm rollback` or set `image.tag` back). Schema migrations are forward-applied at boot; restore the Postgres backup taken in step 1 if a downgrade across a schema change is required.
