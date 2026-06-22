<!-- generated-by: gsd-doc-writer -->
# Audit log

The audit log records management-plane actions (console / REST API) and git-plane operations (clone, push) for the active organization. It is **admin-only**: the navigation entry is hidden for members and the server enforces the restriction independently.

![Audit log](/screenshots/audit.png)

## The event table

| Column | Values | Description |
|---|---|---|
| **Timestamp** | local time | When the event occurred |
| **Plane** | `mgmt` / `git` | `mgmt` = console or API action (violet chip); `git` = clone or push through the gateway |
| **Actor** | email or client identity | Who did it |
| **Action** | dotted verb, e.g. `mapping.reveal` | What happened |
| **Resource** | id / path | What it targeted |
| **Result** | `ok` / `denied` / `unauthorized` | `denied` = authenticated but not permitted; `unauthorized` = no valid credential |

Some events carry structured detail — push decisions, for example, record the push id and the maturity level that gated them.

::: info Git events never carry the upstream URL
Git-plane events record the upstream as a short non-reversible hash, never the raw URL.
:::

## What gets recorded

| Area | Actions |
|---|---|
| Repositories | `repo.created`, `repo.updated`, `repo.deleted` |
| Members | `user.created`, `user.invited`, `user.invite.accepted`, `user.role.changed`, `user.removed`, `user.login`, `user.logout`, `user.switch_tenant` |
| Tokens | `token.created`, `token.revoked` |
| Grants | `grant.created`, `grant.revoked` |
| Mapping | `mapping.suggest`, `mapping.suggest.approved` (freeze), `mapping.reveal`, `mapping.preview.repo`, `mapping.config.updated`, `mapping.defaults.updated`, `letheignore.updated` |
| Push review | `git.push.held`, `git.push.approved`, `git.push.rejected`, `git.push.approve_failed` |
| Git plane | `git.clone`, `git.push` |

Sensitive reads are first-class events: every [mapping reveal](/admin/mapping#the-frozen-table--mapping-entries) and every [push decision](/admin/push-review#audit-trail) is attributed to the admin who performed it.

## Filtering

All filters are applied **server-side**; changing one re-fetches from the start:

- **Actor** — match on the acting identity
- **Action** — match on the action name (e.g. `git.push.held`)
- **Repo** — match on the resource
- **From / To** — date range (inclusive)

The Push review tab deep-links here pre-filtered on `git.push.held`.

## Pagination

Events load newest-first, 25 per page, with cursor-based **Load more** appending older pages. Cursor pagination exposes no total count — use export if you need to count over a range.

## Export

**Export** downloads the events matching the **currently active filters** as:

- **CSV** — one row per event, for spreadsheets and SIEM ingestion.
- **JSON** — for log pipelines and scripted analysis.

The download is an authenticated browser request carrying your session.

::: tip Compliance exports
For a data-egress log, filter on the git plane actions (`git.clone`, `git.push`) and export JSON — each event carries actor, resource, result, and timestamp.
:::
