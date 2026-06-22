// Documentation-screenshot seeder.
//
// Sister to e2e/seed.ts, but tuned for DOCS rather than the SC#3 journey: it
// builds a RICH, plausible Acme Corp tenant (members, repos, tokens, a grant
// matrix) so the captured console screens show populated tables instead of
// empty states. It also creates LOCAL PASSWORDS for the sign-in accounts (the
// docs capture drives the real email+password form, not a PAT paste).
//
// Like the journey seeder it shells out to the compiled lethe-admin CLI
// (LETHE_ADMIN_BIN), which talks DIRECTLY to Postgres via libpq PG* vars and
// runs migrations at startup. The "created <noun> <id> (...)" lines are parsed
// for the ids we thread into grants.
//
// IDEMPOTENT: tenant FKs are ON DELETE CASCADE (migration 0003/0005/0006/0008),
// so we delete any prior `acme` tenant before recreating it — repeated local
// runs always yield the same deterministic dataset. NONE of this is committed:
// global-setup writes the resulting credentials to docs-shots/.state.json,
// which is gitignored (it holds plaintext demo passwords).

import { execFileSync } from 'node:child_process'

// A demo password shared by the sign-in accounts. NOT a secret — it only ever
// guards a throwaway local docs tenant — but it still must never be committed,
// so it lives only in the gitignored .state.json global-setup writes.
const DEMO_PASSWORD = 'Lethe-demo-2026!'

export interface DocsSeedAccount {
  email: string
  password: string
  id: string
}

export interface DocsSeedRepo {
  path: string
  id: string
}

export interface DocsSeed {
  tenantSlug: string
  tenantName: string
  /** Console admin sign-in account (email+password, role=admin). */
  admin: DocsSeedAccount
  /** A regular member sign-in account (email+password, role=member). */
  member: DocsSeedAccount
  repos: DocsSeedRepo[]
}

function adminBin(): string {
  const bin = process.env.LETHE_ADMIN_BIN
  if (!bin) {
    throw new Error('seed-docs: LETHE_ADMIN_BIN must point to the compiled lethe-admin binary')
  }
  return bin
}

// Run a lethe-admin subcommand and return its stdout (PG* env inherited).
function admin(args: string[]): string {
  return execFileSync(adminBin(), args, {
    encoding: 'utf8',
    env: process.env,
    stdio: ['ignore', 'pipe', 'pipe'],
  })
}

// Best-effort variant: never throws (used for the pre-run cleanup).
function adminQuiet(args: string[]): string {
  try {
    return admin(args)
  } catch {
    return ''
  }
}

function parseCreatedId(out: string, noun: string): string {
  const m = out.match(new RegExp(`created ${noun} (\\S+)`))
  if (!m) {
    throw new Error(`seed-docs: could not parse a ${noun} id from lethe-admin output:\n${out}`)
  }
  return m[1]
}

// Find an existing tenant id by slug from `tenant list` (tabwriter columns:
// ID  SLUG  NAME  CREATED). Returns null when absent.
function findTenantId(slug: string): string | null {
  const out = adminQuiet(['tenant', 'list'])
  for (const line of out.split('\n')) {
    const cols = line.trim().split(/\s+/)
    if (cols.length >= 2 && cols[1] === slug) {
      return cols[0]
    }
  }
  return null
}

// Create the Acme tenant fresh: drop any prior one first (CASCADE wipes its
// children) so the dataset is deterministic across re-runs.
function ensureTenant(slug: string, name: string): string {
  const existing = findTenantId(slug)
  if (existing) {
    adminQuiet(['tenant', 'delete', '--id', existing])
  }
  const out = admin(['tenant', 'create', '--slug', slug, '--name', name])
  return parseCreatedId(out, 'tenant')
}

function createUser(
  tenant: string,
  email: string,
  role: 'admin' | 'member',
  password?: string,
): string {
  const args = ['user', 'create', '--tenant', tenant, '--email', email, '--role', role]
  if (password) {
    args.push('--password', password)
  }
  return parseCreatedId(admin(args), 'user')
}

function createRepo(tenant: string, path: string, upstream: string): string {
  return parseCreatedId(
    admin(['repo', 'create', '--tenant', tenant, '--path', path, '--upstream', upstream]),
    'repo',
  )
}

function createGrant(userId: string, repoId: string, permission: 'read' | 'write'): void {
  admin(['grant', 'create', '--user', userId, '--repo', repoId, '--permission', permission])
}

function createToken(userId: string, name: string, scopes = 'clone,push'): void {
  // The raw PAT is printed once on the last line; the docs capture never needs
  // it (it signs in with passwords), so we discard it — only the row matters.
  admin(['token', 'create', '--user', userId, '--name', name, '--scopes', scopes])
}

export function seedDocs(): DocsSeed {
  const tenantSlug = 'acme'
  const tenantName = 'Acme Corp'
  ensureTenant(tenantSlug, tenantName)

  // --- accounts -----------------------------------------------------------
  // Two admins (so the Members list shows more than one) + three members. The
  // sign-in accounts (admin + leo) get a local password; the rest are PAT-only.
  const adminId = createUser(tenantSlug, 'admin@acme.test', 'admin', DEMO_PASSWORD)
  createUser(tenantSlug, 'maya.chen@acme.test', 'admin')
  const leoId = createUser(tenantSlug, 'leo.martin@acme.test', 'member', DEMO_PASSWORD)
  const priyaId = createUser(tenantSlug, 'priya.nair@acme.test', 'member')
  const svenId = createUser(tenantSlug, 'sven.okonkwo@acme.test', 'member')

  // --- repositories -------------------------------------------------------
  // Plausible internal service repos — the kind that carry the FQDNs / IPs /
  // namespaces Lethe anonymizes.
  const repoSpecs: Array<{ path: string; upstream: string }> = [
    { path: 'platform/payments-api', upstream: 'https://github.com/acme/payments-api.git' },
    { path: 'platform/checkout-web', upstream: 'https://github.com/acme/checkout-web.git' },
    { path: 'platform/auth-service', upstream: 'https://github.com/acme/auth-service.git' },
    { path: 'infra/terraform-prod', upstream: 'https://github.com/acme/terraform-prod.git' },
    { path: 'data/etl-pipelines', upstream: 'https://github.com/acme/etl-pipelines.git' },
  ]
  const repos: DocsSeedRepo[] = repoSpecs.map((r) => ({
    path: r.path,
    id: createRepo(tenantSlug, r.path, r.upstream),
  }))
  const repoId = (path: string): string => {
    const r = repos.find((x) => x.path === path)
    if (!r) throw new Error(`seed-docs: repo ${path} not seeded`)
    return r.id
  }

  // --- tokens (populate the Tokens + Account tables) ----------------------
  createToken(adminId, 'laptop')
  createToken(adminId, 'ci-runner')
  createToken(leoId, 'leo-laptop')

  // --- grant matrix (populate the Grants matrix + per-repo grant counts) --
  createGrant(adminId, repoId('platform/payments-api'), 'write')
  createGrant(leoId, repoId('platform/payments-api'), 'read')
  createGrant(leoId, repoId('platform/checkout-web'), 'read')
  createGrant(priyaId, repoId('infra/terraform-prod'), 'read')
  createGrant(priyaId, repoId('data/etl-pipelines'), 'write')
  createGrant(svenId, repoId('platform/auth-service'), 'read')

  return {
    tenantSlug,
    tenantName,
    admin: { email: 'admin@acme.test', password: DEMO_PASSWORD, id: adminId },
    member: { email: 'leo.martin@acme.test', password: DEMO_PASSWORD, id: leoId },
    repos,
  }
}
