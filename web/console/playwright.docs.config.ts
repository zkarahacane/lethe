// Playwright config for the DOCS screenshot capture (separate from the SC#3
// journey config). It drives a compiled lethe-gateway booted by
// docs-shots/global-setup.ts on ALTERNATE ports (:18080 git / :18081 SPA) so it
// never collides with a locally-running gateway, seeded with the rich Acme docs
// dataset. `make docs-shots` is the authoritative entry point (it builds the SPA
// + both binaries, then runs `npm run docs:shots`).
//
// testDir is scoped to './docs-shots' so this never picks up the e2e journey or
// the src/ vitest specs. The capture writes PNGs into
// docs/.vitepress/public/screenshots/ for the VitePress site.

import { defineConfig, devices } from '@playwright/test'

const BASE_URL = process.env.DOCS_SPA_URL ?? 'http://localhost:18081'

export default defineConfig({
  testDir: './docs-shots',
  testMatch: '**/*.spec.ts',

  // The capture is sequential and stateful (one seeded tenant, mutated in place).
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: 0,

  // A cold binary boot + first navigation can be slow; give a generous bound.
  timeout: 120_000,
  expect: { timeout: 20_000 },

  globalSetup: './docs-shots/global-setup.ts',

  reporter: [['list']],

  use: {
    baseURL: BASE_URL,
    browserName: 'chromium',
    // Fixed, retina-crisp framing for consistent documentation images.
    viewport: { width: 1440, height: 900 },
    deviceScaleFactor: 2,
    trace: 'retain-on-failure',
    // We take screenshots EXPLICITLY in the spec; don't auto-capture on failure
    // into the same dir.
    screenshot: 'off',
  },

  projects: [
    {
      name: 'chromium',
      use: { ...devices['Desktop Chrome'], viewport: { width: 1440, height: 900 } },
    },
  ],
})
