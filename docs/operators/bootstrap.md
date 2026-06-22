<!-- generated-by: gsd-doc-writer -->
# Bootstrap (first admin)

A fresh multi-tenant deployment has an empty database: no tenant, no user, no token. The console cannot create the first admin for you — that is `lethe-admin`'s job. It speaks **directly to Postgres** (bypassing the gateway and its API entirely), so it works before any API credential exists.

`lethe-admin` follows a `<noun> <verb>` grammar (`tenant`, `user`, `token`, `repo`, `grant` × `create`, `list`, `delete`/`revoke`) and runs database migrations automatically at startup — it is safe to run at any time, including against a fresh database before the gateway has ever started.

## Prerequisites

- Postgres running and reachable.
- libpq environment variables set: `PGHOST` and `PGDATABASE` are **required**; `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGSSLMODE` fall back to libpq defaults. See [Configuration](/operators/configuration#postgres-connection-libpq-variables).

::: tip No gateway, no LETHE_SECRET needed
`lethe-admin` only needs the `PG*` variables. It does not read `LETHE_SECRET`, and the gateway does not need to be running. Both binaries apply pending migrations at startup — there is never a separate `migrate` step.
:::

## Step 1 — Create the first tenant

```bash
lethe-admin tenant create \
  --slug acme \
  --name "ACME Corp"
```

```
created tenant <uuid> (slug=acme)
```

`--slug` is the URL-safe identifier used as the first segment of clone paths (`/<tenant>/<repo>`) and in `--tenant` flags: lowercase alphanumerics and single hyphens (e.g. `acme`, `team-x`).

## Step 2 — Create the first admin user

```bash
lethe-admin user create \
  --tenant acme \
  --email admin@acme.example \
  --role admin \
  --password 'ChangeMeNow!'
```

```
created user <uuid> (email=admin@acme.example role=admin tenant=<tenant-uuid>)
```

- `--role` is `admin` or `member` (default `member`). The first user should be an admin.
- `--password` sets a local console password (argon2id-hashed). Omit it for a PAT-only user who cannot sign in to the console.
- `--tenant` accepts a slug or an ID (slug is tried first).

::: info Password on the command line
`--password` is visible in shell history; `lethe-admin` is an operator-only bootstrap tool, so change the password from the console after first login if that matters in your environment.
:::

## Step 3 — Mint the first Personal Access Token

PATs are the credential for `git clone`/`git push`. The raw token is printed **exactly once** — only its SHA-256 hash is stored, so it can never be retrieved later.

```bash
lethe-admin token create \
  --user <user-uuid> \
  --name first-token \
  --scopes clone,push
```

```
created token <uuid> (user=<user-uuid>)
Store this token now. It will NOT be shown again:
lethe_<raw-token>
```

Optional: `--expires` takes a Go duration (e.g. `720h`) or an RFC3339 timestamp. Without it the token does not expire (revoke with `token revoke`).

## Step 4 — Add a repository

```bash
lethe-admin repo create \
  --tenant acme \
  --path myapp \
  --upstream https://gitlab.acme.example/infra/myapp.git
```

```
created repo <uuid> (path=myapp upstream=https://... tenant=<tenant-uuid>)
```

`--upstream` must be an absolute `https://` URL — every other scheme is rejected. The path becomes the clone URL segment: `http(s)://<gateway>/acme/myapp`.

## Step 5 — Grant access

Access is fail-closed: without a grant, a user cannot clone or push a repo, admin or not.

```bash
lethe-admin grant create \
  --user <user-uuid> \
  --repo <repo-uuid> \
  --permission write
```

```
created grant <uuid> (user=<user-uuid> repo=<repo-uuid> permission=write)
```

`--permission read` allows clone only; `write` allows clone and push.

## Full bootstrap in one shell block

```bash
# 1. Tenant
lethe-admin tenant create --slug acme --name "ACME Corp"

# 2. Admin user (capture the id from stdout)
USER_OUT=$(lethe-admin user create \
  --tenant acme \
  --email admin@acme.example \
  --role admin \
  --password 'ChangeMeNow!')
echo "$USER_OUT"
USER_ID=$(echo "$USER_OUT" | awk '/^created user /{print $3}')

# 3. Token — COPY THE lethe_... LINE NOW, it is shown exactly once
lethe-admin token create \
  --user "$USER_ID" \
  --name bootstrap-token \
  --scopes clone,push

# 4. Repo
REPO_OUT=$(lethe-admin repo create \
  --tenant acme \
  --path myapp \
  --upstream https://gitlab.acme.example/infra/myapp.git)
echo "$REPO_OUT"
REPO_ID=$(echo "$REPO_OUT" | awk '/^created repo /{print $3}')

# 5. Grant
lethe-admin grant create \
  --user "$USER_ID" \
  --repo "$REPO_ID" \
  --permission write
```

## Verify

Sign in to the console (the address behind `LETHE_API_ADDR`, e.g. `http://localhost:8081` locally) with the email and password from Step 2:

![Console sign-in](/screenshots/sign-in.png)

Then confirm git authentication with a clone through the gateway listener:

```bash
git clone http://lethe_<raw-token>@localhost:8080/acme/myapp
```

::: warning The repository is not anonymized yet
A new repository has an empty mapping table — this first clone passes through **in clear**. Run the analyze → review → **freeze** workflow in the console before pointing developers at it. See [Mapping & suggestions](/admin/mapping) and [the honest security promise](/guide/introduction#what-gets-anonymized-exactly-what-you-froze).
:::

## Useful management commands

```bash
lethe-admin tenant list
lethe-admin tenant delete --id <tenant-id>

lethe-admin user list   --tenant acme        # slug or id
lethe-admin user delete --id <user-id>

lethe-admin token list   --user <user-id>
lethe-admin token revoke --id <token-id>

lethe-admin repo list   --tenant acme
lethe-admin repo delete --id <repo-id>

lethe-admin grant list   --user <user-id>
lethe-admin grant delete --id <grant-id>
```

Day-to-day administration (members, invites, tokens, repos, mapping, push review) then moves to the console — see the [admin guide](/admin/overview). `lethe-admin` remains useful for break-glass operations and scripted provisioning.

## Running lethe-admin in containers

**Docker Compose demo stack** — the gateway container already ships `lethe-admin` with the right `PG*` environment:

```bash
docker compose exec gateway lethe-admin tenant list
```

**Standalone Docker** — override the entrypoint of your locally built image:

```bash
docker run --rm \
  --entrypoint lethe-admin \
  -e PGHOST=postgres \
  -e PGPORT=5432 \
  -e PGDATABASE=lethe_mapping \
  -e PGUSER=lethe \
  -e PGPASSWORD=lethe \
  -e PGSSLMODE=disable \
  --network <your-network> \
  lethe:dev \
  tenant list
```

**Kubernetes (Helm install)** — run it as a one-off pod with the same image and the `PG*` values from your Helm configuration (this mirrors the chart's post-install notes):

```bash
kubectl -n lethe run lethe-admin --rm -it --restart=Never \
  --image=registry.example.com/your-org/lethe:dev \
  --env PGHOST=<postgres-host> \
  --env PGPORT=5432 \
  --env PGDATABASE=lethe_mapping \
  --env PGUSER=lethe \
  --env PGSSLMODE=require \
  --env PGPASSWORD="$PGPASSWORD" \
  --command -- lethe-admin tenant create --slug acme --name "ACME Corp"
```
