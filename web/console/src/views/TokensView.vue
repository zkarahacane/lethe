<script setup lang="ts">
// TokensView (UI-05) — personal access tokens (metadata only) + the shown-once
// create flow. Two modes, branched off the auth-store role + the presence of a
// `?user_id=` route query (BL-01c):
//
//   - ORG-WIDE (admin, NO user_id): the admin reaching the top-level Tokens nav
//     sees EVERY tenant token, each enriched with an OWNER column (owner_email
//     rendered as an AvatarChip + the email). The list comes from GET
//     /api/v1/tokens with NO params; the server returns the tenant-wide list with
//     owner_email only on this admin path.
//   - SCOPED (a user_id is present, e.g. navigated from a User detail; OR the
//     caller is a member): a single user's tokens, NO OWNER column. The list comes
//     from GET /api/v1/tokens?user_id=<id> (member self-scopes server-side even if
//     a foreign id is somehow passed — the server is authoritative, T-15-19).
//
// The list renders TokenDTO metadata via the Table primitive and NEVER a secret —
// TokenDTO carries no secret/hash field by construction (T-15-21). Scopes render
// as small neutral pills; expired tokens (expires_at in the past) get a negative
// PillBadge and tokens within 14 days of expiry get an amber "expiring-soon"
// warning pill (review §3 — amber = warning). A RoleGate-gated "Create token"
// action opens the TokenCreateModal; on its `created` event the list re-fetches.

import { computed, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { listTokens, NetworkError } from '@/api/client'
import { useAuthStore } from '@/stores/auth'
import { useRole } from '@/composables/useRole'
import type { TokenDTO } from '@/api/types'
import AppShell from '@/components/AppShell.vue'
import AvatarChip from '@/components/AvatarChip.vue'
import AppButton from '@/components/Button.vue'
import PillBadge from '@/components/PillBadge.vue'
import RoleGate from '@/components/RoleGate.vue'
import Table from '@/components/Table.vue'
import TokenCreateModal from '@/components/TokenCreateModal.vue'

const route = useRoute()
const auth = useAuthStore()
const { isAdmin } = useRole()

// The explicit ?user_id= target, or '' when absent. An admin with NO explicit
// target sees the org-wide list; everyone else is scoped to a single user.
const queryUserId = computed<string>(() => {
  const q = route.query.user_id
  return typeof q === 'string' && q.trim() !== '' ? q : ''
})

// Org-wide mode: admin AND no explicit ?user_id=. In that mode the list carries
// owner_email and the OWNER column renders.
const orgWide = computed<boolean>(() => isAdmin.value && queryUserId.value === '')

// The user the SCOPED view (and the create action / modal) targets: the explicit
// ?user_id= when present, else the signed-in identity. Empty in org-wide mode
// (the create action falls back to the signed-in admin's own id there).
const userId = computed<string>(() => {
  if (queryUserId.value !== '') {
    return queryUserId.value
  }
  return auth.user?.user.id ?? ''
})

// The id the Create-token modal mints for: in org-wide mode there is no single
// target, so default to the signed-in admin's own id (a sensible create target).
const createUserId = computed<string>(() => userId.value)

// The OWNER column is appended only in org-wide mode (the single-user/member
// variants would repeat one owner on every row).
const columns = computed(() => {
  const base = [
    { key: 'name', label: 'Name' },
    { key: 'scopes', label: 'Scopes' },
    { key: 'expires', label: 'Expires' },
    { key: 'last_used', label: 'Last used' },
  ]
  if (orgWide.value) {
    return [{ key: 'owner', label: 'Owner' }, ...base]
  }
  return base
})

const tokens = ref<TokenDTO[]>([])
const loading = ref(true)
const errorMessage = ref('')
const modalOpen = ref(false)

// Window (ms) before expiry within which a still-valid token is flagged amber so
// the owner rotates it ahead of time. 14 days mirrors the mockup's expiry-soon
// highlighting (review §3 / §4 — amber = warning).
const EXPIRY_SOON_MS = 14 * 24 * 60 * 60 * 1000

function isExpired(token: TokenDTO): boolean {
  if (token.expires_at === null) {
    return false
  }
  const t = new Date(token.expires_at).getTime()
  return !Number.isNaN(t) && t < Date.now()
}

// A token that has NOT expired yet but falls within EXPIRY_SOON_MS of now. Mutually
// exclusive with isExpired() — an already-expired token is never "soon".
function isExpiringSoon(token: TokenDTO): boolean {
  if (token.expires_at === null) {
    return false
  }
  const t = new Date(token.expires_at).getTime()
  if (Number.isNaN(t)) {
    return false
  }
  const now = Date.now()
  return t >= now && t - now <= EXPIRY_SOON_MS
}

function formatDate(iso: string | null): string {
  if (iso === null) {
    return 'Never'
  }
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleDateString()
}

async function load(): Promise<void> {
  loading.value = true
  errorMessage.value = ''
  // Org-wide (admin, no ?user_id=): fetch the tenant-wide list with no param.
  // Scoped: require a resolved user_id; absent it, render the EmptyState.
  if (!orgWide.value && userId.value === '') {
    tokens.value = []
    loading.value = false
    return
  }
  try {
    // listTokens(undefined) -> GET /api/v1/tokens (org-wide admin list, enriched
    // with owner_email); listTokens(id) -> GET /api/v1/tokens?user_id=<id>.
    tokens.value = await listTokens(orgWide.value ? undefined : userId.value)
  } catch (err) {
    if (err instanceof NetworkError) {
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

// The modal blocks its own close until the secret is copied; here we just hide
// it and refresh the (secret-free) list.
function onModalClose(): void {
  modalOpen.value = false
}

function onCreated(): void {
  void load()
}

onMounted(load)
// Re-fetch when the resolved target OR the org-wide/scoped mode changes (e.g. the
// demo role toggle flips an admin between org-wide and self-scoped).
watch([userId, orgWide], load)
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="tokens"
    heading="Tokens"
    subtitle="Personal access tokens for this Organization. Secrets are shown once at creation."
  >
    <template #action>
      <RoleGate mode="disable" tooltip="Only administrators can create tokens.">
        <template #default="{ disabled }">
          <AppButton
            variant="primary"
            :disabled="disabled || createUserId === ''"
            data-test="token-create"
            @click="openModal"
          >
            Create token
          </AppButton>
        </template>
      </RoleGate>
    </template>

    <p v-if="loading" class="state" role="status">Loading…</p>

    <div v-else-if="errorMessage" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <!-- Single empty path (D-06): unlike Repos/Users this list has no client-side
         filter, so there is only "no tokens ever created" — no zero-results state.
         The pass-through empty-title/empty-body suffice (no #empty slot needed). -->
    <Table
      v-else
      :columns="columns"
      :items="tokens"
      empty-title="No tokens"
      empty-body="Create a personal access token to authenticate to the gateway."
    >
      <template #row="{ item }">
        <!-- OWNER column — org-wide admin list only. owner_email is present only on
             that server path; the AvatarChip is decorative, the mono email is the
             accessible label. -->
        <td v-if="orgWide" class="cell">
          <span class="owner" data-test="token-owner">
            <AvatarChip :label="item.owner_email ?? ''" size="sm" />
            <span class="mono">{{ item.owner_email }}</span>
          </span>
        </td>
        <td class="cell mono">{{ item.name }}</td>
        <td class="cell">
          <!-- Each scope (clone/push) as its own small pill instead of a
               comma-joined string. Scopes are identifiers -> mono inside the pill;
               non-semantic -> neutral tone. -->
          <span class="scopes">
            <PillBadge v-for="scope in item.scopes" :key="scope" tone="neutral">
              <span class="mono">{{ scope }}</span>
            </PillBadge>
            <span v-if="item.scopes.length === 0" class="cell__muted">—</span>
          </span>
        </td>
        <td class="cell">
          <!-- Three states: expired (red), expiring-soon (amber warning), or a
               plain date / "Never". Expired and soon are mutually exclusive. -->
          <PillBadge v-if="isExpired(item)" tone="negative">
            Expired {{ formatDate(item.expires_at) }}
          </PillBadge>
          <PillBadge v-else-if="isExpiringSoon(item)" tone="warning">
            Expires {{ formatDate(item.expires_at) }}
          </PillBadge>
          <span v-else>{{ formatDate(item.expires_at) }}</span>
        </td>
        <td class="cell">{{ formatDate(item.last_used_at) }}</td>
      </template>
    </Table>

    <!-- The secret never reaches this view — the modal holds it locally only. -->
    <TokenCreateModal
      :open="modalOpen"
      :user-id="createUserId"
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

.cell {
  padding: var(--space-sm) var(--space-md);
  vertical-align: middle;
}

.scopes {
  display: inline-flex;
  flex-wrap: wrap;
  gap: var(--space-xs);
}

.owner {
  display: inline-flex;
  align-items: center;
  gap: var(--space-sm);
}

.cell__muted {
  color: var(--color-muted);
}
</style>
