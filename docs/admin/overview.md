<!-- generated-by: gsd-doc-writer -->
# Console overview

The Lethe admin console is a Vue 3 single-page application embedded in the gateway binary and served on the **management listener** (`LETHE_API_ADDR`, default `:8081`). It is where admins manage repositories, members, tokens, and grants — and, most importantly, where they **curate the mapping table** that drives all anonymization and **review held pushes** before they reach the real upstream.

The console lives on the management plane; `git clone` and `git push` go to the separate git listener and never accept a console session. See [Architecture](/guide/architecture#network-layout) for the two-plane split.

---

## Signing in

Open `http://<gateway-host>:8081/` in a browser.

![Sign-in screen](/screenshots/sign-in.png)

1. Enter your **email address** and **password**.
2. Click **Sign in**.

There is no organization field: your identity is global (keyed by email), and the console opens on your default organization. If you belong to several organizations, switch with the [organization switcher](#organization-switcher) in the header.

A failed attempt shows one generic message — *"Those credentials were not accepted"* — with no hint about whether the email or the password was wrong (no account-enumeration oracle).

On success the server sets an httpOnly session cookie; every mutating request additionally carries a CSRF token. Personal access tokens are **never** used to sign in to the console — they belong to the git plane (see [Access tokens](/admin/tokens)).

::: info Identity provider
The sign-in page shows the password form whenever the server reports `password_login_enabled: true` (the default local-password build). When the configured identity provider disables password sign-in, the page shows a neutral notice instead — there is no alternative sign-in control.
:::

::: tip First admin
A fresh installation has no users. The first admin account is created with the `lethe-admin` bootstrap CLI — see [Bootstrap](/operators/bootstrap).
:::

---

## Layout

### Header

- **Section / breadcrumb** on the left.
- **Organization switcher** — shows the active organization at all times; see below.
- **Theme toggle** — light / dark, stored locally in the browser.
- **Role pill** — your effective role (`Admin` / `Member`). A demo "viewing-as" toggle lets you preview the console as the other role; it changes only what the UI paints, never what the server authorizes.

### Organization switcher

Your identity can belong to several organizations with a different role in each. The switcher lists your memberships; selecting another organization re-scopes the whole console to it (a full reload under the new scope). With a single membership the switcher is a static label.

### Left sidebar navigation

| Entry | Path | Visible to |
|---|---|---|
| Dashboard | `/` | All |
| [Repositories](/admin/repositories) | `/repos` | All |
| [Members](/admin/members) | `/users` | All |
| [Tokens](/admin/tokens) | `/tokens` | All |
| [Grants](/admin/grants) | `/grants` | All |
| [Audit log](/admin/audit) | `/audit` | **Admins only** |
| [Settings](/admin/settings) | `/settings` | All (admin controls within) |

The Audit entry is hidden for members in the UI, and the server enforces the same restriction independently.

There is also a **My Account** page (`/account`) for self-service: your identity, your tokens, and per-repository clone commands. See [Settings — My Account](/admin/settings#my-account).

---

## Dashboard

![Dashboard — light theme](/screenshots/dashboard.png)

![Dashboard — dark theme](/screenshots/dashboard-dark.png)

### Stat cards

| Card | What it shows |
|---|---|
| **Repositories** | Number of proxied repositories |
| **Members** | Member count for the active organization |
| **Active tokens** | Active PATs, with an expired sub-count when relevant |
| **Grants** | Total grants, split into read and write |

### Recent activity

Below the cards, a feed shows the eight most recent audit events. Each row carries:

- a **plane chip** — `mgmt` (console / API action) or `git` (clone / push),
- the **actor**, **action**, and **resource**,
- a **result badge** — `ok`, `denied`, or `unauthorized`.

The feed is fetched independently of the stat cards: if it fails, the cards still render. Admins get a **View all activity** link to the full [Audit log](/admin/audit).

---

## Roles

Lethe has exactly two roles per organization: **admin** and **member**.

| Capability | Admin | Member |
|---|---|---|
| Create / edit / delete repositories | Yes | No |
| Add members, change roles, remove members | Yes | No |
| Toggle grants | Yes | No |
| Curate mappings (analyze, freeze, reveal, preview) | Yes | No |
| Review held pushes (approve / reject) | Yes | No |
| View the audit log | Yes | No (hidden) |
| Edit settings and anonymization defaults | Yes | No |
| Create / revoke access tokens | Yes | No |
| View their own account and token metadata | Yes | Yes |
| View repositories and clone commands | Yes | Yes (all org repositories) |

Admin-only affordances are hidden or disabled in the UI, but that gating is a convenience: **the server enforces every role boundary independently** and answers `403` to unauthorized requests. Surfaces that paint real infrastructure values (suggestion review, mapping reveal, the push-review diff) never render for members at all.

![Member view of the dashboard](/screenshots/member-dashboard.png)

---

## Organization suspension

When an organization is suspended, a banner renders above every page. Reads stay available so admins can review the state, but mutating operations are refused by the server.

---

## Where to go next

1. [Create a repository](/admin/repositories) pointing at your real upstream.
2. **Before granting anyone access**, build and freeze its mapping table — [Mapping & suggestions](/admin/mapping). Nothing is anonymized until you freeze.
3. [Add members](/admin/members), [create tokens](/admin/tokens), and [grant access](/admin/grants).
4. Understand the push-side gate — [Push review](/admin/push-review).
