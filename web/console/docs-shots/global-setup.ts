// Playwright global setup for the DOCS screenshot capture.
//
// Sister to e2e/global-setup.ts but deliberately ISOLATED so it never collides
// with a locally-running gateway (e.g. a dev/recette container on the default
// :8080/:8081). Differences from the journey setup:
//   - ALTERNATE ports (LISTEN :18080 / API :18081) — overridable via env.
//   - LETHE_DEV_INSECURE_COOKIES=1 — the docs capture drives the REAL email+
//     password sign-in, whose session is an httpOnly cookie. Over plain-HTTP
//     localhost the browser drops a Secure cookie, so the dev escape hatch is
//     required for the session to stick.
//   - A pretty LETHE_PUBLIC_URL so the Account view's clone commands read like a
//     real deployment instead of "localhost:18081".
//   - seedDocs() builds the rich Acme dataset.
//
// Prerequisite (same as the journey): a reachable Postgres (compose `postgres`
// up, PG* in env). The compiled binaries come from `make docs-shots`, which
// builds the SPA + gateway + admin before invoking Playwright.

import { spawn, type ChildProcess } from 'node:child_process'
import { writeFileSync, rmSync, mkdtempSync, mkdirSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import type { FullConfig } from '@playwright/test'
import { seedDocs } from './seed-docs'

const __dirname = dirname(fileURLToPath(import.meta.url))
const STATE_PATH = join(__dirname, '.state.json')
// docs-shots -> web/console -> web -> <repo root>; screenshots land under the
// VitePress public dir (srcDir/public) so markdown references them as
// /screenshots/<name>.png.
const SHOTS_DIR = join(__dirname, '..', '..', '..', 'docs', 'public', 'screenshots')

const LISTEN_ADDR = process.env.DOCS_LISTEN_ADDR ?? ':18080'
const API_ADDR = process.env.DOCS_API_ADDR ?? ':18081'
const READYZ = process.env.DOCS_READYZ_URL ?? 'http://localhost:18080/readyz'
const SPA_INDEX = process.env.DOCS_SPA_URL ?? 'http://localhost:18081/'
const PUBLIC_URL = process.env.LETHE_PUBLIC_URL ?? 'https://git.acme.example'

let gateway: ChildProcess | null = null

async function waitFor200(url: string, attempts = 40, intervalMs = 1000): Promise<void> {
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
  throw new Error(`docs global-setup: ${url} never returned 200 after ${attempts} attempts`)
}

export default async function globalSetup(_config: FullConfig): Promise<() => Promise<void>> {
  const gatewayBin = process.env.LETHE_GATEWAY_BIN
  if (!gatewayBin) {
    throw new Error(
      'docs global-setup: LETHE_GATEWAY_BIN must point to the compiled lethe-gateway binary ' +
        '(run via `make docs-shots`, which builds it embedding a fresh dist)',
    )
  }

  // Ephemeral config + cache dirs (repos.yaml must parse even in multi-tenant
  // mode; routing comes from Postgres so an empty list is fine).
  const runtimeDir = mkdtempSync(join(tmpdir(), 'lethe-docs-'))
  const configDir = join(runtimeDir, 'config')
  const cacheDir = join(runtimeDir, 'cache')
  mkdirSync(configDir, { recursive: true })
  mkdirSync(cacheDir, { recursive: true })
  writeFileSync(join(configDir, 'repos.yaml'), 'repos: []\n', { encoding: 'utf8' })

  // Ensure the screenshot output dir exists before any test writes into it.
  mkdirSync(SHOTS_DIR, { recursive: true })

  const env: NodeJS.ProcessEnv = {
    ...process.env,
    LETHE_MULTI_TENANT: '1',
    LETHE_MAPPING_BACKEND: 'postgres',
    LETHE_LISTEN_ADDR: LISTEN_ADDR,
    LETHE_API_ADDR: API_ADDR,
    LETHE_PUBLIC_URL: PUBLIC_URL,
    LETHE_CONFIG_DIR: configDir,
    LETHE_CACHE_DIR: cacheDir,
    // DEV-ONLY: lets the session cookie work over plain-HTTP localhost.
    LETHE_DEV_INSECURE_COOKIES: '1',
    LETHE_SECRET: process.env.LETHE_SECRET ?? 'docs-placeholder-not-a-real-secret',
  }

  gateway = spawn(gatewayBin, [], { env, stdio: 'inherit' })
  gateway.on('exit', (code, signal) => {
    if (code !== null && code !== 0) {
      console.error(`docs global-setup: gateway exited early (code=${code} signal=${signal})`)
    }
  })

  await waitFor200(READYZ)
  await waitFor200(SPA_INDEX)

  const fixtures = seedDocs()
  writeFileSync(STATE_PATH, JSON.stringify({ ...fixtures, publicUrl: PUBLIC_URL }, null, 2), {
    encoding: 'utf8',
  })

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
