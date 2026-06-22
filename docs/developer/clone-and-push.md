<!-- generated-by: gsd-doc-writer -->
# Clone & Push

Your Git workflow through Lethe is the standard one — `git clone`, edit, commit, `git push`. Three things are different from a direct remote, and this page covers all of them:

1. Your working copy contains **fake values** for everything your admin froze.
2. Your pushes are **deanonymized server-side** before reaching the real upstream.
3. Depending on the repository's trust maturity, a push may be **held for admin review** before it forwards.

## The round-trip at a glance

```
┌──────────────┐  clone (fake values)   ┌────────────────┐  fetch (real values)  ┌──────────────┐
│  Your machine │ ◄───────────────────── │  Lethe gateway │ ◄──────────────────── │ Real upstream │
│  (+ LLM       │  push (fake values)    │  frozen mapping│  push (real values,   │  (canonical,  │
│   tooling)    │ ─────────────────────► │  table         │   maybe after review) │  real values) │
└──────────────┘                        └────────────────┘ ─────────────────────►└──────────────┘
```

1. **Clone** — the gateway rebuilds the repository's history with every *frozen* real value replaced by its fake, in file contents and commit messages alike, and serves you that anonymized history.
2. **Edit and commit** — you work entirely with the fake values. They are syntactically valid and deterministic, so builds, linters, and tests behave normally.
3. **Push** — the gateway receives your commits, reverses the same frozen table (fake → real), and forwards the restored commits upstream — immediately, or after an admin approves the push.

The upstream only ever stores real values. Your machine only ever holds fakes (for frozen values). The table connecting the two never leaves the gateway.

## Cloning

Copy the exact command from your **Account** page ([where to find it](/developer/getting-started#your-first-clone)):

::: code-group

```bash [Credential helper (recommended)]
git config --global credential.helper store   # or osxkeychain / libsecret
git clone http://<gateway-host>/<org-slug>/<repo-path>
# Username: <org-slug>
# Password: lethe_...   (your PAT — prompted once, then stored)
```

```bash [Token in the URL (quick, avoid in shared shells)]
git clone http://<org-slug>:<your-token>@<gateway-host>/<org-slug>/<repo-path>
```

:::

::: warning Always clone fresh — never re-point an existing clone
The anonymized repository is a **parallel history**: rewriting content changes every object ID, so its commits do not share hashes with the real upstream. Running `git remote set-url` on an existing clone of the real repository and then fetching through Lethe gives you two unrelated histories, not an anonymized view. To work through Lethe, clone through Lethe.
:::

## Working with anonymized code

The fake values in your working copy are not placeholders — they are plausible, structurally correct identifiers that the gateway tracks [deterministically and bijectively](/guide/concepts#determinism-bijection-plausibility): the same real value always maps to the same fake, everywhere it appears, in every file, across every clone of the repository.

Treat them as real infrastructure while you work. A few rules keep the round-trip clean:

- **Reuse the fakes freely.** Copy a fake hostname into a new file, reference a fake namespace in a new manifest — every occurrence of a frozen fake is restored to its real value on push, wherever it appears.
- **Never invent your own fake values.** A fake the gateway did not mint is not in the table; it would land upstream as that literal string.
- **New infrastructure identifiers go in as their real values.** The reverse sweep only substitutes known fakes, so a genuinely new value passes through to the upstream unchanged — which is correct, since the upstream stores real values. Then tell your admin: until they analyze and freeze the new value, it will appear in clear in everyone's clones.
- **Don't try to translate fakes back yourself.** The mapping lives only on the gateway. Just push — the substitution is reversed losslessly server-side.

::: warning The coverage is the frozen table — verify before you share
Only frozen values are substituted. Anything your admin has not frozen — a newly added FQDN, an identifier the analysis missed — sits in your working copy **in clear**. If you are about to paste a file into an LLM tool and you are unsure about coverage, ask your admin what has been frozen for this repository.
:::

## Pushing changes

Push exactly as you would to any other remote:

```bash
git push origin main
```

Server-side, the gateway deanonymizes your commits with the frozen table and then decides — based on the repository's [push trust](/guide/concepts#push-review) — whether to forward immediately or hold for review.

### When your push goes straight through

On a repository at **HIGH** trust, the deanonymized push is forwarded to the upstream transparently. Your `git push` succeeds with normal Git output. Done.

### When your push is held for review

On a repository at **LOW** trust — including **every newly registered repository** — the push is held. Your `git push` is rejected with output like:

```
remote: lethe: push held for review — approve in the console
To http://<gateway-host>/<org-slug>/<repo-path>
 ! [remote rejected] main -> main (pre-receive hook declined)
error: failed to push some refs to '...'
```

This looks like a failure, but **your push is not lost**:

- The gateway captured your push server-side, including the exact deanonymized changes that would land upstream. The upstream is untouched.
- An admin reviews the change — fake and real values side by side — in the console's Push review tab.
- **Approved** → the gateway forwards your held push to the upstream automatically. **You do not push again.** Run `git pull` a little later to resynchronize; the gateway refreshes its anonymized view from the upstream on a short cycle.
- **Rejected** → the captured push is discarded server-side and the upstream stays untouched. Your local commits are intact — talk to your admin about why, revise, and push again.

Note that a held push makes `git push` exit non-zero — relevant if you push from scripts or CI.

Repositories earn HIGH trust through a verified mapping table plus a track record of clean, approved pushes; any new freeze drops them back to holding. You cannot query a repository's trust level yourself — your first push tells you, or your admin can. See [Push review](/guide/concepts#push-review) for the exact rules.

## Troubleshooting

| Symptom | Meaning | What to do |
|---|---|---|
| `401` / authentication prompt loops | Missing, mistyped, expired, or revoked PAT. The gateway returns the same generic 401 in all of these cases. | Check the token starts with `lethe_` and goes in the **password** slot. If it may be expired or revoked, get a new one ([Getting Started](/developer/getting-started#get-a-personal-access-token)). |
| `403` with body `forbidden` | You have no grant on this repository, or you pushed with a read-only grant. | Ask your admin for a grant (or a `write` grant for pushing) — see [Grants](/admin/grants). |
| `404` | Wrong repository path, or the repository belongs to another organization. | Copy the clone command from your Account page rather than typing it. |
| `remote: lethe: push held for review — approve in the console` | Push review — not an error. | See [above](#when-your-push-is-held-for-review). Wait for your admin. |
| `remote: lethe: too many held pushes — review pending pushes in the console` | The repository already has the maximum number of pushes waiting for review; this one was rejected without being captured. | Ask your admin to approve or reject the pending pushes, then push again. |
| `remote: lethe: push disabled` (503) | This gateway deployment has pushing disabled. | Contact your admin. |
| `remote: lethe: missing client identity header ...` (401) | The deployment expects a reverse proxy to inject a client identity header, and your request reached the gateway without it. | Deployment issue — contact your admin. |

## Summary

| Step | Command | What happens |
|---|---|---|
| Clone | `git clone http://<org-slug>:<your-token>@<gateway-host>/<org-slug>/<repo-path>` | Frozen real values → fakes. Your disk holds the anonymized history. |
| Work | edit, commit as normal | You work with fakes; reuse them freely, add new identifiers as real values. |
| Push | `git push` | Fakes → real values server-side; forwarded upstream — immediately, or after admin approval. |
| Held push | (push reports the hold) | Captured server-side, upstream untouched; forwards on approval with no re-push needed. |
