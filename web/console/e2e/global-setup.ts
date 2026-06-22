// Playwright global setup (D-07): boot the COMPILED gateway, wait for readiness,
// seed via lethe-admin, and expose the credentials to the journey spec.
//
// Flow:
//   1. Assume a local Postgres is reachable (compose.yaml `postgres` up, or a CI
//      `services: postgres`). The Makefile `e2e` target documents
//      `docker compose up -d postgres` as the prerequisite.
//   2. Boot the already-built binary from LETHE_GATEWAY_BIN with the multi-tenant
//      env contract (LETHE_MULTI_TENANT=1, LETHE_MAPPING_BACKEND=postgres,
//      LETHE_SECRET, LETHE_API_ADDR=:8081, LETHE_PUBLIC_URL, PG* from env).
//   3. Poll http://localhost:8080/readyz until 200 (store ready) AND
//      http://localhost:8081/ until 200 (SPA listener up). Fail the run if never
//      ready (fail-closed — a boot misconfig aborts rather than running blind).
//   4. seed() the fixtures and write the PAT + IDs to e2e/.state.json (gitignored).
//   5. Return a teardown that kills the gateway process.
//
// The binary embeds a FRESH dist (the Makefile runs `npm run build` before
// `go build`), so this also exercises the server.go newSPAHandler empty-dist
// panic guard: an empty/missing embed would panic at startup and fail the
// readyz wait below.

import { spawn, type ChildProcess } from 'node:child_process'
import { writeFileSync, rmSync, mkdtempSync, mkdirSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import type { FullConfig } from '@playwright/test'
import { seed } from './seed'

const __dirname = dirname(fileURLToPath(import.meta.url))
const STATE_PATH = join(__dirname, '.state.json')

// The readiness probes. Configurable via env so the suite runs on any port pair
// (e.g. an alternate pair when the default ports are already bound locally, or a
// CI services alias). Defaults match the gateway's :8080 git/readyz + :8081 SPA.
const GIT_READYZ = process.env.E2E_READYZ_URL ?? 'http://localhost:8080/readyz'
const SPA_INDEX = process.env.E2E_SPA_URL ?? 'http://localhost:8081/'

let gateway: ChildProcess | null = null

// Poll a URL until it returns 200, up to `attempts` times at `intervalMs`.
async function waitFor200(url: string, attempts = 30, intervalMs = 1000): Promise<void> {
  for (let i = 0; i < attempts; i++) {
    try {
      const res = await fetch(url)
      if (res.status === 200) {
        return
      }
    } catch {
      // not up yet — keep polling
    }
    await new Promise((r) => setTimeout(r, intervalMs))
  }
  throw new Error(`global-setup: ${url} never returned 200 after ${attempts} attempts`)
}

export default async function globalSetup(_config: FullConfig): Promise<() => Promise<void>> {
  const gatewayBin = process.env.LETHE_GATEWAY_BIN
  if (!gatewayBin) {
    throw new Error(
      'global-setup: LETHE_GATEWAY_BIN must point to the compiled lethe-gateway binary ' +
        '(run via `make e2e`, which builds it embedding a fresh dist)',
    )
  }

  // The gateway always loads a config dir at boot (repos.yaml REQUIRED even in
  // multi-tenant mode — routing comes from Postgres, but the loader still gates on
  // the file existing). Provision an ephemeral config dir with a minimal empty
  // repos.yaml (and a writable cache dir) so the E2E is fully self-sufficient and
  // never depends on a host /etc/lethe. Both are gitignored temp paths.
  const runtimeDir = mkdtempSync(join(tmpdir(), 'lethe-e2e-'))
  const configDir = join(runtimeDir, 'config')
  const cacheDir = join(runtimeDir, 'cache')
  mkdirSync(configDir, { recursive: true })
  mkdirSync(cacheDir, { recursive: true })
  // Empty repo list: multi-tenant routing is resolved from Postgres, so the file
  // only needs to parse with a valid (empty) `repos:` list.
  writeFileSync(join(configDir, 'repos.yaml'), 'repos: []\n', { encoding: 'utf8' })

  // The multi-tenant boot contract. PG* are inherited from the environment
  // (Makefile / CI export them to match compose.yaml: lethe/lethe/lethe_mapping).
  const env: NodeJS.ProcessEnv = {
    ...process.env,
    LETHE_MULTI_TENANT: '1',
    LETHE_MAPPING_BACKEND: 'postgres',
    LETHE_API_ADDR: process.env.LETHE_API_ADDR ?? ':8081',
    LETHE_PUBLIC_URL: process.env.LETHE_PUBLIC_URL ?? 'http://localhost:8081',
    LETHE_CONFIG_DIR: process.env.LETHE_CONFIG_DIR ?? configDir,
    LETHE_CACHE_DIR: process.env.LETHE_CACHE_DIR ?? cacheDir,
    // LETHE_SECRET is a non-real placeholder for E2E (Makefile convention); the
    // engine only requires it to be non-empty.
    LETHE_SECRET: process.env.LETHE_SECRET ?? 'e2e-placeholder-not-a-real-secret',
  }

  gateway = spawn(gatewayBin, [], { env, stdio: 'inherit' })
  gateway.on('exit', (code, signal) => {
    if (code !== null && code !== 0) {
      // A non-zero exit before readyz means a boot failure (e.g. the empty-dist
      // panic guard fired, or Postgres is unreachable). The waitFor200 below will
      // then time out and abort the run with a clear message.
      console.error(`global-setup: gateway exited early (code=${code} signal=${signal})`)
    }
  })

  // Wait for BOTH the store-readiness probe and the SPA listener before driving.
  await waitFor200(GIT_READYZ)
  await waitFor200(SPA_INDEX)

  // Seed the fixtures and hand the credentials to the spec via a gitignored file.
  const fixtures = seed()
  writeFileSync(STATE_PATH, JSON.stringify(fixtures, null, 2), { encoding: 'utf8' })

  // Teardown: kill the gateway and remove the state file + ephemeral runtime dir.
  return async () => {
    if (gateway && gateway.exitCode === null) {
      gateway.kill('SIGTERM')
    }
    try {
      rmSync(STATE_PATH, { force: true })
      rmSync(runtimeDir, { recursive: true, force: true })
    } catch {
      // best-effort cleanup
    }
  }
}
