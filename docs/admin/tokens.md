<!-- generated-by: gsd-doc-writer -->
# Access tokens

A **personal access token (PAT)** is the credential for the git plane: `git clone` and `git push` through the gateway authenticate with a PAT, and only with a PAT — console sessions are structurally never accepted on git endpoints. PATs can also authenticate management REST API calls for automation. They are **not** used to sign in to the console UI.

See [Clone & push](/developer/clone-and-push) for the developer-side setup.

---

## Token list

Navigate to **Tokens** (`/tokens`).

![Token list](/screenshots/tokens.png)

| Column | Description |
|---|---|
| **Owner** | *(admin org-wide view only)* The member who owns the token. |
| **Name** | The label chosen at creation (e.g. `laptop-dev`, `ci-pipeline`). |
| **Scopes** | `read` and/or `write` badges — `read` is the clone scope, `write` the push scope. |
| **Expires** | Expiry date, or never if none was set. An expired token gets a red badge; a token within 14 days of expiry gets an amber "expiring soon" badge. |
| **Last used** | Timestamp of the most recent authenticated request. |

**Admins** reaching the Tokens nav see every token in the organization, with the Owner column. **Members** see only their own. Opening Tokens from a member's detail page scopes the list to that member.

The list shows metadata only — the wire type carries no secret or hash field by construction, so a token secret can never render here.

---

## Creating a token

1. Click **Create token** (from the Tokens page or **My Account**).
2. Fill in the form:

   | Field | Description |
   |---|---|
   | **Owner** | The member the token is minted for — an admin can pick any member. Token creation is **admin-only**: the server answers `403` to a member's create request. |
   | **Name** | A label identifying where the token is used. |
   | **Scopes** | **Clone** (stored as `read`), **Push** (stored as `write`), or both. Checking Push automatically includes Clone. |
   | **Expiry** | Optional. Leave empty for a non-expiring token. |

3. Click **Create**.

![Create token form](/screenshots/token-create.png)

---

## Copy the secret — shown once

![Token secret panel](/screenshots/token-secret.png)

::: warning Shown only once
The raw token value is displayed exactly once, and the dialog cannot be closed until you copy it. Only a hash is stored server-side; the secret cannot be recovered later. Store it in a password manager or your CI secret store before dismissing the panel.
:::

If a secret is lost, create a new token and revoke the old one.

## Using a token

Use the clone command from the repository's detail page or from **My Account** — it embeds a literal `<your-token>` placeholder for the credential segment; replace it with the PAT. The console never injects a real token into a rendered command.

---

## Revoking a token

Revocation is immediate: any subsequent `git` operation with that token fails authentication.

The console does not yet expose a revoke control — revocation is **admin-only**, done against the management API directly (with an admin PAT, or an admin console session):

```bash
curl -X DELETE \
  -H "Authorization: Bearer <admin-pat>" \
  http://<gateway-host>:8081/api/v1/tokens/<token-id>
```

Token ids come from the token listing (`GET /api/v1/tokens`).

Creation and revocation are recorded in the [audit log](/admin/audit) as `token.created` and `token.revoked`.

::: tip Tokens authenticate — grants authorize
Holding a PAT is not enough to reach a repository: the gateway checks the owner's [grant](/admin/grants) on every clone and push. No grant means `403`, whatever the token's scopes say.
:::
