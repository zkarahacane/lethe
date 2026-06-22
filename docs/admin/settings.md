<!-- generated-by: gsd-doc-writer -->
# Settings

The **Settings** page (`/settings`) shows the gateway configuration the server captured at boot, plus the organization-wide anonymization defaults that new repositories inherit.

![Settings page](/screenshots/settings.png)

## Gateway configuration (read-only)

These values come from the server's boot configuration; the console reads them from the API and cannot change them. To change one, update the gateway's environment and restart — see [Configuration](/operators/configuration).

| Section | Field | Description |
|---|---|---|
| Organization | **Organization ID** | The active organization's identifier |
| Connection | **Public URL** | The externally reachable base URL used in clone commands |
| Connection | **Management listener** | Where the console + REST API listen (`LETHE_API_ADDR`) |
| Connection | **Git listener** | Where `git clone`/`git push` go (`LETHE_LISTEN_ADDR`) |
| Connection | **TLS** | The transport model — "TLS terminated at ingress" |
| Authentication | **Method** | "Email + password session" in the default build; "External identity provider" when the configured identity provider disables password sign-in |
| Token policy | **Default expiry / rotation** | Displayed token-policy values |

The **Edit settings** control is disabled in the current version.

::: tip TLS recommendation
Run Lethe behind a reverse proxy or ingress controller that terminates TLS, and set the public URL to the HTTPS address. See [Deployment](/operators/deployment).
:::

## Anonymization defaults

Organization-wide defaults for the **detection** configuration: the four pattern toggles (`fqdn`, `ipv4`, `namespace`, `hostname`), the scope, and the allowlist.

- **New repositories inherit these defaults.** A repository's Mapping tab shows `inherited` until an admin saves a per-repo override there.
- Saving is admin-only and recorded in the audit log as `mapping.defaults.updated`.
- These are configuration toggles, never mapping values — the real↔fake table itself never leaves the gateway, and these defaults gate what the [analysis](/admin/mapping#tuning-the-analysis) detects, not what a clone substitutes.

## My Account

Every user — admin or member — has a self-service **My Account** page (`/account`):

![My Account](/screenshots/account.png)

- **Identity** — your email, role, and organization, from your session.
- **Your tokens** — metadata for your own PATs. Token creation and revocation are admin-only (see [Access tokens](/admin/tokens)).
- **Your repositories** — one row per grant, each with a ready-to-copy clone command built from the gateway's public URL and the repository path. The credential segment is a literal `<your-token>` placeholder — the page never embeds a real token.

![My Account — member view](/screenshots/member-account.png)
