<!-- generated-by: gsd-doc-writer -->
# Push review

A push is the moment Lethe **deanonymizes**: the developer's fake values are mapped back to real ones and written to the real upstream. It is the one direction where a mapping mistake or an injected probe could reach production history — so the gateway gates pushes behind **push trust**, and holds them for human review until the repository has earned transparency.

::: info Multi-tenant only
The push gate is part of the multi-tenant build (console + Postgres). In single-tenant mode the gate is not wired and pushes forward directly after deanonymization.
:::

---

## Push trust (maturity)

Every repository is at one of exactly two trust levels:

| Level | Behavior |
|---|---|
| **LOW** | Every push is **held**: the developer's `git push` is rejected with a held notice, the upstream is untouched, and the push waits in the review queue. |
| **HIGH** | Pushes are deanonymized and forwarded transparently. |

The level is never stored — it is **recomputed from raw signals on every push** (and on every read of the badge), so it can never drift. A repository derives **HIGH** only when *all* of the following hold:

1. **The mapping table is non-empty.** Nothing is anonymized until frozen, so an empty table has nothing to trust.
2. **The round-trip proof is current.** The freeze-time anonymize→deanonymize byte-identity proof passed, and has not been invalidated by a later freeze (see [Freeze](/admin/mapping#step-3--freeze)).
3. **Enough clean pushes have landed.** At least `LETHE_PUSH_TRUST_THRESHOLD` approved clean pushes (default **3** — see [Configuration](/operators/configuration)).
4. **Freeze-quiet.** At least one clean push landed strictly *after* the most recent freeze. Any new freeze drops the repository back to holding until a fresh push is reviewed and approved — without resetting the counter.

Anything else derives **LOW**. A brand-new repository therefore starts with every push held — the fail-safe direction. If the gateway cannot read the trust state for a gated repository, the push is **refused** rather than forwarded (the gate fails closed).

The current level shows as a badge on the repository's Overview tab and at the top of the Push review tab: amber `LOW — pushes held for review`, green `HIGH — pushes flow transparently`.

---

## What the developer sees

While the repository is LOW, `git push` is rejected by the gateway with a held-for-review notice. Nothing reaches the upstream; the developer's work is captured server-side and waits for an admin decision. After an approval the upstream is updated; after a rejection the developer pushes again.

---

## Reviewing held pushes

Open the repository's detail page → **Push review** tab. The tab is admin-only: members get the same `403` the API would answer.

![A held push awaiting review](/screenshots/push-review-hold.png)

Held pushes are listed **oldest first**. Each row shows the ref summary (`refs/heads/x (oldOid → newOid)`), the pushing client's identity, when it was held, and the number of changed files. A banner above the queue states the safety guarantee: **"Held for review — nothing has reached the upstream yet."**

### The revealed fake→real diff

Expanding a push shows its diff with **both sides in clear**: each line pairs the **fake value the developer pushed** with the **real value Lethe will write upstream**.

::: warning Deliberate reveal
Everywhere else in the console, originals are masked. Here the masking is intentionally inverted: you are gating a deanonymization that is about to leave the gateway, and you must see the real values to catch a mistake or an injected probe. The diff renders only for admins, and never paints for members.
:::

The diff is honest about its own limits, with explicit banners when they apply:

- **Output cap** — *"Showing first N of M changed files (L lines in total) — approval forwards the complete push."* The diff is bounded at capture; the true totals are always reported.
- **Approximate pairing** — fake/real line pairing degraded for this push; review with extra care.
- **Multi-commit pushes** — the diff compares endpoints (tree-to-tree): content committed and then reverted inside the range does not appear. The banner states the commit count.
- A held push whose content contains **no values Lethe rewrites** says exactly that.

### Approve

**Approve & forward push** uses an inline two-step confirmation (*"Forward this push to the upstream now?"*). On approval the gateway replays the held push to the real upstream with freshly resolved credentials. Success reports **"Push forwarded · upstream updated"** and the push leaves the queue.

![After an approval](/screenshots/push-review-approved.png)

Approve failure modes — in every case the held push survives and the queue stays intact:

| Failure | Meaning | What to do |
|---|---|---|
| **Staged content changed** | The captured content no longer matches what was reviewed. | Reject it and ask the developer to push again. |
| **Upstream unavailable** | The forward attempt failed at the upstream. The push **stays held**. | Retry when the upstream is reachable. |
| **Repository busy** | The per-repo lock was not acquired. | Try again shortly. |

### Reject

**Reject push** opens a confirmation dialog stating the blast radius: the held push is discarded, the upstream is not touched, and the developer must push again. Success reports **"Push rejected · upstream left untouched"**.

---

## Reaching HIGH — and staying there

Each approved clean push increments the repository's track record. Once the [four conditions](#push-trust-maturity) hold, the repository derives HIGH and pushes flow transparently — the tab then shows *"Pushes flow transparently"* with nothing to review.

Any later **freeze** breaks freeze-quiet: the repository drops back to holding until one new push is reviewed and approved. This is deliberate — a table change is exactly the moment to re-verify what a push writes upstream.

---

## Audit trail

Every decision is attributed to the human who made it:

| Action | Result | When |
|---|---|---|
| `git.push.held` | — | The gateway holds a push (git plane) |
| `git.push.approved` | `ok` | An admin forwards a held push |
| `git.push.rejected` | `denied` | An admin discards a held push |
| `git.push.approve_failed` | `denied` | An approve attempt fails (the failure category is recorded — the attempt itself is forensically significant) |
| `git.push` | `ok` / `denied` | A transparent HIGH forward (the maturity level rides in the event detail) |

The tab links directly to the [audit log](/admin/audit) filtered on held pushes.

---

## Related pages

- [Core concepts — Push review](/guide/concepts#push-review) — the model in brief
- [Mapping & suggestions](/admin/mapping) — freezes and the round-trip proof that feed the gate
- [Configuration](/operators/configuration) — `LETHE_PUSH_TRUST_THRESHOLD`
