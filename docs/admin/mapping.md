<!-- generated-by: gsd-doc-writer -->
# Mapping & suggestions

The **Mapping tab** of a repository's detail page is the heart of Lethe. The frozen mapping table built here is the **single source of anonymization**: on clone the gateway substitutes exactly the values in this table, on push it reverses exactly the same table. There is no runtime detection on the clone path.

::: warning Nothing is anonymized until you freeze it
A value that is not in the frozen table — even an obvious internal FQDN — is served to developers **unchanged**. Run the analyze → review → freeze workflow below before pointing anyone at a repository, and confirm the result with the [whole-repo preview](#whole-repo-preview).
:::

**Founding principle:** the real↔fake table lives exclusively on the gateway. It is never sent to a developer's machine, and the console masks real values by default — every reveal is an explicit, audited action. See [Core concepts](/guide/concepts#the-mapping-table).

![The Mapping tab](/screenshots/mapping-tab.png)

---

## The curation workflow

Three steps, all on the Mapping tab, all admin-only: **Analyze → Review → Freeze**.

### Step 1 — Analyze

In the **Suggestions** card, click **Suggest mapping** (or **Re-analyze repo** on later runs).

The gateway checks out an ephemeral work tree of the **real upstream's HEAD** — from the same mirror the gateway clones from — and scans every tracked file. The scan produces candidate identifiers across categories:

| Category | What it detects |
|---|---|
| `term` | Organization-specific terms — names that fingerprint your org (product names, internal project words) |
| `fqdn` | Fully-qualified domain names |
| `namespace` | Kubernetes-style namespaces |
| `hostname` | Host names |
| `ipv4` | Private IPv4 addresses |

Each candidate arrives with a deterministically generated **fake value** — minted by the same HMAC-seeded engine the gateway uses, so what you approve is exactly what a clone will produce — plus weighted signals: **frequency** (occurrence count) and **file spread** (distinct files). These drive a three-tier **confidence**: `Confident` (high), `Likely` (medium), `Unclear` (low). **Low-confidence candidates arrive unchecked** so weak signals never slip into the table silently.

Files matching the repository's [analysis-ignore patterns](#analysis-ignore-letheignore) are skipped, and values on the [allowlist](#anonymization-configuration) are never proposed.

The analysis auto-drops ecosystem noise so the queue stays reviewable: public package/framework namespaces (`Microsoft.*`, `System.*`, `Azure.*`, `Newtonsoft.*`, `Serilog.*`, npm scopes, JVM groups, …), public cloud endpoints (`*.azure.net`, `*.azurecr.io`, `*.amazonaws.com`, …), Azure CAF resource abbreviations (`rg`, `vnet`, `snet`, `nsg`, …), language keywords, and dictionary words are never suggested — they carry no organization fingerprint. Azure Bicep files (`.bicep`) are scanned as infrastructure-as-code.

Two error states to know:

- **"Repo not yet mirrored — clone it through the gateway first"** — the upstream has never been mirrored and cannot be fetched; route the repository through the gateway once (or fix upstream connectivity) and retry.
- **Upstream unavailable** — the gateway could not reach the upstream; retry when it is reachable.

![Analyze failed — upstream unavailable](/screenshots/suggest-error.png)

An analysis of a repository with nothing new to suggest shows an honest empty state:

![No new entities suggested](/screenshots/suggest-empty.png)

### Step 2 — Review

![Suggestions after an analysis](/screenshots/suggest-populated.png)

The suggestion panel is built for review at volume:

- **Per-row approval** — each candidate row carries its **own** toggle. You can untoggle a single value inside a family and freeze the rest; unchecking the *last* row of an entity unselects the entity, and checking any row selects it again.
- **Grouped by category** — `Term`, `FQDN`, `Namespace`, `IP` — each group collapsible, with a count and a **select-all** toggle that sets every row in the (filtered) group.
- **Filter bar** — a segmented confidence filter (`Confident` / `Likely` / `Unclear`), a **Show only unchecked** toggle, and a free-text **value filter**.
- **Bulk actions** — **Check all shown** / **Uncheck all shown** set every row over the currently *filtered* set, so you can, say, filter to `Confident` FQDNs and approve them in one click.

![Bulk controls over the filtered set](/screenshots/suggest-bulk.png)

Each candidate row shows the real value, an arrow, and the **fake value that will replace it**, plus its confidence badge and `freq` / `files` stats:

![A candidate row: real value → proposed fake](/screenshots/suggestion-panel.png)

A persistent count line reports how many low-signal candidates arrived unchecked by default.

::: info Real values on screen
The review panel necessarily paints real infrastructure values — that is what you are reviewing. The entire panel renders only for admins; members never see it. Be mindful when screen-sharing.
:::

### Step 3 — Freeze

Click **Approve & Freeze selected**, then confirm the inline summary — *"Freeze N mappings across M groups?"*. Nothing is frozen until this confirmation.

![Freezing approved suggestions](/screenshots/suggest-freeze.png)

The result line reports **frozen** (newly written), **skipped** (already present — idempotent no-ops), and **refused** counts. Freeze semantics, all enforced server-side:

- **Locked, not editable.** Re-freezing an identical pair is a harmless no-op. Freezing a *different* fake for an already-mapped value is refused with a conflict error — re-analyze and review instead.
- **Bijection enforced.** Every real value has exactly one fake and vice versa; collisions are rejected before anything is written.
- **Ecosystem guard.** Rows that are ecosystem/framework terms, public-infrastructure host labels, or language keywords are refused (the `refused` count) even if checked — they would break builds without protecting anything. The rest of the batch still freezes.
- **Multi-segment decomposition.** Freezing a compound identifier (e.g. an FQDN containing your org root) also freezes the organization **root** as its own row — in every detected `UPPER`/`Title` casing — so the root is substituted everywhere it appears, inside other identifiers too. Bare rows are emitted **only for the organization root, never for tail segments**: a repo-wide row for a generic tail (say `identity`) would corrupt unrelated identifiers that merely contain that word. The compound row still covers the full detected identifier. Very short roots (under 4 characters) are deliberately not emitted as bare rows either, for the same reason.
- **Immediate effect.** A successful freeze invalidates the cached anonymized repository; the next clone is rebuilt from the updated table.
- **Round-trip proof.** At freeze time the gateway proves that anonymize→deanonymize over the just-frozen table is byte-identical. This proof is one of the signals behind [push trust](/admin/push-review#push-trust-maturity).

The freeze is audited as `mapping.suggest.approved`; the analysis itself as `mapping.suggest`.

---

## The frozen table — Mapping entries

The **Mapping entries** card lists every frozen pair for this repository: category, original, fake.

![Frozen mapping entries](/screenshots/repo-mapping.png)

::: warning Originals are masked by default
Every original renders as `••••••••` — the wire format carries no original at all. Admins can reveal a single row with the eye button; each reveal calls a dedicated endpoint and is recorded in the [audit log](/admin/audit) as `mapping.reveal`. Revealed values live only in the open page — never cached, never stored.
:::

Members never see the reveal control.

### Adding a mapping manually

The **Add mapping** form at the bottom of the Mapping entries card freezes a single hand-entered value — for the value the analyzer missed, or to pre-seed the table before the first clone. Admin-only, like every curation surface.

Three fields:

- **Original** *(required)* — the real value to anonymize.
- **Category** — `term` is the default and the right choice for operator-supplied literals (it is keyed on the exact substring, case preserved); pick `fqdn`, `ipv4`, `namespace`, or `hostname` when the value matches one of the structured shapes.
- **Fake** *(optional)* — leave it empty and the gateway mints a deterministic, category-appropriate fake with the same HMAC-seeded engine a clone uses; supply one and it is frozen **verbatim**.

A manual add goes through the **same freeze path** as the analyzer — every guard applies unchanged:

- The **ecosystem guard** refuses framework/ecosystem terms, public-infrastructure host labels, and language keywords with an inline error — manual entry cannot bypass curation.
- **Bijection** is enforced: a value already mapped to a *different* fake, or a fake already claimed by another value, is rejected with a conflict error.
- Re-adding an identical pair is an idempotent no-op — *"Already mapped."*

On success the new row appears in the Mapping entries list above, the freeze is audited as `mapping.suggest.approved`, and the next clone picks the row up immediately (the same cache invalidation as an analyzer freeze).

---

## Verifying before you grant access

Two preview surfaces let you check what developers will receive. Neither writes anything.

### Dry-run preview

![Dry-run preview](/screenshots/mapping-dryrun.png)

Paste a snippet (up to 50 lines) into the **Dry-run preview** box and click **Preview**. The gateway runs the detection patterns over the snippet with this repository's effective configuration (pattern toggles, allowlist) and returns:

- the **anonymized output** — the snippet with each detected value substituted by its deterministic fake,
- a **match list** — pattern type, masked original, and the fake, per detected value.

The dry-run is a *what-if* over a throwaway engine: it shows what detection would propose for the pasted text. Because fakes are minted deterministically with the tenant's key, the output for already-frozen values agrees with what a real clone produces. Nothing is persisted.

### Whole-repo preview

![Whole-repo preview](/screenshots/repo-preview-populated.png)

Click **Preview repo changes**. The gateway clones the real upstream into an ephemeral work tree, applies the **frozen mapping table** to every file — the exact store-driven sweep the clone path runs — and lists every changed file with per-line changes: `line N: •••••••• → fake`.

- This is **exactly what the next clone produces**, by construction.
- Originals stay masked; this surface has **no reveal affordance** at all.
- Output is bounded (200 files / 1000 occurrences); when the cap is hit, a banner reports the true totals so nothing is silently truncated.
- An empty result means the table is empty or nothing matched — *"Scan and freeze mappings first."*

::: tip The release check
Before granting the first developer access: freeze, run the whole-repo preview, and read it. If an identifier you expected to disappear is still visible, it is not in the table — analyze and freeze it.
:::

---

## Tuning the analysis

### Anonymization configuration

The **Anonymization** card at the top of the tab configures the *detection* side:

- **Pattern toggles** — `fqdn`, `ipv4`, `namespace`, `hostname` can each be disabled when a category produces too much noise for this repository.
- **Allowlist** — values that detection must never propose. Add an entry and press Enter; entries render as removable chips. Typical entries: public domains, open-source module paths, registry hostnames. Allowlisted values never appear in suggestions or dry-run matches.

![Allowlist editor](/screenshots/allowlist-editor.png)

- **Inheritance** — a repository starts as `inherited`, running on the organization-wide defaults configured in [Settings](/admin/settings#anonymization-defaults). Saving the card creates a per-repo override (`overridden` badge).

::: info Configuration gates detection, not the table
Toggles and allowlist affect what **Analyze** and the **dry-run** detect. They do not touch the frozen table: disabling a category never deletes its existing rows, and a clone keeps applying every frozen pair. To stop substituting a value you would need to remove it from the table — frozen rows are append-only by design, so curate carefully before freezing.
:::

### Analysis ignore (`.letheignore`)

![Analysis-ignore editor](/screenshots/letheignore-editor.png)

The **Analysis ignore** card holds glob patterns for files the analysis should skip — vendored dependencies, lockfiles, generated code:

```
vendor/**
**/*.lock
Dockerfile*
third_party/**
```

Patterns are chips like the allowlist; **Save** replaces the whole set and is audited as `letheignore.updated`.

::: warning This is noise reduction, not exclusion
`.letheignore` only removes files from the **analysis scan**, so they contribute no suggestion candidates. It does **not** exclude files from anonymization at clone time: the frozen table is applied to every text file in the repository regardless.
:::

---

## Substitution stats

The **Substitutions** card shows the total number of substitutions, a per-pattern breakdown, and the last clone time. Stats appear after the repository is first cloned through the gateway — use them as a sanity check that the table is actually being applied.

---

## Related pages

- [Core concepts](/guide/concepts) — the mapping table, freeze, determinism, bijection
- [Push review](/admin/push-review) — how freezes and round-trip proofs feed push trust
- [Audit log](/admin/audit) — who analyzed, froze, and revealed what, and when
