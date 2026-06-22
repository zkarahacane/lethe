<!-- generated-by: gsd-doc-writer -->
# Repositories

A **repository** in Lethe is a proxied upstream Git repository. Developers clone and push through the gateway path; the gateway serves the anonymized twin on clone and deanonymizes on push. The upstream URL and its credential are stored server-side — developers never see them.

::: warning A new repository anonymizes nothing yet
The clone path is a pure table-applier: until you run the analyze → review → freeze workflow on the [Mapping tab](/admin/mapping), every value passes through **in clear**. Build and freeze the mapping table — and check the whole-repo preview — before granting developers access.
:::

::: info Permissions
Creating, editing, and deleting repositories requires the **admin** role. Members see every repository in the organization — grants gate clone and push on the git plane, not visibility in the console.
:::

---

## Repository list

Navigate to **Repositories** (`/repos`).

![Repository list](/screenshots/repos.png)

| Column | Description |
|---|---|
| **Path** | The logical gateway path developers clone (e.g. `team/app`). |
| **Upstream** | The real upstream HTTPS URL. |
| **Auth** | `public` (no upstream credential) or `token` (upstream requires authentication). |
| **Grants** | Number of member grants on this repository. |
| **Created** | Creation timestamp. |

A text filter narrows the list in real time, with an **N of M** count.

Members see the same full list, without the admin controls — what a member can actually clone or push is decided by their [grants](/admin/grants), not by what the list shows:

![Member view of the repository list](/screenshots/member-repos.png)

---

## Creating a repository

1. Click **New repository**.
2. Fill in the form:

   | Field | Description |
   |---|---|
   | **Path** | Logical gateway path, unique within the organization. |
   | **Upstream URL** | HTTPS URL of the real upstream repository. |
   | **Auth type** | `public` or `token` — exactly these two. Upstream fetch is HTTPS-only; SSH upstreams are not supported. |
   | **Credential** | Shown only for `token`. The upstream access token; it is sent once, stored encrypted server-side, and never echoed back to the browser. |

3. Click **Create**.

![Create repository form](/screenshots/repo-create.png)

After creating, go straight to the **Mapping** tab and run the [curation workflow](/admin/mapping#the-curation-workflow).

---

## Repository detail page

Click a repository row to open its detail page. It has three tabs:

| Tab | Contents |
|---|---|
| **Overview** | Metadata, maturity badge, access grants, clone command |
| **Mapping** | The anonymization surface — see [Mapping & suggestions](/admin/mapping) |
| **Push review** | The held-push review queue — see [Push review](/admin/push-review) |

![Repository detail](/screenshots/repo-detail.png)

### Overview tab

- **Path, upstream, upstream auth, created** — read-only metadata. The credential is never displayed.
- **Maturity badge** (admins) — the repository's current push-trust level: amber `LOW — pushes held for review` or green `HIGH — pushes flow transparently`. See [Push review](/admin/push-review#push-trust-maturity).
- **Clone** — a copy-to-clipboard clone command for this repository, with a literal `<your-token>` placeholder where the PAT goes. The real token is never embedded.
- **Access grants** — the members who can reach this repository and their permission. Managed on the [Grants](/admin/grants) page.

---

## Editing a repository

1. Open the repository detail page and click **Edit** (admin only).
2. The **path is read-only** in edit mode — it cannot be renamed.
3. The credential field starts empty; leaving it blank keeps the stored credential unchanged, typing a value replaces it.
4. Click **Save**.

---

## Deleting a repository

::: warning Destructive action
Deletion removes the repository proxy and its active grants. The upstream repository itself is not touched. The frozen anonymization mapping is **not** deleted — mappings are organization-wide, not per-repository, so frozen pairs survive the deletion and keep applying to the organization's other repositories.
:::

1. Open the repository detail page and click **Delete** (admin only).
2. A confirmation dialog states the blast radius. When the repository has active grants, you must **type the repository path** to enable the confirm button.
3. Confirm.

The deletion is recorded in the [audit log](/admin/audit) as `repo.deleted`.
