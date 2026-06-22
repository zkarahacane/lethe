<!-- generated-by: gsd-doc-writer -->
# Members & roles

The **Members** page (`/users`) lists everyone in the active organization. Admins add members, change roles, and remove members; the member role has no management controls here.

Identities are **global, keyed by email**: one person can belong to several organizations with a different role in each, and switches between them with the organization switcher in the console header. The role shown on this page is the role **in the active organization**.

---

## Members list

![Members list](/screenshots/members.png)

| Column | Description |
|---|---|
| **Email** | The member's email address. A **Pending** badge marks an invited member who has not yet accepted. |
| **Role** | `Admin` or `Member` (in this organization). |
| **Tokens** | Number of personal access tokens this member owns. |
| **Grants** | Number of repository grants assigned to this member. |
| **Created** | Account creation date. |

A text filter narrows the list with an **N of M** count.

---

## Roles

| Capability | Admin | Member |
|---|---|---|
| Manage repositories, members, grants | Yes | No |
| Curate mappings, review pushes | Yes | No |
| View the audit log | Yes | No (hidden) |
| Create / revoke access tokens | Yes | No |
| View their own account and token metadata | Yes | Yes |
| Clone / push granted repositories | Yes (with a grant) | Yes (with a grant) |

The server enforces role boundaries on every request; the UI hides or disables admin affordances for members as a convenience. See [Console overview — Roles](/admin/overview#roles) for the full table.

---

## Adding a member

There are two ways to add a member. Neither sends an email — Lethe has no SMTP dependency.

### Invite with a shown-once token

1. Click **Invite member** on the Members page.
2. Enter the **email** and pick a **role** (`member` or `admin`).
3. Submit. The console shows a **shown-once invite token**.

![Invite member](/screenshots/member-invite.png)

::: warning Shown only once
The invite token is displayed exactly once, and the dialog cannot be dismissed until you copy it. Hand it to the recipient over a channel you trust (it is the key to the account). It is never stored in the browser and cannot be recovered — if it is lost, invite again.
:::

The new member appears in the list immediately with a **Pending** badge. They redeem the token through the invite-acceptance endpoint (`POST /api/v1/invites/accept`), supplying the token and choosing their password; acceptance is recorded in the audit log as `user.invite.accepted`.

### Add directly

The `/users/new` form creates the membership immediately:

![Add member form](/screenshots/user-create.png)

- **Unknown email** — a new global identity is created and attached to the active organization with the chosen role.
- **Known email** (the person already exists in another organization) — no duplicate account is created; the existing identity is attached to your organization with the chosen role. Re-adding someone who is already a member is refused (use the role control on their detail page instead).

---

## Member detail page

Click a member row to open their detail page.

![Member detail](/screenshots/member-detail.png)

### Identity

Email, role, status (active / pending), and creation date.

### Tokens

The member's personal access tokens — metadata only (name, scopes, expiry, last used). Token secrets are never displayed anywhere after creation. The console does not yet expose a revoke control — see [Revoking a token](/admin/tokens#revoking-a-token) for the management-API procedure.

### Grants

The member's repository grants. Grants are managed on the [Grants](/admin/grants) page.

### Admin controls

- **Change role** — switches the member between `admin` and `member` in this organization. Recorded as `user.role.changed`.
- **Remove from organization** — revokes the member's grants in this organization and detaches the membership. The global identity and its tokens are **not** deleted: with the grants gone, those tokens can no longer reach this organization's repositories, and the identity keeps its memberships in other organizations. Recorded as `user.removed`.

::: warning Safeguards
- You cannot **demote or remove the last admin** — the server refuses with a conflict error, and the UI disables the controls and explains why.
- You cannot **remove yourself**.
:::
