#!/bin/sh
# Lethe demo seed — idempotent bootstrap of a demo tenant via lethe-admin.
#
# Runs INSIDE the `seed` compose service (entrypoint override). lethe-admin is on
# PATH at /usr/local/bin and talks to Postgres directly via the libpq PG* env
# (plus LETHE_SECRET); the gateway must already be healthy (schema migrated).
#
# POSIX sh, NOT bash. `set -u` only — NOT `set -e`: individual create steps are
# allowed to fail on re-run (entity already exists), and we guard each one
# explicitly so a re-run still prints a usable credential block.
#
# Re-running `docker compose run --rm seed` is safe: existing tenant/user/repo
# are resolved via the `list` verbs, the grant is non-fatal on duplicate, and a
# FRESH uniquely-named token is minted each run (tokens are never retrievable —
# only their hash is stored).
set -u

TENANT_SLUG="demo"
TENANT_NAME="Demo Tenant"
ADMIN_EMAIL="admin@demo.local"
ADMIN_PASS="demo-password-123"
ADMIN_ROLE="admin"
REPO_PATH="demoapp"
UPSTREAM="${LETHE_DEMO_UPSTREAM:-https://github.com/dockersamples/example-voting-app.git}"
CREDS_FILE=/var/lib/lethe/demo-credentials.txt

log() { printf '%s\n' "seed: $*" >&2; }

# ---------------------------------------------------------------------------
# 1. Tenant — `user create --tenant demo` accepts the slug directly, so we never
#    need to resolve a tenant id.
# ---------------------------------------------------------------------------
if lethe-admin tenant create --slug "$TENANT_SLUG" --name "$TENANT_NAME" 2>&1; then
  log "tenant '$TENANT_SLUG' created"
else
  log "tenant '$TENANT_SLUG' exists, continuing"
fi

# ---------------------------------------------------------------------------
# 2. User — create with a local password; resolve via `user list` on re-run.
# ---------------------------------------------------------------------------
USER_ID=""
user_out=$(lethe-admin user create \
  --tenant "$TENANT_SLUG" \
  --email "$ADMIN_EMAIL" \
  --role "$ADMIN_ROLE" \
  --password "$ADMIN_PASS" 2>&1)
user_rc=$?
if [ "$user_rc" -eq 0 ]; then
  # stdout: "created user <id> (email=<e> role=<r> tenant=<id>)"
  USER_ID=$(printf '%s\n' "$user_out" | awk '/^created user /{print $3; exit}')
  log "user '$ADMIN_EMAIL' created (id=$USER_ID)"
else
  log "user '$ADMIN_EMAIL' exists, resolving via list"
  # `user list` cols: ID  EMAIL  ROLE  CREATED — skip the header row (NR>1).
  USER_ID=$(lethe-admin user list --tenant "$TENANT_SLUG" 2>/dev/null \
    | awk -v email="$ADMIN_EMAIL" 'NR>1 && $2==email {print $1; exit}')
fi

if [ -z "$USER_ID" ]; then
  log "FATAL: could not create or resolve user '$ADMIN_EMAIL'"
  exit 1
fi

# ---------------------------------------------------------------------------
# 3. Token — mint a FRESH uniquely-named token every run (tokens are not
#    recoverable; only the hash is stored). `token create` prints THREE lines:
#      1) "created token <id> (user=...)"
#      2) "Store this token now. It will NOT be shown again:"   (human notice)
#      3) "lethe_<RAW-TOKEN>"                                    (the raw token)
#    The raw token always carries the recognizable `lethe_` prefix, so we anchor
#    on that line — robust even if the surrounding notice text changes.
# ---------------------------------------------------------------------------
RAW_TOKEN=""
token_name="demo-token-$(date +%s)"
token_out=$(lethe-admin token create \
  --user "$USER_ID" \
  --name "$token_name" \
  --scopes clone,push 2>&1)
token_rc=$?
if [ "$token_rc" -eq 0 ]; then
  RAW_TOKEN=$(printf '%s\n' "$token_out" | awk '/^lethe_/{print; exit}')
  log "token '$token_name' created"
else
  log "token creation failed; the creds file from a prior run holds the earlier token"
fi

# ---------------------------------------------------------------------------
# 4. Repo — create; resolve via `repo list` on re-run.
# ---------------------------------------------------------------------------
REPO_ID=""
repo_out=$(lethe-admin repo create \
  --tenant "$TENANT_SLUG" \
  --path "$REPO_PATH" \
  --upstream "$UPSTREAM" 2>&1)
repo_rc=$?
if [ "$repo_rc" -eq 0 ]; then
  # stdout: "created repo <id> (path=<p> upstream=<url> tenant=<id>)"
  REPO_ID=$(printf '%s\n' "$repo_out" | awk '/^created repo /{print $3; exit}')
  log "repo '$REPO_PATH' created (id=$REPO_ID)"
else
  log "repo '$REPO_PATH' exists, resolving via list"
  # `repo list` cols: ID  PATH  UPSTREAM  CREATED — skip header (NR>1).
  REPO_ID=$(lethe-admin repo list --tenant "$TENANT_SLUG" 2>/dev/null \
    | awk -v path="$REPO_PATH" 'NR>1 && $2==path {print $1; exit}')
fi

if [ -z "$REPO_ID" ]; then
  log "FATAL: could not create or resolve repo '$REPO_PATH'"
  exit 1
fi

# ---------------------------------------------------------------------------
# 5. Grant — write permission for the admin user on the demo repo. A duplicate
#    grant on re-run is non-fatal.
# ---------------------------------------------------------------------------
if lethe-admin grant create \
  --user "$USER_ID" \
  --repo "$REPO_ID" \
  --permission write 2>&1; then
  log "grant created (user=$USER_ID repo=$REPO_ID permission=write)"
else
  log "grant exists (or re-run), continuing"
fi

# ---------------------------------------------------------------------------
# Credentials + DEMO READY block — written to BOTH stdout and the creds file.
# ---------------------------------------------------------------------------
if [ -n "$RAW_TOKEN" ]; then
  token_line="Token:   $RAW_TOKEN"
  clone_line="Clone:   git clone http://$RAW_TOKEN@localhost:8080/demo/demoapp"
else
  token_line="Token:   (see $CREDS_FILE from first run — tokens are not retrievable)"
  clone_line="Clone:   git clone http://<TOKEN>@localhost:8080/demo/demoapp   # <TOKEN> = the token from the first run"
fi

block=$(cat <<EOF
===== LETHE DEMO READY =====
Console: http://localhost:8081  (login: $ADMIN_EMAIL / $ADMIN_PASS)
$token_line
$clone_line
Creds file: $CREDS_FILE (inside the lethe_cache volume)
============================
EOF
)

printf '%s\n' "$block"
printf '%s\n' "$block" > "$CREDS_FILE" 2>/dev/null \
  || log "warning: could not write creds file $CREDS_FILE"

exit 0
