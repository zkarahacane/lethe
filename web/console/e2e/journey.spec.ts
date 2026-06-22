// SC#3 critical-journey E2E (D-07).
//
// Drives the COMPILED lethe-gateway binary (fresh-dist embed) on :8081, seeded
// by global-setup via lethe-admin. The journey, in order:
//   1. sign in  — paste the seeded admin PAT on the sign-in screen
//   2. dashboard — assert the live stat cards load (GET /api/v1/stats)
//   3. create repo — fill RepoForm and submit (lands on the repo detail page)
//   4. create token — open TokenCreateModal, fill, submit, copy the shown-once
//      secret, finish (the token-create / token-copy / token-done copy-modal step)
//   5. audit entry — open the audit log; the repo + token creates emitted mgmt
//      events, so at least one audit row is present
//   6. dry-run preview — open a repo's Mapping tab (tab-mapping), paste a snippet
//      with an internal FQDN, run the preview, and assert a masked match renders
//
// Uses the existing data-test hooks plus a single minimal addition (stat-cards on
// the dashboard metrics section) where no stable selector existed.

import { test, expect } from '@playwright/test'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'

const __dirname = dirname(fileURLToPath(import.meta.url))

interface SeedState {
  tenantSlug: string
  tenantId: string
  userId: string
  pat: string
  repoId: string
  repoPath: string
  grantId: string
}

// Read the credentials global-setup wrote (gitignored). Loaded LAZILY inside the
// test body — NOT at module-collection time — so `playwright test --list` (which
// imports the spec without running global-setup) can enumerate the suite before
// .state.json exists.
function loadState(): SeedState {
  return JSON.parse(readFileSync(join(__dirname, '.state.json'), 'utf8')) as SeedState
}

test('SC#3 critical journey: sign-in → dashboard → create repo → create token → audit → dry-run', async ({
  page,
}) => {
  const state = loadState()

  // NAVIGATION CONTRACT: after sign-in, navigate ONLY via in-app RouterLinks /
  // in-view buttons. The PAT lives in a JS module-level closure (never in
  // web-storage), so a full-document reload via page.goto() would wipe it and the
  // router guard would bounce to /sign-in. Client-side nav (clicking RouterLinks)
  // preserves the in-memory session — exactly the real user flow.

  // ---- 1. Sign in with the seeded admin PAT --------------------------------
  await page.goto('/sign-in')
  await page.locator('#pat-field').fill(state.pat)

  // SignInForm.onSubmit does: await auth.signIn(pat)  [GET /api/v1/me round-trip]
  // then await router.push('/settings'). The click() resolves the moment the click
  // is DISPATCHED — the in-flight /me exchange + the client-side navigation are not
  // yet done. Asserting on a bare element next is the timing fragility the verifier
  // hit: a subsequent nav click could land mid-transition and the Dashboard mount
  // (its /api/v1/stats fetch) would be deferred past the 15s expect window.
  //
  // Web-first fix: gate on the authenticated /me response (proves the PAT-in-closure
  // session is COMMITTED) and on actually leaving /sign-in for the /settings landing,
  // BEFORE touching the dashboard. waitForResponse is registered before the click so
  // the response can never be missed by a late listener.
  const meResponse = page.waitForResponse(
    (r) => r.url().includes('/api/v1/me') && r.request().method() === 'GET' && r.ok(),
  )
  await page.getByRole('button', { name: 'Sign in' }).click()
  await meResponse

  // SignInForm routes to /settings on success; assert the landing route is active
  // (not merely "off /sign-in") so the SPA has settled before we navigate further.
  await expect(page).toHaveURL(/\/settings$/)
  const nav = page.getByRole('navigation', { name: 'Primary' })
  await expect(nav).toBeVisible()

  // ---- 2. Dashboard stat cards load ----------------------------------------
  // DashboardView.onMounted fires GET /api/v1/stats; stat-cards only render under
  // `v-else-if="stats"` AFTER that response resolves. Register the response wait
  // BEFORE the in-app nav click, then await it so the assertion runs against a
  // settled fetch — never racing the 15s expect deadline. The session is preserved
  // because this is a client-side RouterLink click (no document reload).
  const statsResponse = page.waitForResponse(
    (r) => r.url().includes('/api/v1/stats') && r.request().method() === 'GET' && r.ok(),
  )
  await nav.getByRole('link', { name: 'Dashboard' }).click()
  await expect(page).toHaveURL(/\/$/)
  await statsResponse
  const statCards = page.locator('[data-test="stat-cards"]')
  await expect(statCards).toBeVisible()
  // The seeded org has at least one repo + one member, so the cards carry data.
  await expect(statCards.locator('.stat').first()).toBeVisible()

  // ---- 3. Create a repo via RepoForm ---------------------------------------
  await nav.getByRole('link', { name: 'Repositories' }).click()
  await page.getByRole('button', { name: 'New repository' }).click()
  await expect(page.locator('[data-test="repo-form"]')).toBeVisible()
  const newPath = `e2e/journey-${Date.now().toString(36)}`
  await page.locator('[data-test="repo-path"]').fill(newPath)
  await page.locator('[data-test="repo-upstream"]').fill('https://example.com/e2e/journey.git')
  // Submit the form (the primary "Create repository" / save button).
  await page.locator('[data-test="repo-form"]').getByRole('button', { name: /create|save/i }).click()
  // On save the view navigates to the new repo's detail page (client-side).
  await expect(page).toHaveURL(/\/repos\/[^/]+$/)

  // ---- 4. Create a token (copy-modal step) ---------------------------------
  await nav.getByRole('link', { name: 'Tokens' }).click()
  await page.locator('[data-test="token-create"]').click()
  await expect(page.locator('[data-test="token-create-form"]')).toBeVisible()
  await page.locator('[data-test="token-name"]').fill('journey-token')
  await page.locator('[data-test="token-create-form"]').getByRole('button', { name: 'Create token' }).click()

  // The shown-once secret panel appears; copy it, then Done enables.
  await expect(page.locator('[data-test="token-secret-panel"]')).toBeVisible()
  await expect(page.locator('[data-test="token-secret"]')).not.toBeEmpty()
  await page.locator('[data-test="token-copy"]').click()
  const doneBtn = page.locator('[data-test="token-done"]')
  await expect(doneBtn).toBeEnabled()
  await doneBtn.click()

  // ---- 5. Audit log has at least one entry ---------------------------------
  // The repo + token creates above emitted mgmt-plane audit events. The Audit log
  // nav entry is admin-only (RoleGate) — the seeded user is an admin, so it shows.
  await nav.getByRole('link', { name: 'Audit log' }).click()
  await expect(page.locator('[data-test="plane-chip"]').first()).toBeVisible()
  expect(await page.locator('[data-test="plane-chip"]').count()).toBeGreaterThan(0)

  // ---- 6. Dry-run preview on a repo's Mapping tab ---------------------------
  // Open the seeded repo from the Repositories list (client-side row link), then
  // its Mapping tab and run the dry-run preview.
  await nav.getByRole('link', { name: 'Repositories' }).click()
  await page.getByRole('link', { name: state.repoPath }).first().click()
  await expect(page).toHaveURL(new RegExp(`/repos/${state.repoId}$`))
  await page.locator('[data-test="tab-mapping"]').click()
  await expect(page.locator('[data-test="dryrun-box"]')).toBeVisible()
  // An internal FQDN is anonymized by the engine; the match list renders the
  // masked original.
  await page.locator('[data-test="dryrun-snippet"]').fill('server app.prod.company.internal is down')
  await page.locator('[data-test="dryrun-preview"]').click()
  // The anonymized output and at least one masked match appear.
  await expect(page.locator('[data-test="dryrun-output"]')).toBeVisible()
  await expect(page.locator('[data-test="preview-original"]').first()).toBeVisible()
})
