// build-ux-pack.mjs — annotated UX review pack (PDF) generator.
//
// Assembles every console screenshot under docs/public/screenshots/ into a
// single annotated PDF intended for an EXTERNAL design reviewer (human or AI)
// who knows nothing about Lethe: one preamble page of neutral product context,
// then one page per screen with title, route, role, intent, and points of
// attention. The inline MANIFEST below is the single source of truth for page
// ordering (product-workflow order, not alphabetical) and annotations.
//
// Determinism: the REQUIRED --date argument is the ONLY date source — the
// content and the output filename never read the clock, so re-running with the
// same --date produces the same page ordering and content.
//
// Strict both-way validation: every manifest entry must exist as a PNG, and
// every PNG in the screenshots dir must appear in the manifest — the pack can
// never silently go stale as captures evolve.
//
// Rendering uses the chromium bundled with @playwright/test (already a dev
// dependency — no new package). The HTML contact sheet is written to a temp
// file next to the output so file:// relative <img> paths resolve against the
// real screenshots (page.setContent cannot load sibling file images).
//
// Usage: node docs-shots/build-ux-pack.mjs --date 2026-06-11

import { chromium } from '@playwright/test'
import { existsSync, mkdirSync, readdirSync, rmSync, writeFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'

const __dirname = dirname(fileURLToPath(import.meta.url))
// docs-shots -> web/console -> web -> <repo root>
const REPO_ROOT = join(__dirname, '..', '..', '..')
const SHOTS_DIR = join(REPO_ROOT, 'docs', 'public', 'screenshots')
const OUT_DIR = join(REPO_ROOT, 'docs', 'ux-review')

// ---------------------------------------------------------------------------
// CLI: --date YYYY-MM-DD is REQUIRED (the only date source — never Date.now).
// ---------------------------------------------------------------------------

function parseDateArg(argv) {
  const i = argv.indexOf('--date')
  if (i === -1 || !argv[i + 1]) {
    return null
  }
  return argv[i + 1]
}

const DATE = parseDateArg(process.argv.slice(2))
if (!DATE || !/^\d{4}-\d{2}-\d{2}$/.test(DATE)) {
  console.error('usage: node docs-shots/build-ux-pack.mjs --date YYYY-MM-DD')
  console.error('  --date is required and is the only date source (no Date.now in content).')
  process.exit(1)
}

// ---------------------------------------------------------------------------
// MANIFEST — one entry per screen, ordered by PRODUCT WORKFLOW:
// sign in -> orient (dashboard) -> set up (repos, people) -> the mapping
// review loop (suggest -> freeze -> table -> preview) -> push-side review ->
// credentials & access -> org administration -> the member experience.
//
// `intent` describes what the screen is FOR — neutral, no quality claims.
// `attention` lists the specific points the reviewer should scrutinize.
// ---------------------------------------------------------------------------

const MANIFEST = [
  {
    file: 'sign-in',
    title: 'Sign in',
    route: '/sign-in',
    role: 'admin',
    intent:
      'Email + password entry into the console. Sign-in is organization-free: the active organization is resolved server-side from the account. A rejected login shows one generic error, never an email-vs-password hint.',
    attention: [
      'Is the single-card form an appropriate entry point for a security product (trust cues, density)?',
      'The inert "Sign in with SSO" affordance is hidden in this build — is the password-only layout self-sufficient?',
    ],
  },
  {
    file: 'dashboard',
    title: 'Dashboard',
    route: '/',
    role: 'admin',
    intent:
      'Landing view after sign-in. Stat cards summarize the organization (repositories, members, tokens) and an activity feed mirrors recent audit events so an admin can spot unexpected changes at a glance.',
    attention: [
      'Do the stat cards earn their place, or is this a vanity layer before the real work (repos, review queues)?',
      'Is the activity feed scannable — actor, action, target hierarchy?',
    ],
  },
  {
    file: 'dashboard-dark',
    title: 'Dashboard (dark theme)',
    route: '/',
    role: 'admin',
    intent:
      'The same dashboard under the dark theme, toggled from the top bar. All colors come from a fixed token set; semantic colors (green positive, amber caution, red destructive) must keep their meaning on the dark surface.',
    attention: [
      'Contrast and legibility of muted text and pill badges on dark surfaces.',
      'Do the semantic tones (amber/green/red) survive the theme switch without ambiguity?',
    ],
  },
  {
    file: 'repos',
    title: 'Repositories',
    route: '/repos',
    role: 'admin',
    intent:
      'The list of proxied repositories: each row maps a gateway path to a real upstream URL. The primary action creates a new repository proxy. Members see the same list without create/edit affordances.',
    attention: [
      'Row information hierarchy: is the gateway path vs upstream URL distinction instantly readable?',
      'Does the list scale visually (imagine 200 rows) — what is missing (search, filters)?',
    ],
  },
  {
    file: 'repo-create',
    title: 'Create repository',
    route: '/repos (modal)',
    role: 'admin',
    intent:
      'Registers a new repository proxy: a gateway path (how developers will address it) and the real upstream URL it forwards to. Upstream credentials can be attached for private upstreams.',
    attention: [
      'Is the relationship between "path on the gateway" and "upstream URL" explained well enough for a first-time admin?',
      'Form validation affordances: what happens with a bad URL or a duplicate path?',
    ],
  },
  {
    file: 'user-create',
    title: 'Invite member (route view)',
    route: '/users/new',
    role: 'admin',
    intent:
      'The full-page invite form: an email plus a role (member or admin) gives a person access to the organization. The same action also exists as a modal on the Members list.',
    attention: [
      'Two-field form on a full page — is a dedicated route justified vs the modal variant?',
      'Role selection consequences are not explained inline: should the admin/member difference be stated here?',
    ],
  },
  {
    file: 'repo-detail',
    title: 'Repository detail — Overview',
    route: '/repos/:id',
    role: 'admin',
    intent:
      'A single repository: path, upstream, upstream auth, push maturity, creation date, plus its access grants. Tabs switch to the Mapping workspace and the Push review queue. Clone command, edit and delete live in the header.',
    attention: [
      'The maturity badge (amber LOW / green HIGH) is the trust state for pushes — is it discoverable and self-explanatory here?',
      'Access grants render raw member ids — acceptable or a clarity gap?',
      'Tab labels: do "Mapping" and "Push review" telegraph what lives inside?',
    ],
  },
  {
    file: 'repo-mapping',
    title: 'Repository — Mapping tab (top)',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'The anonymization configuration for one repository: per-pattern toggles (fqdn, ipv4, namespace, hostname), an inheritance indicator (organization defaults vs repo override), scope, and the allowlist of values never anonymized.',
    attention: [
      'Inherited vs overridden state: is the consequence of saving (detaching from org defaults) clear?',
      'Pattern toggles are mono-labeled category names — sufficient, or do they need example values?',
    ],
  },
  {
    file: 'mapping-dryrun',
    title: 'Mapping — dry-run preview',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'Paste a snippet, see how it would be anonymized — without creating or changing any mapping. The output shows the rewritten text plus a match table where originals are masked (dots) and replacements are shown.',
    attention: [
      'Before/after readability: can a reviewer trace which input line produced which match row?',
      'The masked-original discipline (dots in the match table): is it understandable why originals are hidden even from the person who just pasted them?',
    ],
  },
  {
    file: 'suggestion-panel',
    title: 'Suggestions — idle state',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'The entry point of the mapping review loop before any analysis has run: an explanation box and the "Suggest mapping" action. Analyzing scans the repository for infrastructure identifiers and proposes real-to-fake mappings.',
    attention: [
      'Does the copy set the right expectation about what "analyze" will do and how long it may take?',
      'Is "Nothing is frozen until you approve below" prominent enough as the safety contract?',
    ],
  },
  {
    file: 'suggest-error',
    title: 'Suggestions — analysis error',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'The suggest flow when the analysis fails server-side: an inline error keeps the admin on the panel with the action still available for retry.',
    attention: [
      'The inline copy is generic ("check your connection") even for a server failure — is that honest enough?',
      'Error placement: inline under the action vs a full error state — does the choice fit the severity?',
    ],
  },
  {
    file: 'suggest-empty',
    title: 'Suggestions — empty proposal',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'The analysis ran and proposed nothing: either the repository carries no recognizable infrastructure identifiers or everything is already mapped. The empty state must distinguish "nothing found" from "something went wrong".',
    attention: [
      'Does the empty state give the admin a credible next step (re-analyze later, check ignore patterns)?',
      'Could "no new entities" be misread as "the repo is safe"? The distinction matters.',
    ],
  },
  {
    file: 'suggest-populated',
    title: 'Suggestions — populated proposal',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'The core review surface: proposed real-to-fake mappings grouped by category (FQDN, Namespace, IP, Hostname), each row showing the real value, the proposed fake, a confidence tier (Confident / Likely / Unclear) and frequency/file-spread evidence. Low-confidence rows arrive unchecked by default. A filter bar narrows by confidence, checked state, or free text.',
    attention: [
      'Review-at-volume ergonomics: with 200 candidates, do grouping + filters + per-group select-all hold up?',
      'The low-signal rule (Unclear rows unchecked by default + the persistent count line): is the safety default legible?',
      'Real values are displayed in clear here (admin-only surface) — does the UI signal that this is sensitive content?',
    ],
  },
  {
    file: 'suggest-bulk',
    title: 'Suggestions — group select-all engaged',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'Bulk approval mechanics: a per-group select-all toggle checks every entity in that category, and "Check/Uncheck all shown" operates over the currently filtered set — so an admin can approve a whole category in one gesture after reviewing it.',
    attention: [
      'Toggle semantics: per-row approve, per-group select-all, and filtered bulk all coexist — is the interaction model coherent?',
      'After a bulk check, the low-signal count line disappears — is the state change traceable?',
    ],
  },
  {
    file: 'suggest-freeze',
    title: 'Suggestions — freeze confirmation',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'The two-step inline confirm before freezing: the primary action is replaced by an explicit count summary ("Freeze 3 mappings across 3 groups?") plus a Cancel — deliberately NOT a modal, because freezing is additive and reversible by policy.',
    attention: [
      'Inline confirm vs modal: does the lighter idiom still register as a deliberate decision point?',
      'The count summary is the only restatement of what will happen — is it sufficient?',
    ],
  },
  {
    file: 'mapping-tab',
    title: 'Mapping entries — frozen table',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'The persistent mapping table after a freeze: each row is a category, a masked original (dots — originals never leave the gateway by default), and the fake value used in clones. An admin can reveal a single original per row; each reveal is audit-logged.',
    attention: [
      'The masked-by-default discipline with explicit per-row reveal: is the security rationale conveyed by the InfoBox?',
      'Anonymized values are shown in clear while originals are dots — is the asymmetry self-explanatory?',
    ],
  },
  {
    file: 'repo-preview-populated',
    title: 'Whole-repo preview',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'Applies the frozen mapping table across the entire repository and lists exactly which files and lines the NEXT clone will change — persisting nothing. Changes render masked (dots to fake) with no reveal affordance, and output is capped honestly (a banner states when truncated).',
    attention: [
      'Trust calibration: "shows exactly what the next clone produces" is a strong promise — does the presentation back it up?',
      'Per-line rows show dots → fake without the surrounding code line — is that enough context to review a change?',
    ],
  },
  {
    file: 'letheignore-editor',
    title: 'Analysis ignore (.letheignore)',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'Glob patterns for files the analysis should skip (vendored deps, lockfiles, generated code) to cut suggestion noise. Chip input: Enter adds a pattern, save persists. This scopes the ANALYSIS only — not the clone-time anonymization.',
    attention: [
      'The analysis-only scope is stated in one hint line — is the distinction from the allowlist (next page) clear enough?',
      'Chip editing affordances: discoverability of "type and press Enter".',
    ],
  },
  {
    file: 'allowlist-editor',
    title: 'Allowlist editor',
    route: '/repos/:id (Mapping)',
    role: 'admin',
    intent:
      'Values that must NEVER be anonymized (e.g. public-facing domains), edited as chips inside the Anonymization config card. Unlike the analysis-ignore (which skips files during analysis), the allowlist exempts specific values at clone time.',
    attention: [
      'Ignore-files vs allowlist-values: two adjacent editors with similar chips but different semantics — confusable?',
      'No validation hint on entry shape (domain? IP? glob?) — what does a wrong entry do?',
    ],
  },
  {
    file: 'push-review-hold',
    title: 'Push review — held push with revealed diff',
    route: '/repos/:id (Push review)',
    role: 'admin',
    intent:
      'The push-side gate: while a repository\'s maturity is LOW, developer pushes are held instead of forwarded. The expanded row reveals the diff BOTH ways — the pushed fake values and the real values Lethe will write upstream, in clear — because the reviewer is gating a deanonymization and must see exactly what leaves the gateway. Approve forwards; Reject discards without touching the upstream.',
    attention: [
      'This is the one surface that deliberately shows real values in clear (inverse of every masked clone-side preview) — is the inversion signposted strongly enough?',
      'The fake → real two-column line layout: readable as a diff? The +/- prefixes follow git convention.',
      'The amber "nothing has reached the upstream yet" caveat is the safety guarantee — prominent enough?',
    ],
  },
  {
    file: 'push-review-approved',
    title: 'Push review — push approved',
    route: '/repos/:id (Push review)',
    role: 'admin',
    intent:
      'After approving: the held push has been replayed to the real upstream server-side, the row leaves the queue, a success line confirms "Push forwarded · upstream updated", and the empty queue state explains what the queue is for.',
    attention: [
      'Is the success confirmation proportionate to the gravity of the action (a deanonymized write to the upstream)?',
      'The maturity badge stays LOW after an approval — does the screen explain how a repo eventually graduates to HIGH?',
    ],
  },
  {
    file: 'tokens',
    title: 'Tokens',
    route: '/tokens',
    role: 'admin',
    intent:
      'Personal access tokens used by git clients to clone/push through the gateway. The admin view lists all organization tokens with owners; metadata only — a secret is never re-displayed after creation.',
    attention: [
      'Owner / name / scopes / created hierarchy: can an admin audit stale tokens quickly?',
      'Revocation affordances and their confirmation weight.',
    ],
  },
  {
    file: 'token-create',
    title: 'Create token',
    route: '/tokens (modal)',
    role: 'admin',
    intent:
      'Token creation: a name plus clone/push scopes. The scopes bound what the token can do on git endpoints.',
    attention: [
      'Scope checkboxes: is the clone vs push distinction (read vs write through the gateway) explained?',
      'Naming guidance: nothing suggests a convention (device, purpose) — should it?',
    ],
  },
  {
    file: 'token-secret',
    title: 'Token secret (shown once)',
    route: '/tokens (modal)',
    role: 'admin',
    intent:
      'The freshly created token secret, displayed exactly once with a copy action. After dismissal it is irrecoverable — only metadata remains.',
    attention: [
      'Shown-once gravity: does the layout make "you will not see this again" unmissable?',
      'Copy-button feedback and what "Done" implies (the secret disappears).',
    ],
  },
  {
    file: 'grants',
    title: 'Grants matrix',
    route: '/grants',
    role: 'admin',
    intent:
      'The member-by-repository access matrix: each cell holds the permission (read / write / none) of one member on one repository. This is the authorization source of truth for git operations through the gateway.',
    attention: [
      'Matrix scalability: rows × columns growth, and how a dense matrix stays scannable.',
      'Cell affordance: is it obvious cells are interactive and what cycling a cell does?',
    ],
  },
  {
    file: 'members',
    title: 'Members',
    route: '/users',
    role: 'admin',
    intent:
      'The organization roster: email, role (admin / member), creation date. Entry point to invite members and to each member detail page.',
    attention: [
      'Role visibility: are admins distinguishable at a glance?',
      'Is "Invite member" the right primary action for this page?',
    ],
  },
  {
    file: 'member-invite',
    title: 'Invite member (modal)',
    route: '/users (modal)',
    role: 'admin',
    intent:
      'The modal variant of the invite flow on the Members list: email plus role without leaving the page.',
    attention: [
      'Modal vs the dedicated /users/new route (earlier page): two paths to the same action — intentional redundancy or drift?',
    ],
  },
  {
    file: 'member-detail',
    title: 'Member detail',
    route: '/users/:id',
    role: 'admin',
    intent:
      "One member's profile: identity, role management (promote/demote), their tokens, their grants, and removal from the organization. Guards prevent demoting or removing the last admin.",
    attention: [
      'Dangerous actions (role change, removal) vs informational content: is the visual separation sufficient?',
      'Do the last-admin guards surface before or only after the user attempts the action?',
    ],
  },
  {
    file: 'audit',
    title: 'Audit log',
    route: '/audit',
    role: 'admin',
    intent:
      'The append-only event trail: every management action (creates, deletes, logins, mapping reveals, push decisions) and git data-plane event, with actor, action, target, result, and a management/git plane chip. Filterable by action.',
    attention: [
      'Event row scannability: actor → action → target reading order.',
      'Plane chips (management vs git): is the distinction meaningful to an operator?',
    ],
  },
  {
    file: 'settings',
    title: 'Settings',
    route: '/settings',
    role: 'admin',
    intent:
      'Organization-level configuration: identity/name, default anonymization patterns inherited by repositories, and instance-level facts. Repo-level overrides detach from these defaults.',
    attention: [
      'Is the inheritance relationship (org defaults → repo overrides) explained from THIS side too?',
    ],
  },
  {
    file: 'account',
    title: 'Account (admin)',
    route: '/account',
    role: 'admin',
    intent:
      "Self-service for the signed-in user: their identity, their personal tokens, and ready-to-paste git clone commands for repositories they can access (with a placeholder token, never a real secret).",
    attention: [
      'The clone-command block is the bridge from console to terminal — is it copy-paste safe and self-explanatory?',
      'The <your-token> placeholder: will users understand how to substitute it?',
    ],
  },
  {
    file: 'member-dashboard',
    title: 'Dashboard (member)',
    route: '/',
    role: 'member',
    intent:
      'The role-adapted dashboard for a regular member: the same layout with management affordances absent (no Audit nav, no create actions). Members orient on what they can access.',
    attention: [
      'Role adaptation by hiding: does the page still feel complete for a member, or visibly amputated?',
    ],
  },
  {
    file: 'member-repos',
    title: 'Repositories (member)',
    route: '/repos',
    role: 'member',
    intent:
      'The repositories list as a member sees it: browsable, but without the create affordance; row actions reflect read-only management access.',
    attention: [
      'Should a member see ALL repositories or only granted ones? Whatever the policy, is it legible here?',
    ],
  },
  {
    file: 'member-account',
    title: 'Account (member)',
    route: '/account',
    role: 'member',
    intent:
      "The member's primary self-service surface: their tokens and the clone commands for repositories they were granted — for most members, the main reason to open the console at all.",
    attention: [
      'If this is the member\'s home base, does it deserve to be their landing page instead of the dashboard?',
    ],
  },
]

// ---------------------------------------------------------------------------
// Strict both-way validation: manifest <-> directory.
// ---------------------------------------------------------------------------

const pngs = readdirSync(SHOTS_DIR)
  .filter((f) => f.endsWith('.png'))
  .map((f) => f.replace(/\.png$/, ''))
  .sort()

const manifestFiles = MANIFEST.map((m) => m.file)
const manifestSet = new Set(manifestFiles)

if (manifestSet.size !== manifestFiles.length) {
  console.error('ux-pack: duplicate manifest entries detected')
  process.exit(1)
}

const missing = manifestFiles.filter((f) => !existsSync(join(SHOTS_DIR, `${f}.png`)))
if (missing.length > 0) {
  console.error('ux-pack: manifest entries with NO screenshot on disk:')
  for (const f of missing) console.error(`  - ${f}.png`)
  process.exit(1)
}

const unlisted = pngs.filter((f) => !manifestSet.has(f))
if (unlisted.length > 0) {
  console.error('ux-pack: screenshots on disk NOT covered by the manifest (add entries):')
  for (const f of unlisted) console.error(`  - ${f}.png`)
  process.exit(1)
}

// ---------------------------------------------------------------------------
// HTML contact sheet.
// ---------------------------------------------------------------------------

function esc(s) {
  return s.replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;')
}

// Neutral product preamble for a reviewer who knows nothing about Lethe.
const PREAMBLE = `
  <section class="page preamble">
    <h1>Lethe console — UX review pack</h1>
    <p class="meta">Generated ${esc(DATE)} · ${MANIFEST.length} screens · 1440×900 viewport</p>

    <h2>What Lethe is</h2>
    <p>
      Lethe is a self-hosted Git gateway that anonymizes infrastructure identifiers
      — FQDNs, IP addresses, Kubernetes namespaces, hostnames — in source code when
      a repository is cloned, and deanonymizes them when code is pushed back. The
      purpose: code can be shared with LLM tooling without exposing internal
      architecture. The real-to-fake mapping table lives only on the gateway
      server; it never reaches the machine that talks to the LLM.
    </p>

    <h2>The core admin workflow</h2>
    <p>
      An administrator inspects a repository (&ldquo;Suggest mapping&rdquo;), reviews the
      proposed real&rarr;fake mappings — grouped by category and tiered by confidence —
      and freezes the approved ones into the mapping table. Clones are anonymized by
      applying that table; nothing is anonymized until it is frozen. Pushes are
      deanonymized on the way back, and on low-maturity repositories they are HELD
      for an admin to review the revealed fake/real diff and approve (forward
      upstream) or reject (discard).
    </p>

    <h2>The two roles</h2>
    <p>
      <strong>Admin</strong>: the full console — repositories, members, tokens, the
      grants matrix, the audit log, mapping review, push review.
      <strong>Member</strong>: self-service — dashboard, the repositories they can
      access, their account and clone commands.
    </p>

    <h2>What is asked of you</h2>
    <p>
      Challenge the information architecture, visual hierarchy, flow clarity,
      consistency, affordances, and empty/error-state handling. Each following page
      states the screen&rsquo;s INTENT and specific points of attention. The intent
      descriptions express what the screen is <em>meant</em> to do — they are not
      claims that it succeeds. Harsh, specific critique is welcome and expected.
    </p>
  </section>
`

function screenPage(entry) {
  const bullets = entry.attention.map((a) => `<li>${esc(a)}</li>`).join('\n')
  return `
  <section class="page">
    <h2>${esc(entry.title)}</h2>
    <p class="meta">
      <code>${esc(entry.route)}</code> — role: ${esc(entry.role)} —
      <code>${esc(entry.file)}.png</code>
    </p>
    <p class="intent">${esc(entry.intent)}</p>
    <p class="attention-title">Points of attention</p>
    <ul class="attention">${bullets}</ul>
    <img src="../public/screenshots/${esc(entry.file)}.png" alt="${esc(entry.title)}" />
  </section>
`
}

const html = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<title>Lethe UX review pack — ${esc(DATE)}</title>
<style>
  * { box-sizing: border-box; }
  body {
    margin: 0;
    font-family: -apple-system, "Segoe UI", Roboto, Helvetica, Arial, sans-serif;
    color: #1a202c;
  }
  .page {
    page-break-after: always;
    padding: 24px 32px;
  }
  h1 { font-size: 28px; margin: 0 0 4px; }
  h2 { font-size: 20px; margin: 0 0 4px; }
  .preamble h2 { margin-top: 18px; }
  .preamble p { font-size: 13px; line-height: 1.55; margin: 6px 0; max-width: 70ch; }
  .meta { font-size: 11px; color: #64748b; margin: 0 0 8px; }
  .meta code { font-family: "SF Mono", Menlo, Consolas, monospace; font-size: 11px; }
  .intent { font-size: 12px; line-height: 1.5; margin: 0 0 6px; max-width: 90ch; }
  .attention-title { font-size: 11px; font-weight: 600; text-transform: uppercase;
    letter-spacing: 0.04em; color: #b45309; margin: 6px 0 2px; }
  .attention { margin: 0 0 10px; padding-left: 18px; }
  .attention li { font-size: 11.5px; line-height: 1.45; margin: 2px 0; max-width: 90ch; }
  img {
    max-width: 100%;
    max-height: 430px;
    object-fit: contain;
    object-position: left top;
    border: 1px solid #cbd5e1;
    border-radius: 4px;
    display: block;
  }
</style>
</head>
<body>
${PREAMBLE}
${MANIFEST.map(screenPage).join('\n')}
</body>
</html>
`

// ---------------------------------------------------------------------------
// Render to PDF via the bundled chromium.
// ---------------------------------------------------------------------------

mkdirSync(OUT_DIR, { recursive: true })
const TMP_HTML = join(OUT_DIR, '.ux-pack.tmp.html')
const OUT_PDF = join(OUT_DIR, `lethe-ux-pack-${DATE}.pdf`)

writeFileSync(TMP_HTML, html, { encoding: 'utf8' })

const browser = await chromium.launch()
try {
  const page = await browser.newPage()
  await page.goto(`file://${TMP_HTML}`)
  // Wait until every screenshot has actually decoded (file:// images load
  // asynchronously; an unloaded image would render as an empty box in the PDF).
  await page.waitForFunction(() =>
    Array.from(document.images).every((img) => img.complete && img.naturalWidth > 0),
  )
  await page.pdf({
    path: OUT_PDF,
    format: 'A4',
    landscape: true,
    printBackground: true,
  })
} finally {
  await browser.close()
  rmSync(TMP_HTML, { force: true })
}

console.log(`ux-pack: wrote ${OUT_PDF} (${MANIFEST.length} screens + preamble)`)
