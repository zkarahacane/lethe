// E2E seeding helper (D-07).
//
// Shells out to the compiled lethe-admin CLI (path from LETHE_ADMIN_BIN) to
// bootstrap the fixtures the SC#3 journey drives:
//   - one tenant
//   - one ADMIN user (the journey signs in as an admin so the create/token/audit
//     surfaces are enabled)
//   - one personal access token with clone,push scopes — the RAW PAT is the
//     sign-in credential (printed once on stdout by `token create`)
//   - one repo + a write grant so the audit log and dry-run steps have a target
//
// The lethe-admin subcommands print parseable "created <noun> <ID> (...)" lines;
// we regex the IDs out to thread them through. The raw token is the LAST stdout
// line of `token create`. NONE of this is committed — global-setup writes the
// resulting PAT/IDs to e2e/.state.json, which is gitignored.

import { execFileSync } from 'node:child_process'

export interface SeedResult {
  tenantSlug: string
  tenantId: string
  userId: string
  /** The raw PAT — the sign-in credential. NEVER persisted to the tree. */
  pat: string
  repoId: string
  repoPath: string
  grantId: string
}

// PG* + the admin binary are read from the environment (Makefile / global-setup
// export them). lethe-admin connects DIRECTLY to Postgres via libpq PG* vars and
// runs migrations at startup.
function adminBin(): string {
  const bin = process.env.LETHE_ADMIN_BIN
  if (!bin) {
    throw new Error('seed: LETHE_ADMIN_BIN must point to the compiled lethe-admin binary')
  }
  return bin
}

// Run a lethe-admin subcommand and return its stdout. The PG* env is inherited.
function admin(args: string[]): string {
  return execFileSync(adminBin(), args, {
    encoding: 'utf8',
    env: process.env,
    stdio: ['ignore', 'pipe', 'pipe'],
  })
}

// Extract the first UUID-shaped id from a "created <noun> <ID> (...)" line.
function parseCreatedId(out: string, noun: string): string {
  const m = out.match(new RegExp(`created ${noun} (\\S+)`))
  if (!m) {
    throw new Error(`seed: could not parse a ${noun} id from lethe-admin output:\n${out}`)
  }
  return m[1]
}

export function seed(): SeedResult {
  // A unique slug per run keeps repeated local runs from colliding on the
  // tenant-slug unique constraint.
  const tenantSlug = `e2e-${Date.now().toString(36)}`

  const tenantOut = admin(['tenant', 'create', '--slug', tenantSlug, '--name', 'E2E Org'])
  const tenantId = parseCreatedId(tenantOut, 'tenant')

  const userOut = admin([
    'user',
    'create',
    '--tenant',
    tenantSlug,
    '--email',
    `admin@${tenantSlug}.test`,
    '--role',
    'admin',
  ])
  const userId = parseCreatedId(userOut, 'user')

  // `token create` prints: "created token <ID> (user=<ID>)", a one-time notice
  // line, then the raw token on its OWN final line. Take the last non-empty line.
  const tokenOut = admin([
    'token',
    'create',
    '--user',
    userId,
    '--name',
    'e2e-journey',
    '--scopes',
    'clone,push',
  ])
  const tokenLines = tokenOut.split('\n').map((l) => l.trim()).filter((l) => l !== '')
  const pat = tokenLines[tokenLines.length - 1]
  if (!pat || pat.startsWith('created ') || pat.startsWith('Store this token')) {
    throw new Error(`seed: could not parse the raw PAT from token create output:\n${tokenOut}`)
  }

  // A repo + write grant so the journey's audit row + dry-run preview have a
  // target. The upstream must be an absolute https URL (admin enforces this).
  const repoPath = 'e2e/sample'
  const repoOut = admin([
    'repo',
    'create',
    '--tenant',
    tenantSlug,
    '--path',
    repoPath,
    '--upstream',
    'https://example.com/e2e/sample.git',
  ])
  const repoId = parseCreatedId(repoOut, 'repo')

  const grantOut = admin([
    'grant',
    'create',
    '--user',
    userId,
    '--repo',
    repoId,
    '--permission',
    'write',
  ])
  const grantId = parseCreatedId(grantOut, 'grant')

  return { tenantSlug, tenantId, userId, pat, repoId, repoPath, grantId }
}
