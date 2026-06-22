// Documentation screenshot capture.
//
// NOT a pass/fail test in spirit — it drives the seeded console and writes PNGs
// into docs/.vitepress/public/screenshots/ for the VitePress site. It runs under
// Playwright purely to reuse the (already battle-tested) e2e harness: a compiled
// gateway booted by docs-shots/global-setup.ts against a seeded Acme tenant.
//
// Two isolated passes (each Playwright test gets a fresh context = fresh cookie):
//   1. ADMIN  — signs in as the admin, captures every admin surface, and performs
//      a couple of real create actions so the Audit log + dashboard activity feed
//      have rows to show.
//   2. MEMBER — signs in as a regular member, captures the role-adapted surfaces
//      (no Audit nav, create actions gated, self-service Account).
//
// Sign-in is the REAL email+password form (cookie session); navigation between
// pages that don't need an in-memory mutation token uses page.goto (the gateway's
// SPA fallback + auth.hydrate re-establish the session from the httpOnly cookie).
// Mutations are done in one continuous client-side run right after sign-in so the
// CSRF closure survives.

import { test, expect, type Page } from '@playwright/test'
import { readFileSync, mkdirSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'

const __dirname = dirname(fileURLToPath(import.meta.url))
const STATE_PATH = join(__dirname, '.state.json')
const SHOTS_DIR = join(__dirname, '..', '..', '..', 'docs', 'public', 'screenshots')

interface SeedAccount {
  email: string
  password: string
  id: string
}
interface SeedState {
  tenantSlug: string
  tenantName: string
  admin: SeedAccount
  member: SeedAccount
  repos: Array<{ path: string; id: string }>
  publicUrl: string
}

function loadState(): SeedState {
  return JSON.parse(readFileSync(STATE_PATH, 'utf8')) as SeedState
}

// Strip the always-on "demo role" scaffold (the Admin/Member switch + the amber
// `demo` badge — the first two children of the top-bar control cluster) and kill
// transitions so screenshots are clean and deterministic. addStyleTag must be
// re-applied after every FULL load (goto); it survives client-side navigation.
async function cleanChrome(page: Page): Promise<void> {
  await page.addStyleTag({
    content: `
      .shell__controls > *:nth-child(1),
      .shell__controls > *:nth-child(2) { display: none !important; }
      *, *::before, *::after {
        transition: none !important;
        animation: none !important;
        caret-color: transparent !important;
      }
      html { scrollbar-width: none; }
      ::-webkit-scrollbar { display: none; }
    `,
  })
}

function shotPath(name: string): string {
  return join(SHOTS_DIR, `${name}.png`)
}

async function shot(page: Page, name: string): Promise<void> {
  // Brief settle so fonts/layout are painted before the capture.
  await page.waitForTimeout(250)
  await page.screenshot({ path: shotPath(name), fullPage: false })
}

function nav(page: Page) {
  return page.getByRole('navigation', { name: 'Primary' })
}

async function navTo(page: Page, name: string): Promise<void> {
  await nav(page).getByRole('link', { name, exact: true }).click()
}

// Sign-in is org-free since Milestone 4 (global identity by email, UI-17): the
// active organization defaults from the session server-side.
async function signIn(page: Page, email: string, password: string): Promise<void> {
  await page.goto('/sign-in')
  await page.locator('#email-field').fill(email)
  await page.locator('#password-field').fill(password)
  const loginResp = page.waitForResponse(
    (r) => r.url().includes('/api/v1/auth/login') && r.request().method() === 'POST',
  )
  await page.getByRole('button', { name: 'Sign in' }).click()
  await loginResp
  // SignInForm routes to '/' (dashboard) on success.
  await expect(page).toHaveURL(/\/$/)
  await expect(nav(page)).toBeVisible()
}

// Navigate via a full load and re-clean the chrome (for read-only pages reached
// outside the primary nav, e.g. /account).
async function gotoClean(page: Page, path: string): Promise<void> {
  await page.goto(path)
  await expect(nav(page)).toBeVisible()
  await cleanChrome(page)
}

test.beforeAll(() => {
  mkdirSync(SHOTS_DIR, { recursive: true })
})

test('docs: admin console surfaces', async ({ page }) => {
  const s = loadState()

  // ---- Sign-in screen (filled, pre-submit) --------------------------------
  // Org-free since Milestone 4: email + password only.
  await page.goto('/sign-in')
  await page.locator('#email-field').fill(s.admin.email)
  await page.locator('#password-field').fill(s.admin.password)
  await shot(page, 'sign-in')

  // Submit the already-filled form.
  const loginResp = page.waitForResponse(
    (r) => r.url().includes('/api/v1/auth/login') && r.request().method() === 'POST',
  )
  await page.getByRole('button', { name: 'Sign in' }).click()
  await loginResp
  await expect(page).toHaveURL(/\/$/)
  await expect(nav(page)).toBeVisible()
  await cleanChrome(page)

  // ---- Repositories list ---------------------------------------------------
  await navTo(page, 'Repositories')
  await expect(page.getByRole('link', { name: 'platform/payments-api' })).toBeVisible()
  await shot(page, 'repos')

  // ---- Create repository form (filled) + submit (emits an audit event) -----
  await page.getByRole('button', { name: 'New repository' }).click()
  await expect(page.locator('[data-test="repo-form"]')).toBeVisible()
  await page.locator('[data-test="repo-path"]').fill('platform/notifications-api')
  await page.locator('[data-test="repo-upstream"]').fill('https://github.com/acme/notifications-api.git')
  await shot(page, 'repo-create')
  await page.locator('[data-test="repo-form"]').getByRole('button', { name: /create|save/i }).click()
  await expect(page).toHaveURL(/\/repos\/[^/]+$/)

  // ---- Repo detail (use a SEEDED repo that has grants) ---------------------
  await navTo(page, 'Repositories')
  await page.getByRole('link', { name: 'platform/payments-api' }).click()
  await expect(page).toHaveURL(/\/repos\/[^/]+$/)
  await expect(page.locator('[data-test="tab-mapping"]')).toBeVisible()
  await shot(page, 'repo-detail')

  // ---- Mapping tab + dry-run preview --------------------------------------
  await page.locator('[data-test="tab-mapping"]').click()
  await expect(page.locator('[data-test="dryrun-box"]')).toBeVisible()
  await shot(page, 'repo-mapping')
  await page
    .locator('[data-test="dryrun-snippet"]')
    .fill(
      'apiVersion: v1\n# server app.prod.company.internal (10.42.3.15)\n# namespace: payment-service-prod\n# worker: worker-node-03.dc2',
    )
  await page.locator('[data-test="dryrun-preview"]').click()
  await expect(page.locator('[data-test="dryrun-output"]')).toBeVisible()
  await expect(page.locator('[data-test="preview-original"]').first()).toBeVisible()
  // Element screenshot of the whole dry-run widget so the captured image shows the
  // before (snippet) AND after (anonymized output + masked matches) together — the
  // viewport shot would cut the output off below the fold.
  await page.locator('[data-test="dryrun-output"]').scrollIntoViewIfNeeded()
  await page.waitForTimeout(250)
  await page.locator('[data-test="dryrun-box"]').screenshot({ path: shotPath('mapping-dryrun') })

  // ---- Suggestion panel (idle state — do NOT trigger a live upstream clone) -
  try {
    const panel = page.locator('[data-test="suggest-panel"]')
    if (await panel.count()) {
      await panel.scrollIntoViewIfNeeded()
      await panel.screenshot({ path: shotPath('suggestion-panel') })
    }
  } catch {
    // optional surface — skip if not present in this build
  }

  // ---- Tokens list ---------------------------------------------------------
  await navTo(page, 'Tokens')
  await expect(page.locator('[data-test="token-create"]')).toBeVisible()
  await shot(page, 'tokens')

  // ---- Create token modal + shown-once secret (emits an audit event) -------
  await page.locator('[data-test="token-create"]').click()
  await expect(page.locator('[data-test="token-create-form"]')).toBeVisible()
  await page.locator('[data-test="token-name"]').fill('deploy-key')
  try {
    await page.locator('[data-test="token-scope-clone"]').check({ timeout: 1000 })
    await page.locator('[data-test="token-scope-push"]').check({ timeout: 1000 })
  } catch {
    // scopes may be optional / non-native controls — the row is captured regardless
  }
  await shot(page, 'token-create')
  await page
    .locator('[data-test="token-create-form"]')
    .getByRole('button', { name: 'Create token' })
    .click()
  await expect(page.locator('[data-test="token-secret-panel"]')).toBeVisible()
  await expect(page.locator('[data-test="token-secret"]')).not.toBeEmpty()
  await shot(page, 'token-secret')
  await page.locator('[data-test="token-copy"]').click()
  await page.locator('[data-test="token-done"]').click()

  // ---- Grants matrix -------------------------------------------------------
  await navTo(page, 'Grants')
  await expect(page.locator('[data-test="grant-cell"]').first()).toBeVisible()
  await shot(page, 'grants')

  // ---- Members list --------------------------------------------------------
  await navTo(page, 'Members')
  await expect(page.getByRole('link', { name: 'leo.martin@acme.test' })).toBeVisible()
  await shot(page, 'members')

  // ---- Invite member modal (filled) then cancel ----------------------------
  // "Invite member" opens the InviteCreateModal (an overlay). Capture it, then
  // ALWAYS close it — a lingering overlay intercepts every subsequent click.
  await page.getByRole('button', { name: 'Invite member' }).click()
  const inviteForm = page.locator('[data-test="invite-create-form"]')
  await expect(inviteForm).toBeVisible()
  await page.locator('[data-test="invite-email"]').fill('new.hire@acme.test')
  await shot(page, 'member-invite')
  await page.locator('[data-test="invite-cancel"]').click()
  await expect(inviteForm).toBeHidden()

  // ---- Member detail -------------------------------------------------------
  await page.getByRole('link', { name: 'leo.martin@acme.test' }).click()
  await expect(page).toHaveURL(/\/users\/[^/]+$/)
  await shot(page, 'member-detail')

  // ---- Audit log (now has the repo + token create events) ------------------
  await navTo(page, 'Audit log')
  await expect(page.locator('[data-test="plane-chip"]').first()).toBeVisible()
  await shot(page, 'audit')

  // ---- Settings ------------------------------------------------------------
  await navTo(page, 'Settings')
  await expect(page).toHaveURL(/\/settings$/)
  await expect(nav(page)).toBeVisible()
  await shot(page, 'settings')

  // ---- Dashboard (activity feed now populated) -----------------------------
  await navTo(page, 'Dashboard')
  await expect(page.locator('[data-test="stat-cards"]')).toBeVisible()
  await shot(page, 'dashboard')

  // ---- Dark theme hero -----------------------------------------------------
  try {
    await page.getByRole('button', { name: 'Switch to dark theme' }).click()
    await expect(page.locator('[data-test="stat-cards"]')).toBeVisible()
    await shot(page, 'dashboard-dark')
    await page.getByRole('button', { name: 'Switch to light theme' }).click()
  } catch {
    // theme toggle is a nicety — skip if unavailable
  }

  // ---- Account (self-service, reached outside the sidebar) -----------------
  await gotoClean(page, '/account')
  await shot(page, 'account')
})

test('docs: member-adapted surfaces', async ({ page }) => {
  const s = loadState()

  await signIn(page, s.member.email, s.member.password)
  await cleanChrome(page)
  await expect(page.locator('[data-test="stat-cards"]')).toBeVisible()
  await shot(page, 'member-dashboard')

  // Repositories — the create affordance is role-gated for members.
  await navTo(page, 'Repositories')
  await expect(page.getByRole('link', { name: 'platform/payments-api' })).toBeVisible()
  await shot(page, 'member-repos')

  // Self-service Account — clone commands for the member's granted repos.
  await gotoClean(page, '/account')
  await shot(page, 'member-account')
})
