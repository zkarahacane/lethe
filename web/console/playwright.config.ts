// Playwright configuration for the Lethe console SC#3 critical-journey E2E (D-07).
//
// This suite is the REAL verification path for SC#3: it drives a compiled
// `go build` lethe-gateway binary (embedding a FRESH `dist/` via //go:embed)
// against the local compose.yaml Postgres, seeded through the lethe-admin CLI.
// `make e2e` is the authoritative entry point — it builds the SPA + both
// binaries, then runs `npm run e2e` (this config). The GitLab `e2e` job is a
// thin portable wrapper around the same command.
//
// testDir is SCOPED to './e2e' so the runner never picks up the Vitest
// `*.spec.ts` files under src/ (those are unit tests run by `vitest`, not
// Playwright). `npx playwright test --list` therefore lists only the journey.

import { defineConfig, devices } from '@playwright/test'

// The SPA + management API listener the journey drives. global-setup boots the
// gateway on :8081 (LETHE_API_ADDR) and waits for readiness before any test runs.
const BASE_URL = process.env.E2E_BASE_URL ?? 'http://localhost:8081'

export default defineConfig({
  // Scope the runner to the e2e/ journey suite ONLY — never the src/ vitest specs.
  testDir: './e2e',
  testMatch: '**/*.spec.ts',

  // The journey is sequential and stateful (it seeds one tenant and mutates it);
  // a single worker keeps the seeded fixtures deterministic.
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: 0,

  // The binary boot + first navigation can be slow on a cold build; give the
  // whole test and each expectation a generous bound.
  timeout: 60_000,
  expect: { timeout: 15_000 },

  // global-setup boots the compiled gateway, polls readyz, seeds via lethe-admin,
  // and writes the credentials to e2e/.state.json (gitignored). It returns a
  // teardown that kills the gateway process.
  globalSetup: './e2e/global-setup.ts',

  reporter: [['list']],

  use: {
    baseURL: BASE_URL,
    browserName: 'chromium',
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },

  // Single chromium project — chromium-only is enough for the one journey (D-10).
  projects: [
    {
      name: 'chromium',
      use: { ...devices['Desktop Chrome'] },
    },
  ],
})
