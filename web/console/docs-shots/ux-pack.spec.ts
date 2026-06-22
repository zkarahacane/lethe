// UX-pack capture — the M5 (phases 26-29) review surfaces.
//
// Sibling of capture.spec.ts, running under the SAME playwright.docs.config.ts
// harness (compiled gateway on :18080/:18081, seeded Acme tenant). It writes the
// ADDITIONAL screenshots the UX review pack needs: the populated SuggestionPanel
// review flow (groups, tiers, filter bar, bulk, inline-confirm freeze), the
// frozen mapping table, the whole-repo preview, the .letheignore / allowlist
// editors, and the push-side verification states (hold + approve).
//
// WHY ROUTE INTERCEPTION: the seeded repos point at FAKE upstreams
// (github.com/acme/... does not exist), so a live "Suggest mapping" analysis or a
// real held push can never produce data in this harness. Surfaces that render
// server-produced review data are therefore fed by page.route() mocks whose
// payloads mirror src/api/types.ts EXACTLY (SuggestionProposal / RepoPreviewResult
// / PendingPushDTO...). Every mock literal is hardcoded — no Date.now, no
// randomness — so re-runs are deterministic.
//
// THE ONE REAL MUTATION: the freeze POST is NOT intercepted. The mocked proposal
// carries version "inspect.v1", which the real gateway freeze handler accepts and
// persists into the live (per-run, throwaway) mapping store — so mapping-tab.png
// shows REAL frozen entries served by GET /mappings, not a mock.
//
// SECURITY: mock payloads use ONLY the project's canonical example values
// (app.prod.company.internal, 10.42.3.15, payment-service-prod,
// worker-node-03.dc2 — see CLAUDE.md) — never a real client identifier.
//
// This spec deliberately does NOT touch platform/payments-api (used by
// capture.spec.ts mutations); all repo-scoped flows run on infra/terraform-prod
// to keep the two specs decoupled.

import { test, expect, type Page, type Route } from '@playwright/test'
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

// Strip the always-on "demo role" scaffold and kill transitions so screenshots
// are clean and deterministic (same recipe as capture.spec.ts; addStyleTag must
// be re-applied after every FULL load).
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

// Element screenshot (whole element even when taller than the viewport).
async function elementShot(page: Page, selector: string, name: string): Promise<void> {
  const el = page.locator(selector)
  await el.scrollIntoViewIfNeeded()
  await page.waitForTimeout(250)
  await el.screenshot({ path: shotPath(name) })
}

function nav(page: Page) {
  return page.getByRole('navigation', { name: 'Primary' })
}

async function navTo(page: Page, name: string): Promise<void> {
  await nav(page).getByRole('link', { name, exact: true }).click()
}

// Sign-in is org-free since Milestone 4 (global identity by email, UI-17).
async function signIn(page: Page, email: string, password: string): Promise<void> {
  await page.goto('/sign-in')
  await page.locator('#email-field').fill(email)
  await page.locator('#password-field').fill(password)
  const loginResp = page.waitForResponse(
    (r) => r.url().includes('/api/v1/auth/login') && r.request().method() === 'POST',
  )
  await page.getByRole('button', { name: 'Sign in' }).click()
  await loginResp
  await expect(page).toHaveURL(/\/$/)
  await expect(nav(page)).toBeVisible()
}

// Navigate via a full load and re-clean the chrome.
async function gotoClean(page: Page, path: string): Promise<void> {
  await page.goto(path)
  await expect(nav(page)).toBeVisible()
  await cleanChrome(page)
}

function fulfillJSON(route: Route, status: number, body: unknown): Promise<void> {
  return route.fulfill({
    status,
    contentType: 'application/json',
    body: JSON.stringify(body),
  })
}

// ---------------------------------------------------------------------------
// Mock payloads — mirror src/api/types.ts EXACTLY. Canonical example values
// only (CLAUDE.md anonymization patterns). All literals hardcoded.
// ---------------------------------------------------------------------------

// SuggestionProposal (inspect.v1). version MUST be "inspect.v1": the freeze step
// posts this proposal to the REAL gateway, whose handler 400s on a mismatch.
// The low-confidence hostname entity arrives checked:false — the locked
// "low-signal unchecked by default" rule must be visible in the capture.
const SUGGEST_PROPOSAL = {
  version: 'inspect.v1',
  repo: 'infra/terraform-prod',
  entities: [
    {
      id: 'ent-fqdn-01',
      fake_root: 'atlas.north.horizon.local',
      confidence: 'high',
      why: 'recurring internal FQDN across deploy manifests',
      checked: true,
      candidates: [
        {
          value: 'app.prod.company.internal',
          category: 'fqdn',
          frequency: 23,
          file_spread: 7,
          suggestion: {
            fake: 'atlas.north.horizon.local',
            confidence: 'high',
            why: 'appears in 7 files across deploy manifests',
          },
        },
        {
          value: 'api.staging.company.internal',
          category: 'fqdn',
          frequency: 11,
          file_spread: 4,
          suggestion: {
            fake: 'vega.east.horizon.local',
            confidence: 'high',
            why: 'same internal zone as the production host',
          },
        },
      ],
    },
    {
      id: 'ent-ipv4-01',
      fake_root: '10.91.7.22',
      confidence: 'high',
      why: 'private address referenced by 5 service configs',
      checked: true,
      candidates: [
        {
          value: '10.42.3.15',
          category: 'ipv4',
          frequency: 17,
          file_spread: 5,
          suggestion: {
            fake: '10.91.7.22',
            confidence: 'high',
            why: 'structure-preserving private address swap',
          },
        },
      ],
    },
    {
      id: 'ent-ns-01',
      fake_root: 'river-cascade-staging',
      confidence: 'medium',
      why: 'namespace shape recurring across kustomize overlays',
      checked: true,
      candidates: [
        {
          value: 'payment-service-prod',
          category: 'namespace',
          frequency: 31,
          file_spread: 8,
          suggestion: {
            fake: 'river-cascade-staging',
            confidence: 'medium',
            why: 'kubernetes namespace shape with environment suffix',
          },
        },
      ],
    },
    {
      id: 'ent-host-01',
      fake_root: 'maple-leaf-07.zone4',
      confidence: 'low',
      why: 'hostname seen in only 2 files',
      checked: false,
      candidates: [
        {
          value: 'worker-node-03.dc2',
          category: 'hostname',
          frequency: 5,
          file_spread: 2,
          suggestion: {
            fake: 'maple-leaf-07.zone4',
            confidence: 'low',
            why: 'low spread — verify it is not an external host',
          },
        },
      ],
    },
  ],
}

// RepoPreviewResult (phase 28). original_masked is ALWAYS the dots placeholder —
// the clone-side preview never reveals an original (T-28C-02).
const REPO_PREVIEW = {
  files: [
    {
      path: 'deploy/prod/ingress.yaml',
      change_count: 3,
      changes: [
        { line: 12, original_masked: '••••••••', fake: 'atlas.north.horizon.local' },
        { line: 27, original_masked: '••••••••', fake: 'atlas.north.horizon.local' },
        { line: 41, original_masked: '••••••••', fake: '10.91.7.22' },
      ],
    },
    {
      path: 'terraform/modules/network/main.tf',
      change_count: 2,
      changes: [
        { line: 8, original_masked: '••••••••', fake: '10.91.7.22' },
        { line: 19, original_masked: '••••••••', fake: 'vega.east.horizon.local' },
      ],
    },
    {
      path: 'config/clusters.yaml',
      change_count: 3,
      changes: [
        { line: 4, original_masked: '••••••••', fake: 'river-cascade-staging' },
        { line: 9, original_masked: '••••••••', fake: '10.91.7.22' },
        { line: 15, original_masked: '••••••••', fake: 'atlas.north.horizon.local' },
      ],
    },
  ],
  cap_hit: false,
  total_changed_files: 3,
  total_occurrences: 8,
}

// PendingPushDTO (phase 29). The diff deliberately carries fake AND real IN
// CLEAR — the admin-only reveal inversion (D-05/D-10): the reviewer is gating a
// deanonymization and must see both sides.
const PENDING_PUSH = {
  push_id: 'f3a9c2e1-7b4d-4c8a-9e2f-1a5b8c3d6e90',
  held_at: '2026-06-11T08:42:00Z',
  client_identity: 'leo.martin@acme.test',
  ref_summary: 'refs/heads/main: 3f2a1bc..9e4d7f0',
  change_count: 2,
  diff: {
    files: [
      {
        file: 'deploy/prod/ingress.yaml',
        lines: [
          {
            kind: 'context',
            fake: 'apiVersion: networking.k8s.io/v1',
            real: 'apiVersion: networking.k8s.io/v1',
          },
          {
            kind: 'removed',
            fake: '  host: atlas.north.horizon.local',
            real: '  host: app.prod.company.internal',
          },
          {
            kind: 'added',
            fake: '  host: atlas.north.horizon.local # tls enabled',
            real: '  host: app.prod.company.internal # tls enabled',
          },
        ],
      },
      {
        file: 'config/clusters.yaml',
        lines: [
          { kind: 'context', fake: 'clusters:', real: 'clusters:' },
          { kind: 'added', fake: '  - endpoint: 10.91.7.22', real: '  - endpoint: 10.42.3.15' },
          {
            kind: 'added',
            fake: '    namespace: river-cascade-staging',
            real: '    namespace: payment-service-prod',
          },
        ],
      },
    ],
    cap_hit: false,
    total_files: 2,
    total_lines: 6,
    pairing_degraded: false,
    commit_count: 1,
  },
}

const PUSH_APPROVED = {
  push_id: 'f3a9c2e1-7b4d-4c8a-9e2f-1a5b8c3d6e90',
  result: 'approved',
  forwarded: true,
}

// Route patterns (repo id is a UUID — no slash, the single-star glob matches it).
const RT_SUGGEST = '**/api/v1/repos/*/mapping/suggest'
const RT_REPO_PREVIEW = '**/api/v1/repos/*/mapping/preview/repo'
const RT_PUSH_MATURITY = '**/api/v1/repos/*/push/maturity'
const RT_PUSH_PENDING = '**/api/v1/repos/*/push/pending'
const RT_PUSH_APPROVE = '**/api/v1/repos/*/push/pending/*/approve'

test.beforeAll(() => {
  mkdirSync(SHOTS_DIR, { recursive: true })
})

test('docs: M5 review surfaces (mocked review data)', async ({ page }) => {
  const s = loadState()

  await signIn(page, s.admin.email, s.admin.password)
  await cleanChrome(page)

  // ---- 1. Invite-member route view (/users/new), filled -------------------
  await gotoClean(page, '/users/new')
  await expect(page.locator('[data-test="user-invite-form"]')).toBeVisible()
  await page.locator('[data-test="user-email"]').fill('new.hire@acme.test')
  await page.locator('[data-test="user-role"]').selectOption('member')
  await shot(page, 'user-create')

  // ---- 2. infra/terraform-prod -> Mapping tab ------------------------------
  // All suggest/freeze flows run on this repo — capture.spec.ts never touches it.
  await navTo(page, 'Repositories')
  await page.getByRole('link', { name: 'infra/terraform-prod' }).click()
  await expect(page).toHaveURL(/\/repos\/[^/]+$/)
  await page.locator('[data-test="tab-mapping"]').click()
  await expect(page.locator('[data-test="suggest-panel"]')).toBeVisible()

  // ---- 3. Suggest: error state ---------------------------------------------
  // A 500 surfaces through the client as the inline "Couldn't reach the
  // gateway" copy (client.ts maps >=500 to NetworkError; the panel renders it
  // at suggest-error).
  await page.route(RT_SUGGEST, (route) => fulfillJSON(route, 500, { error: 'analysis failed' }))
  await page.locator('[data-test="suggest-analyze"]').click()
  await expect(page.locator('[data-test="suggest-error"]')).toBeVisible()
  await elementShot(page, '[data-test="suggest-panel"]', 'suggest-error')
  await page.unroute(RT_SUGGEST)

  // ---- 4. Suggest: empty proposal ------------------------------------------
  await page.route(RT_SUGGEST, (route) =>
    fulfillJSON(route, 200, { version: 'inspect.v1', repo: 'infra/terraform-prod', entities: [] }),
  )
  await page.locator('[data-test="suggest-analyze"]').click()
  await expect(page.locator('[data-test="suggest-empty"]')).toBeVisible()
  await elementShot(page, '[data-test="suggest-panel"]', 'suggest-empty')
  await page.unroute(RT_SUGGEST)

  // ---- 5. Suggest: populated proposal --------------------------------------
  await page.route(RT_SUGGEST, (route) => fulfillJSON(route, 200, SUGGEST_PROPOSAL))
  await page.locator('[data-test="suggest-analyze"]').click()
  await expect(page.locator('[data-test="suggest-groups"]')).toBeVisible()
  await expect(page.locator('[data-test="suggest-filterbar"]')).toBeVisible()
  // Groups default expanded: candidate value -> fake rows must be visible.
  await expect(page.locator('[data-test="suggest-candidate-value"]').first()).toBeVisible()
  await expect(page.locator('[data-test="suggest-candidate-fake"]').first()).toBeVisible()
  // The low-signal default-unchecked rule must show (1 hostname entity).
  await expect(page.locator('[data-test="suggest-lowsignal"]')).toBeVisible()
  await elementShot(page, '[data-test="suggest-panel"]', 'suggest-populated')
  await page.unroute(RT_SUGGEST)

  // ---- 6. Suggest: bulk / select-all engaged --------------------------------
  // Engage the select-all toggle on the hostname group (checks its low-signal
  // entity), capture, then restore the unchecked state so the freeze numbers
  // below stay deterministic (3 checked entities, 4 candidate rows).
  const hostnameSelectAll = page.locator('[data-test="suggest-group-selectall-hostname"]')
  await hostnameSelectAll.click()
  await expect(hostnameSelectAll).toHaveAttribute('aria-checked', 'true')
  await elementShot(page, '[data-test="suggest-panel"]', 'suggest-bulk')
  await hostnameSelectAll.click()
  await expect(hostnameSelectAll).toHaveAttribute('aria-checked', 'false')

  // ---- 7. Suggest: inline freeze confirm ------------------------------------
  // Step 1 of the two-step confirm: the count-summary button + ghost Cancel
  // replace the freeze CTA (NOT a modal — suggest-freeze-summary only exists
  // after a successful freeze, so the confirm button is the awaited hook here).
  await page.locator('[data-test="suggest-freeze"]').click()
  await expect(page.locator('[data-test="suggest-freeze-confirm"]')).toBeVisible()
  await page.locator('[data-test="suggest-freeze-confirm"]').scrollIntoViewIfNeeded()
  await shot(page, 'suggest-freeze')

  // ---- 8. REAL freeze -> populated mapping table -----------------------------
  // No interception: the POST hits the real gateway, which validates
  // version === "inspect.v1" and persists the 4 checked candidate rows into the
  // live per-run store. GET /mappings then serves REAL masked entries.
  await page.locator('[data-test="suggest-freeze-confirm"]').click()
  await expect(page.locator('[data-test="suggest-freeze-summary"]')).toBeVisible()
  await expect(page.locator('[data-test="suggest-freeze-summary"]')).toContainText(
    '4 mappings frozen',
  )

  // Reload the Mapping tab cleanly so the masked list renders the frozen rows.
  const terraformRepo = s.repos.find((r) => r.path === 'infra/terraform-prod')
  if (!terraformRepo) {
    throw new Error('ux-pack: infra/terraform-prod not in seed state')
  }
  await gotoClean(page, `/repos/${terraformRepo.id}`)
  await page.locator('[data-test="tab-mapping"]').click()
  await expect(page.locator('[data-test="mapping-original"]').first()).toBeVisible()
  await expect(page.locator('[data-test="mapping-original"]')).toHaveCount(4)
  await page.locator('[data-test="mapping-original"]').first().scrollIntoViewIfNeeded()
  await shot(page, 'mapping-tab')

  // ---- 9. Whole-repo preview (populated) ------------------------------------
  await page.route(RT_REPO_PREVIEW, (route) => fulfillJSON(route, 200, REPO_PREVIEW))
  await page.locator('[data-test="repo-preview-box"]').scrollIntoViewIfNeeded()
  await page.locator('[data-test="repo-preview-run"]').click()
  await expect(page.locator('[data-test="repo-preview-files"]')).toBeVisible()
  // Expand the first changed file to show the masked per-line changes.
  await page.locator('[data-test="repo-preview-file-toggle"]').first().click()
  await expect(page.locator('[data-test="repo-preview-changes"]').first()).toBeVisible()
  await elementShot(page, '[data-test="repo-preview-box"]', 'repo-preview-populated')
  await page.unroute(RT_REPO_PREVIEW)

  // ---- 10. Analysis-ignore + allowlist editors -------------------------------
  // Seed a couple of plausible patterns so the editors don't look bare. The
  // letheignore save persists via the REAL PUT (throwaway per-run tenant).
  const letheignoreInput = page.locator('[data-test="letheignore-input"]')
  await letheignoreInput.scrollIntoViewIfNeeded()
  await letheignoreInput.fill('vendor/**')
  await letheignoreInput.press('Enter')
  await letheignoreInput.fill('**/*.lock')
  await letheignoreInput.press('Enter')
  const saveResp = page.waitForResponse(
    (r) => r.url().includes('/letheignore') && r.request().method() === 'PUT',
  )
  await page.locator('[data-test="letheignore-save"]').click()
  await saveResp
  await expect(
    page.locator('[data-test="letheignore-panel"]').getByText('vendor/**'),
  ).toBeVisible()
  await elementShot(page, '[data-test="letheignore-panel"]', 'letheignore-editor')

  // Allowlist chips (typed only — values an operator would EXCLUDE from
  // anonymization, e.g. the public-facing domains).
  const allowlistInput = page.locator('[data-test="allowlist-input"]')
  await allowlistInput.scrollIntoViewIfNeeded()
  await allowlistInput.fill('company.com')
  await allowlistInput.press('Enter')
  await allowlistInput.fill('www.company.com')
  await allowlistInput.press('Enter')
  await expect(
    page.locator('[data-test="allowlist-editor"]').getByText('www.company.com'),
  ).toBeVisible()
  await elementShot(page, '[data-test="allowlist-editor"]', 'allowlist-editor')

  // ---- 11. Push review: held push with revealed diff -------------------------
  // Route BOTH push endpoints before opening the tab (it fetches on mount).
  await page.route(RT_PUSH_MATURITY, (route) => fulfillJSON(route, 200, { level: 'LOW' }))
  await page.route(RT_PUSH_PENDING, (route) => fulfillJSON(route, 200, { pending: [PENDING_PUSH] }))
  await page.locator('[data-test="tab-push"]').click()
  await expect(page.locator('[data-test="push-pending-list"]')).toBeVisible()
  await expect(page.locator('[data-test="push-held-caveat"]')).toBeVisible()
  await page.locator('[data-test="push-pending-toggle"]').click()
  await expect(page.locator('[data-test="push-diff"]')).toBeVisible()
  await expect(page.locator('[data-test="push-diff-fake"]').first()).toBeVisible()
  await expect(page.locator('[data-test="push-diff-real"]').first()).toBeVisible()
  // Bring the whole expanded row (diff + actions) into the frame.
  await page.locator('[data-test="push-approve"]').scrollIntoViewIfNeeded()
  await shot(page, 'push-review-hold')

  // ---- 12. Push review: approved --------------------------------------------
  await page.route(RT_PUSH_APPROVE, (route) => fulfillJSON(route, 200, PUSH_APPROVED))
  // If anything refetches the pending list after the approve, serve it empty.
  await page.unroute(RT_PUSH_PENDING)
  await page.route(RT_PUSH_PENDING, (route) => fulfillJSON(route, 200, { pending: [] }))
  await page.locator('[data-test="push-approve"]').click()
  await expect(page.locator('[data-test="push-approve-confirm"]')).toBeVisible()
  await page.locator('[data-test="push-approve-confirm"]').click()
  await expect(page.locator('[data-test="push-success"]')).toBeVisible()
  await expect(page.locator('[data-test="push-success"]')).toContainText(
    'Push forwarded · upstream updated',
  )
  await page.locator('[data-test="push-success"]').scrollIntoViewIfNeeded()
  await shot(page, 'push-review-approved')
  await page.unroute(RT_PUSH_APPROVE)
  await page.unroute(RT_PUSH_PENDING)
  await page.unroute(RT_PUSH_MATURITY)
})
