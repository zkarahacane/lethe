<!-- generated-by: gsd-doc-writer -->
# Core Concepts

This page defines the terms used throughout the documentation.

| Term | Meaning |
|------|---------|
| **Mapping table** | The frozen set of real↔fake pairs for a repository. The sole source of anonymization. |
| **Suggestions** | Candidate identifiers produced by analyzing the upstream repository, awaiting admin review. |
| **Freeze** | The action that locks reviewed pairs into the mapping table. |
| **Push review** | The hold→approve workflow that gates pushes to the real upstream. |
| **Tenant** | An isolated organization: its own repos, members, tokens, mappings, audit log. |
| **Admin / member** | The two tenant roles. Admins manage; members use. |
| **PAT** | Personal access token — the credential for the git plane. |
| **Session** | Browser login — the credential for the console. |
| **Git plane / management plane** | The two listeners: git smart HTTP traffic vs console + REST API. |

## The mapping table

The mapping table stores the frozen real↔fake associations for a repository. It is the **single source of anonymization**: on clone, the gateway substitutes every occurrence of every frozen real value with its fake; on push, it reverses the same table.

It is also the **most sensitive artifact in the system** — anyone holding it can deanonymize the code:

- The mapping lives exclusively on the Lethe gateway server.
- In multi-tenant mode it is stored in Postgres; in single-tenant mode in a local file-based store (bbolt).
- **It is never sent to the developer's machine** — not in cloned content, not in API responses to developers, not in any outbound connection.

Admins inspect a repository's table in the console's Mapping tab. Fake values are shown; real values stay masked and each reveal is an explicit, audited action.

![Repository mapping tab](/screenshots/mapping-tab.png)

## Nothing is anonymized until you freeze it

::: warning Unfrozen values pass through in clear
There is no runtime detection on the clone path. A value absent from the frozen mapping table — even an obvious internal FQDN — is served to the developer **unchanged**. This is a deliberate design decision: substitutions are human-curated, deterministic, and auditable, never guessed in flight.

The corollary: **run the analyze → review → freeze workflow before pointing developers at a repository**, and use the whole-repo preview to confirm the result.
:::

## Suggestions

Suggestions are how the table gets built. From the repository's Mapping tab, an admin runs **Analyze**: the gateway scans the real upstream content and produces candidate identifiers across categories — FQDNs, IPv4 addresses, Kubernetes namespaces, hostnames, and organization-specific terms.

Each candidate carries:

- a proposed **fake** value, generated deterministically,
- a **confidence tier** — high, medium, or low. Low-confidence candidates arrive **unchecked** by default so weak signals never slip into the table silently,
- a **why** explanation of the signal behind it.

The review panel groups candidates by category and offers a confidence filter, a free-text value filter, a "show only unchecked" toggle, and bulk check/uncheck over the currently visible rows. Each candidate row carries its own approval toggle, so a single value inside a family can be left out while the rest is frozen.

![Reviewing suggestions](/screenshots/suggest-populated.png)

## Freeze

Freezing locks the checked pairs into the mapping table. Key properties:

- **Locked, not editable** — a frozen pair cannot be silently overwritten. Re-freezing the same pair is a harmless no-op; attempting to freeze a *different* fake for an already-frozen value is refused.
- **Multi-segment consistency** — when a suggestion decomposes a compound identifier (such as an FQDN) into segments, freezing it also freezes the organization **root** segment (in every detected casing), so the root is substituted everywhere it appears — inside other identifiers too. Generic tail segments never get their own repo-wide row, protecting unrelated identifiers from substring corruption; the full compound is still covered by its own row.
- **Verified round-trip** — at freeze time the gateway proves that anonymizing and then deanonymizing with the just-frozen table is byte-identical. This proof also feeds the [push trust](#push-review) signals.
- **Immediate effect** — freezing invalidates the cached anonymized repository; the next clone is rebuilt with the updated table.

## Determinism, bijection, plausibility

Three properties make the substitution safe for real development workflows:

**Deterministic** — the same real value always maps to the same fake. Clone twice, get identical substitutions.

**Bijective** — the mapping is one-to-one in both directions: every real value has exactly one fake, every fake exactly one real. No collisions, no ambiguity on the return path. Together with determinism, this guarantees a **lossless round-trip**: `real → anonymize → edit → deanonymize → real`.

**Plausible** — fakes look like legitimate infrastructure, not placeholders:

| Category | Real value | Anonymized value |
|----------|-----------|-----------------|
| FQDN | `app.prod.company.internal` | `atlas.north.horizon.local` |
| Private IP | `10.42.3.15` | `10.91.7.22` |
| Kubernetes namespace | `payment-service-prod` | `river-cascade-staging` |
| Hostname | `worker-node-03.dc2` | `maple-leaf-07.zone4` |

::: tip Why not UUIDs?
A UUID in place of a hostname is immediately suspicious — it signals redaction, and an LLM reasons poorly about it. `maple-leaf-07.zone4` looks like a real hostname; the LLM treats it as one and produces useful output. When the developer pushes, it maps back losslessly.
:::

::: info Additional correctness properties
- **Longest-match-first** — when frozen values overlap in the text, the longest match wins, preventing partial-token corruption.
- **Binary-file gate** — binary content passes through unchanged. Lethe only rewrites text.
- **Oversize guard** — text blobs above the size limit pass through unchanged rather than aborting a clone; pass-through mints no mappings, so round-trip safety holds.
:::

## Preview

Before relying on a table, admins can verify what developers will actually see:

- **Dry-run** — paste a snippet in the Mapping tab and see it rendered through the current frozen table.
- **Whole-repo preview** — browse the anonymized rendering of the entire repository, file by file, exactly as a clone would deliver it.

![Whole-repo preview](/screenshots/repo-preview-populated.png)

## Push review

Pushes are where mistakes would reach the real upstream, so the gateway gates them by **push trust** (multi-tenant deployments). A repository is at one of two levels, recomputed from raw signals on every push:

- **LOW** — every push is **held**: the developer's `git push` reports the hold (the upstream is untouched), and the push waits in the console's Push review tab for an admin to **approve** (forwarded upstream) or **reject** (discarded).
- **HIGH** — pushes are deanonymized and forwarded transparently.

A repository reaches HIGH only when **all** of the following hold:

1. the mapping table is non-empty,
2. the freeze-time round-trip proof has passed, and not been invalidated by a later freeze,
3. a configurable number of clean, approved pushes have landed (default `3`, tunable via `LETHE_PUSH_TRUST_THRESHOLD`),
4. at least one clean push has landed **after** the most recent freeze — any new freeze drops the repo back to holding until a fresh push is approved.

Every new repository therefore starts with all pushes held — the fail-safe direction.

![A held push awaiting review](/screenshots/push-review-hold.png)

## Tenants and roles

In multi-tenant mode, a **tenant** is an isolated organization: its repositories, members, tokens, grants, mapping tables, and audit log are scoped to it and invisible to other tenants.

- **Admin** — manages repositories, members, grants, tokens, suggestions, freezes, push review, and settings for the tenant.
- **Member** — browses the tenant's repositories, views their own account and token metadata, and clones/pushes the repositories they hold grants on. Token creation and revocation are admin-only.

Users are identified globally by email and can belong to several tenants with different roles; the console provides an active-tenant switcher.

## Git plane vs management plane

Lethe exposes two separate listeners with separate credentials:

| Plane | Listener | Traffic | Authentication |
|-------|----------|---------|----------------|
| **Git plane** | `LETHE_LISTEN_ADDR` (default `:8080`) | `git clone`, `git push`, `/readyz` | **PAT only** — session cookies are structurally never honored on git endpoints |
| **Management plane** | `LETHE_API_ADDR` (default `:8081`) | Embedded console SPA + REST API (`/api/v1/*`) | Console **session** (cookie + CSRF) or a **PAT** for API automation |

This split means a stolen browser session can never move git content, and developers never need console credentials to clone.

## Single-tenant vs multi-tenant

The deployment mode is controlled by the `LETHE_MULTI_TENANT` environment variable.

| | Single-tenant | Multi-tenant |
|-|--------------|-------------|
| **Repo registry** | `repos.yaml` file (path → upstream URL) | Postgres, managed via console / `lethe-admin` |
| **Mapping store** | File-based (bbolt) — opt in with `LETHE_MAPPING_BACKEND=bolt`; the default is `postgres` in both modes | Postgres (`LETHE_MAPPING_BACKEND=postgres`, required) |
| **Admin console & REST API** | Not available | Embedded Vue 3 SPA on `LETHE_API_ADDR` |
| **Suggestions & freeze** | CLI-driven | Console-driven (SuggestionPanel) |
| **Push review** | Not available (pushes forward directly) | Hold→approve, maturity-gated |
| **Use case** | Single team, minimal setup | Multiple teams, centralized management |

::: info This documentation covers multi-tenant mode
The [admin docs](/admin/overview) and [operator guides](/operators/installation) assume `LETHE_MULTI_TENANT=1` with a Postgres backend.
:::

## What Lethe does NOT do

Lethe has a narrow scope by design. Do not use it as a replacement for:

| Tool | What it does | Why Lethe doesn't |
|------|-------------|------------------|
| [gitleaks](https://github.com/gitleaks/gitleaks) | Detects secrets and credentials in code | Lethe substitutes infra identifiers, it does not hunt secrets |
| [git-crypt](https://github.com/AGWA/git-crypt) | Encrypts files stored in the repo | Lethe substitutes values in transit, it does not encrypt |
| [Presidio](https://github.com/microsoft/presidio) | Anonymizes PII (names, emails, phone numbers) | Lethe targets infrastructure topology, not personal data |
| `.cursorignore` / `.gitignore` | Excludes files from AI tools or version control | Lethe rewrites content, it does not exclude files |

Lethe also does **not** parse language ASTs. It operates at the text level: each textual occurrence of a frozen value is matched independently, with no semantic understanding of the surrounding code.
