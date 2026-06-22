<!-- generated-by: gsd-doc-writer -->
# Grants

A **grant** is a `(member, repository, permission)` tuple. Permission is `read` (clone and pull) or `write` (clone, pull, and push — write implies read). A member with no grant on a repository cannot reach it over git at all.

![Grants matrix](/screenshots/grants.png)

## The member × repository matrix

The Grants page renders a matrix: **members as rows**, **repositories as columns**. Each cell shows two compact chips:

| Chips | Meaning |
|---|---|
| `R` and `W` both unlit | No grant — no access |
| `R` lit | Read grant — clone and pull |
| `R` and `W` lit | Write grant — clone, pull, and push |

A legend above the matrix documents the chips, and each column header shows a per-repository **"N granted"** count.

## Toggling a cell

Clicking a cell (admin only) toggles the grant:

- **Empty cell** → creates a **read** grant.
- **Granted cell** → revokes the grant entirely.

Changes apply immediately — no save button. The cell updates as soon as the server confirms; on error the change is not applied and an inline message appears.

::: info Write grants
The matrix toggle creates read grants. To give push access, set the permission to `write` through the management API: `POST /api/v1/grants` with `{"user_id": …, "repo_id": …, "permission": "write"}` (and `DELETE /api/v1/grants/{id}` to revoke). A write grant then shows in the matrix with both chips lit.
:::

## What a grant means at the git level

On every `git clone` or `git push` against the gateway:

1. The request authenticates with the developer's [PAT](/admin/tokens).
2. The gateway resolves the repository and checks the grant for `(token owner, repository)` — **fail-closed**: a missing grant, an unknown principal, or an infrastructure error all deny.
3. **Clone** requires a `read` or `write` grant → the developer receives the anonymized repository ([the frozen table](/guide/concepts#the-mapping-table) applied).
4. **Push** requires a `write` grant → the gateway deanonymizes and forwards — subject to the [push review](/admin/push-review) gate while the repository's trust is LOW.
5. A repository belonging to another organization answers `404`, never revealing its existence.

Grant changes are recorded in the [audit log](/admin/audit) as `grant.created` and `grant.revoked`.

## Related pages

- [Members](/admin/members) — accounts and roles
- [Tokens](/admin/tokens) — the git-plane credential
- [Repositories](/admin/repositories) — registering upstream repos
- [Push review](/admin/push-review) — what happens after a granted push
