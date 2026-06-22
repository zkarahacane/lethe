<script setup lang="ts">
// AccountView (UI-10, SC#1) — the member-facing My Account screen.
//
// SECURITY / ARCHITECTURE (D-01, D-02, D-03):
//   - Identity, tokens, and grants come ONLY from the already-cached /me payload
//     in the auth store (auth.currentUser = MeDTO). This view makes ZERO API
//     calls for those: it deliberately does NOT reuse UserDetailView's three
//     admin-gated fetches (/users/:id, /tokens?user_id=, /grants?user_id=), which
//     return 403 for a member. The cached MeDTO is the member's own data.
//   - The only mount fetches are the two member-safe sources needed to build the
//     clone host + path: GET /api/v1/settings (public_url, the gateway host) and
//     GET /api/v1/tenants/{tenant_id} (the caller's own tenant slug — handleGetTenant
//     self-scopes to the caller's tenant, so this is not a cross-tenant oracle).
//   - The per-grant clone command is built from the GATEWAY public_url host + the
//     tenant slug + the grant's repo_path, with a LITERAL <your-token> placeholder
//     as the credential segment. The live PAT (held only in the auth-store module
//     closure) is NEVER read into the command, NEVER rendered, NEVER logged. The
//     upstream URL/credential never appears here. TokenDTO carries no secret field
//     by construction, so no token secret can be rendered in the tokens section.
//   - A 502 on the settings fetch renders the shared ErrorState 502 state (the
//     sanitized "upstream unavailable" copy + Retry from 18-03); a non-502 failure
//     surfaces the existing inline error + Retry.
//
// The "Create token" affordance is self-scoped: a member mints THEIR OWN token
// (user_id = the cached identity), so it is available to all members (D-01
// discretion) and reuses TokenCreateModal verbatim.

import { computed, onMounted, ref } from 'vue'
import { ApiResponseError, get, NetworkError } from '@/api/client'
import { useAuthStore } from '@/stores/auth'
import type { GrantDTO, SettingsDTO, TenantDTO, TokenDTO } from '@/api/types'
import AppShell from '@/components/AppShell.vue'
import AppButton from '@/components/Button.vue'
import ErrorState from '@/components/ErrorState.vue'
import PillBadge from '@/components/PillBadge.vue'
import Table from '@/components/Table.vue'
import TokenCreateModal from '@/components/TokenCreateModal.vue'

// The LITERAL non-secret credential placeholder. The real PAT (read elsewhere via
// the auth store) is NEVER read into this command — it stays in the auth-store
// module closure and never reaches this surface.
const TOKEN_PLACEHOLDER = '<your-token>'

const auth = useAuthStore()

// Identity / tokens / grants: cached MeDTO ONLY — never re-fetched.
const me = computed(() => auth.currentUser)

const tokenColumns = [
  { key: 'name', label: 'Name' },
  { key: 'scopes', label: 'Scopes' },
  { key: 'expires', label: 'Expires' },
  { key: 'last_used', label: 'Last used' },
]

const grantColumns = [
  { key: 'repo', label: 'Repository' },
  { key: 'permission', label: 'Permission' },
  { key: 'clone', label: 'Clone command' },
]

// The member-safe host + slug sources (fetched at mount; everything else cached).
const publicUrl = ref('')
const tenantSlug = ref('')
const loading = ref(true)
// errorStatus drives the full-page ErrorState (only 502 today); errorMessage is
// the inline fallback for a generic transport / non-502 failure.
const errorStatus = ref<502 | null>(null)
const errorMessage = ref('')

const modalOpen = ref(false)
// Per-grant copied feedback, keyed by grant id.
const copiedGrant = ref<string | null>(null)

function formatDate(iso: string | null): string {
  if (iso === null) {
    return 'Never'
  }
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleDateString()
}

// Extract the host (host[:port]) from the gateway public_url. Falls back to the
// raw value if it is not a parseable absolute URL (still never the upstream).
function hostFromPublicUrl(raw: string): string {
  if (raw === '') {
    return ''
  }
  try {
    return new URL(raw).host
  } catch {
    return raw.replace(/^[a-z]+:\/\//i, '').replace(/\/.*$/, '')
  }
}

const gatewayHost = computed(() => hostFromPublicUrl(publicUrl.value))

// Build the clone command for a grant (D-02):
//   http://<slug>:<your-token>@<gateway-host>/<slug>/<repo_path>
// The credential is the LITERAL placeholder; the host is the GATEWAY public_url
// host; the path is the grant's repo_path (the member already holds the grant).
function cloneCommand(grant: GrantDTO): string {
  const slug = tenantSlug.value
  const host = gatewayHost.value
  return `http://${slug}:${TOKEN_PLACEHOLDER}@${host}/${slug}/${grant.repo_path}`
}

async function copyClone(grant: GrantDTO): Promise<void> {
  const value = cloneCommand(grant)
  try {
    await navigator.clipboard.writeText(value)
  } catch {
    // Fallback for environments without the async clipboard API: select the
    // rendered command so the member can copy it manually.
    const el = document.getElementById('clone-' + grant.id)
    if (el) {
      const range = document.createRange()
      range.selectNodeContents(el)
      const sel = window.getSelection()
      sel?.removeAllRanges()
      sel?.addRange(range)
    }
  }
  copiedGrant.value = grant.id
}

async function load(): Promise<void> {
  loading.value = true
  errorStatus.value = null
  errorMessage.value = ''
  const identity = me.value
  if (!identity) {
    // No cached identity (should not happen behind the requiresAuth guard) — the
    // template renders nothing until /me is present; nothing to fetch.
    loading.value = false
    return
  }
  try {
    const [s, t] = await Promise.all([
      get<SettingsDTO>('/api/v1/settings'),
      get<TenantDTO>('/api/v1/tenants/' + identity.user.tenant_id),
    ])
    publicUrl.value = s.public_url
    tenantSlug.value = t.slug
  } catch (err) {
    if (err instanceof ApiResponseError && err.status === 502) {
      // Upstream-down: the shared full-page 502 ErrorState (sanitized + Retry).
      errorStatus.value = 502
    } else if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    loading.value = false
  }
}

function openModal(): void {
  modalOpen.value = true
}

function onModalClose(): void {
  modalOpen.value = false
}

// A self-scoped token was created — nothing to re-fetch (the cached /me tokens
// list is not live-updated here; the member sees the new token on next sign-in /
// /me refresh). Closing the modal is enough.
function onCreated(): void {
  modalOpen.value = false
}

onMounted(load)
</script>

<template>
  <AppShell
    section="Account"
    breadcrumb="my account"
    heading="My Account"
    subtitle="Your identity, tokens, and repository access."
  >
    <template #action>
      <!-- Self-scoped: a member mints their OWN token. No admin gate (D-01). -->
      <AppButton
        v-if="me"
        variant="primary"
        data-test="token-create"
        @click="openModal"
      >
        Create token
      </AppButton>
    </template>

    <p v-if="loading" class="state" role="status">Loading…</p>

    <!-- 502 (upstream unavailable) is the only full-page error here: the shared
         ErrorState renders the sanitized copy + a Retry wired to re-run load. -->
    <ErrorState v-else-if="errorStatus === 502" :status="502" :on-retry="load" />

    <div v-else-if="errorMessage" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <template v-else-if="me">
      <!-- Identity — read from the cached MeDTO, never re-fetched. -->
      <section class="card" aria-labelledby="identity-title">
        <h2 id="identity-title" class="card__title">Identity</h2>
        <dl class="rows">
          <div class="row">
            <dt class="row__key">Email</dt>
            <dd class="row__val mono">{{ me.user.email }}</dd>
          </div>
          <div class="row">
            <dt class="row__key">Role</dt>
            <dd class="row__val">
              <PillBadge tone="neutral">
                {{ me.user.role === 'admin' ? 'Admin' : 'Member' }}
              </PillBadge>
            </dd>
          </div>
        </dl>
      </section>

      <!-- Tokens — metadata ONLY. TokenDTO carries no secret field (T-15-21). -->
      <section class="card" aria-labelledby="tokens-title">
        <h2 id="tokens-title" class="card__title">Tokens</h2>
        <Table
          :columns="tokenColumns"
          :items="(me.tokens as TokenDTO[])"
          empty-title="No tokens"
          empty-body="Create a personal access token to authenticate to the gateway."
        >
          <template #row="{ item }">
            <td class="cell mono">{{ item.name }}</td>
            <td class="cell mono">{{ item.scopes.join(', ') }}</td>
            <td class="cell">{{ formatDate(item.expires_at) }}</td>
            <td class="cell">{{ formatDate(item.last_used_at) }}</td>
          </template>
        </Table>
      </section>

      <!-- Grants — read-only, each row carries a copyable clone command. The
           credential is the literal <your-token> placeholder; the host is the
           GATEWAY public_url host; the upstream URL/credential never appears. -->
      <section class="card" aria-labelledby="grants-title">
        <h2 id="grants-title" class="card__title">Repository access</h2>
        <Table
          :columns="grantColumns"
          :items="(me.grants as GrantDTO[])"
          empty-title="No repository access"
          empty-body="You have no repository grants yet. An administrator can grant you access."
        >
          <template #row="{ item }">
            <td class="cell mono">{{ item.repo_path }}</td>
            <td class="cell">
              <PillBadge :tone="item.permission === 'write' ? 'positive' : 'neutral'">
                {{ item.permission }}
              </PillBadge>
            </td>
            <td class="cell">
              <div class="clone">
                <code :id="'clone-' + item.id" class="clone__cmd mono">{{ cloneCommand(item) }}</code>
                <button
                  type="button"
                  class="clone__copy"
                  :data-test="'clone-copy-' + item.id"
                  @click="copyClone(item)"
                >
                  {{ copiedGrant === item.id ? 'Copied' : 'Copy' }}
                </button>
              </div>
            </td>
          </template>
        </Table>
        <p class="clone__hint">
          Replace <code class="mono">&lt;your-token&gt;</code> with one of your personal
          access tokens. The token never leaves your machine — this gateway URL is
          safe to share with your tooling.
        </p>
      </section>
    </template>

    <!-- Self-scoped create: the secret never reaches this view (modal-local only). -->
    <TokenCreateModal
      v-if="me"
      :open="modalOpen"
      :user-id="me.user.id"
      @close="onModalClose"
      @created="onCreated"
    />
  </AppShell>
</template>

<style scoped>
.state {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-body);
}

.state--error {
  display: flex;
  align-items: center;
  gap: var(--space-md);
}

.state__msg {
  margin: 0;
  color: var(--color-text);
}

.state__retry {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
  cursor: pointer;
}

.mono {
  font-family: var(--font-mono);
}

.card {
  padding: var(--space-lg);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.card__title {
  margin: 0 0 var(--space-md);
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  line-height: var(--line-display);
}

.rows {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.row {
  display: flex;
  justify-content: space-between;
  gap: var(--space-md);
  padding: var(--space-sm) 0;
  border-bottom: 1px solid var(--color-border);
}

.row:last-child {
  border-bottom: none;
}

.row__key {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.row__val {
  margin: 0;
  color: var(--color-text);
  font-size: var(--font-size-body);
  text-align: right;
}

.cell {
  padding: var(--space-sm) var(--space-md);
  vertical-align: middle;
}

/* Copyable clone-command box — patterned on TokenCreateModal's .tc__secret. */
.clone {
  display: flex;
  align-items: stretch;
  gap: var(--space-sm);
}

.clone__cmd {
  flex: 1 1 auto;
  display: block;
  padding: var(--space-sm) var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-label);
  word-break: break-all;
  user-select: all;
}

.clone__copy {
  flex: 0 0 auto;
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  cursor: pointer;
}

.clone__hint {
  margin: var(--space-md) 0 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  line-height: var(--line-body);
}
</style>
