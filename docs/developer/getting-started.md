<!-- generated-by: gsd-doc-writer -->
# Getting Started

Lethe is a Git gateway that sits between you and the real repository. You use it through standard `git clone` and `git push` — no plugin, no wrapper, no special tooling. This page takes you from zero to your first anonymized clone.

## The mental model

When you clone through Lethe, your working copy contains **plausible fake identifiers** in place of the real infrastructure values your administrator has frozen into the repository's [mapping table](/guide/concepts#the-mapping-table):

| Real value (stays on the server) | What you see locally |
|---|---|
| `app.prod.company.internal` | `atlas.north.horizon.local` |
| `10.42.3.15` | `10.91.7.22` |
| `payment-service-prod` | `river-cascade-staging` |
| `worker-node-03.dc2` | `maple-leaf-07.zone4` |

Three facts shape everything you do through Lethe:

1. **What is anonymized is exactly what your admin froze — nothing more.** Lethe does not guess. A value that is not in the repository's frozen mapping table reaches your machine unchanged, even if it looks obviously internal. If nothing has been frozen yet, your clone is identical to the upstream. See [Nothing is anonymized until you freeze it](/guide/concepts#nothing-is-anonymized-until-you-freeze-it).
2. **The mapping never touches your machine.** The fake↔real pairs exist only on the gateway server. They are never in your clone, never in any response you receive, and you cannot reverse a fake value locally — by design.
3. **Pushes are deanonymized server-side — and may be held for review.** Your `git push` goes through the gateway, which restores the real values before forwarding upstream. Depending on the repository's trust maturity, the push may first wait for an admin to approve it. A held push is not lost — it forwards after approval. See [Clone & Push](/developer/clone-and-push).

::: warning Know what you are protected against
Before pasting files from your clone into an LLM tool, know how complete the repository's mapping table is. The substitution covers **frozen values only** — it is not a blanket scrub of everything sensitive. If you are unsure what has been frozen for a repository, ask your Lethe admin. A quick local spot-check also works: search your clone for an identifier you know is internal — it should not be there in real form.
:::

## Sign in to the console

The Lethe web console is where you find your repositories, see your access tokens, and copy clone commands.

Navigate to the console URL your administrator provided and sign in with your **email address** and **password**. Your account is created by your admin; if you don't have credentials yet, ask them.

After signing in you land on the dashboard:

![Member dashboard](/screenshots/member-dashboard.png)

## Find your repositories

The **Repositories** page lists the repositories in your organization:

![Repositories list](/screenshots/member-repos.png)

Being listed does not mean you can clone it — access is controlled by per-repository **grants**. The repositories *you* can actually clone, together with ready-to-copy clone commands, are on your **Account** page.

## Your Account page

Click **My Account** in the top bar:

![Account page](/screenshots/account.png)

The page has three sections:

| Section | What you'll find |
|---|---|
| **Identity** | Your email and role (Admin or Member). |
| **Tokens** | Your personal access tokens — name, scopes, expiry, last used. Token secrets are never shown here. |
| **Repository access** | Every repository you have been granted, its permission (`read` or `write`), and a copyable clone command. |

Your permission per repository determines what you can do:

- **read** — `git clone`, `git fetch`, `git pull`
- **write** — everything read allows, plus `git push`

## Get a Personal Access Token

A **PAT** is the credential for all Git operations against the gateway. Console sessions (browser cookies) are deliberately never accepted on Git endpoints, so you need a token even if you are signed in to the console. Lethe tokens always start with the `lethe_` prefix.

Token creation is an admin operation on the gateway:

- **If your account has the admin role** — go to **My Account** (or the **Tokens** page) and click **Create token**. Give it a name (e.g. `laptop-2026`), select its scopes — **Clone (read)** and/or **Push (write — implies clone)** — and optionally an expiry date.
- **If you are a regular member** — ask your Lethe admin to create a token for your account. The admin selects you as the token owner and must hand you the secret over a secure channel.

The token secret is displayed **exactly once**, immediately after creation:

![Token secret — shown once](/screenshots/token-secret.png)

::: warning Copy the token now
Only a hash of the token is stored on the server. Once the secret panel is dismissed, the value cannot be retrieved — ever. If you lose it, a new token must be created.
:::

Store the token in a password manager or a [git credential helper](https://git-scm.com/docs/gitcredentials), never in plain shell history or committed files. If you suspect a token has leaked, tell your admin immediately so they can revoke it — revocation takes effect instantly. See [Access Tokens](/admin/tokens) for the admin side.

## Your first clone

The authoritative clone command for each repository is on your **Account** page, in the **Repository access** section — copy it from there:

![Account page — repository access with clone commands](/screenshots/member-account.png)

The command has this shape:

```bash
git clone http://<org-slug>:<your-token>@<gateway-host>/<org-slug>/<repo-path>
```

- The **username** half is your organization slug (Git requires a username; the gateway authenticates with the token).
- Replace the literal `<your-token>` placeholder with your PAT (`lethe_...`).
- The host and scheme depend on your deployment — copy the exact command from the console rather than guessing.

If you prefer not to embed the token in the URL, clone without credentials and let Git prompt you — the gateway answers with a standard Basic-auth challenge:

```bash
# Store credentials once with a helper, then clone the bare URL:
git config --global credential.helper store   # or osxkeychain / libsecret
git clone http://<gateway-host>/<org-slug>/<repo-path>
# Username: <org-slug>
# Password: lethe_...   (your PAT)
```

Subsequent fetches and pushes reuse the stored credential.

That's it — the directory on your disk is a fully valid Git repository containing the anonymized history. Work in it as you would in any other clone.

## If a repository isn't listed

If a repository does not appear in the **Repository access** section of your Account page, you have no grant for it. Cloning it will fail with `403 forbidden`. Contact your Lethe administrator — see [Grants](/admin/grants) for how access is managed.

## Next steps

- [Clone & Push](/developer/clone-and-push) — the daily workflow: working with fake values, pushing back, and what a held push means for you.
- [Core Concepts](/guide/concepts) — the mapping table, freeze, and push review explained.
