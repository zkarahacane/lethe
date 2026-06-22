<script setup lang="ts">
// UsersView (UI-04) — the members list.
//
// Fetches GET /api/v1/users and renders the UserDTO list via the Table primitive
// with a filter + an "N of M" count and an EmptyState when empty. Each row links
// to /users/:id. The TOKENS and GRANTS columns read the per-user counts straight
// off the list DTO (token_count / grant_count — always present, default 0); no
// extra fetch (BL-01b). A `status === 'pending'` user (invited-but-not-yet-
// accepted) renders a neutral "Pending" badge after the email (D-13); active users
// render none. The "Invite member" action is RoleGate-gated and opens the shown-
// once invite modal.

import { computed, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { get, NetworkError } from '@/api/client'
import type { UserDTO } from '@/api/types'
import AppShell from '@/components/AppShell.vue'
import AvatarChip from '@/components/AvatarChip.vue'
import AppButton from '@/components/Button.vue'
import EmptyState from '@/components/EmptyState.vue'
import InviteCreateModal from '@/components/InviteCreateModal.vue'
import PillBadge from '@/components/PillBadge.vue'
import RoleGate from '@/components/RoleGate.vue'
import Table from '@/components/Table.vue'

const columns = [
  { key: 'email', label: 'Email' },
  { key: 'role', label: 'Role' },
  { key: 'tokens', label: 'Tokens' },
  { key: 'grants', label: 'Grants' },
  { key: 'created', label: 'Created' },
]

const users = ref<UserDTO[]>([])
const loading = ref(true)
const errorMessage = ref('')
const filter = ref('')
// Whether the shown-once invite modal is open.
const inviteOpen = ref(false)

const filtered = computed<UserDTO[]>(() => {
  const q = filter.value.trim().toLowerCase()
  if (q === '') {
    return users.value
  }
  return users.value.filter((u) => u.email.toLowerCase().includes(q))
})

// Drives the empty-vs-zero-results copy (D-06). An active filter means the empty
// table is a zero-results state ("no items match"), not a true empty state
// ("nothing ever created"). Mirrors AuditView.anyFilterSet().
const hasActiveFilter = computed<boolean>(() => filter.value.trim() !== '')

// Null-tolerant, matching the detail-view variant (WR-05): a missing/null date
// renders "Never" rather than the epoch ("1/1/1970").
function formatDate(iso: string | null): string {
  if (iso === null) {
    return 'Never'
  }
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleDateString()
}

function roleLabel(role: string): string {
  return role === 'admin' ? 'Admin' : 'Member'
}

async function load(): Promise<void> {
  loading.value = true
  errorMessage.value = ''
  try {
    users.value = await get<UserDTO[]>('/api/v1/users')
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

// After a successful invite, close the modal and re-fetch the list so the new
// pending member appears (with its "Pending" badge).
function onInvited(): void {
  inviteOpen.value = false
  load()
}

onMounted(load)
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="members"
    heading="Members"
    subtitle="People with access to this Organization."
  >
    <template #action>
      <RoleGate mode="disable" tooltip="Only administrators can invite members.">
        <template #default="{ disabled }">
          <AppButton variant="primary" :disabled="disabled" @click="inviteOpen = true">
            Invite member
          </AppButton>
        </template>
      </RoleGate>
    </template>

    <InviteCreateModal :open="inviteOpen" @close="inviteOpen = false" @created="onInvited" />

    <p v-if="loading" class="state" role="status">Loading…</p>

    <div v-else-if="errorMessage" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <template v-else>
      <div class="toolbar">
        <input
          v-model="filter"
          class="toolbar__filter"
          type="search"
          placeholder="Filter members…"
          aria-label="Filter members"
        />
        <span class="toolbar__count">{{ filtered.length }} of {{ users.length }}</span>
      </div>

      <Table :columns="columns" :items="filtered">
        <template #empty>
          <!-- Two distinct copy paths via the Table #empty slot (D-06): a
               zero-results state when a filter is active vs a true empty state
               when the org has no members at all. Wording mirrors AuditView. -->
          <EmptyState
            v-if="hasActiveFilter"
            title="No matching members"
            body="No members match your filter. Clear the search to see all."
          >
            <AppButton variant="secondary" @click="filter = ''">Clear filter</AppButton>
          </EmptyState>
          <EmptyState
            v-else
            title="No members yet"
            body="Invite a member to give them access to this Organization."
          />
        </template>
        <template #row="{ item }">
          <td class="cell">
            <span class="cell__email">
              <!-- 2-letter monogram derived from the email (decorative; the email
                   link below is the accessible label). -->
              <AvatarChip :label="item.email" size="sm" />
              <RouterLink class="cell__link mono" :to="`/users/${item.id}`">
                {{ item.email }}
              </RouterLink>
              <!-- Pending = invited-but-not-yet-accepted (D-13). Neutral lifecycle
                   state, not semantic. Active users render NO badge (absence = active). -->
              <PillBadge v-if="item.status === 'pending'" tone="neutral">Pending</PillBadge>
            </span>
          </td>
          <td class="cell">
            <!-- Admin gets the heavier `solid` pill, member the muted `neutral`
                 one — distinct tones, both NON-blue per the locked role-pill rule. -->
            <PillBadge :tone="item.role === 'admin' ? 'solid' : 'neutral'">
              {{ roleLabel(item.role) }}
            </PillBadge>
          </td>
          <td class="cell">
            <!-- Per-user token count, read straight off the list DTO (BL-01b). -->
            <PillBadge tone="neutral">
              <span class="mono" data-test="user-token-count">{{ item.token_count }}</span>
            </PillBadge>
          </td>
          <td class="cell">
            <!-- Per-user grant count, read straight off the list DTO (BL-01b). -->
            <PillBadge tone="neutral">
              <span class="mono" data-test="user-grant-count">{{ item.grant_count }}</span>
            </PillBadge>
          </td>
          <td class="cell">{{ formatDate(item.created_at) }}</td>
        </template>
      </Table>
    </template>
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

.toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-md);
  margin-bottom: var(--space-md);
}

.toolbar__filter {
  flex: 1 1 auto;
  max-width: 360px;
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
}

.toolbar__filter:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.toolbar__count {
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  white-space: nowrap;
}

.cell {
  padding: var(--space-sm) var(--space-md);
  vertical-align: middle;
}

.cell__email {
  display: inline-flex;
  align-items: center;
  gap: var(--space-sm);
}

.cell__link {
  color: var(--color-blue);
  text-decoration: none;
}

.cell__link:hover {
  text-decoration: underline;
}
</style>
