<script setup lang="ts">
// GrantsView (UI-06, D-08) — the user x repo access matrix.
//
// Assembled CLIENT-SIDE (D-08, Alt A) from ONE tenant-wide grant fetch
// (GET /api/v1/grants with NO query params) + the users list + the repos list.
// A lookup keyed `${user_id}:${repo_id}` -> GrantDTO renders each cell in O(1).
//
// Cell toggle (admin only, RoleGate / useRole.isAdmin — server requireAdmin is
// the real gate, T-15-19): an empty cell POSTs a grant and is inserted into the
// LOCAL reactive lookup; a granted cell DELETEs it and is removed from the lookup
// — the cell reflects the change IMMEDIATELY, with no full re-fetch of the three
// lists (success criterion #4). On ApiResponseError an inline message is shown;
// on 401 the client interceptor bounces (no local handling). Tokens-only styling;
// 44px cell hit targets.
//
// Cells render compact R/W chips (BL-04) instead of verbose "no access"/"WRITE"
// text: R lights when granted (read/clone is always implied), W lights on a write
// grant (write/push, green binding). A legend documents the chips, AvatarChips
// label the row/column headers, and each column shows a per-repo grant count
// derived from the already-loaded lookup (no extra fetch). The toggle wiring is
// unchanged — only the cell presentation.

import { computed, onMounted, ref } from 'vue'
import { ApiResponseError, del, get, NetworkError, post } from '@/api/client'
import type { GrantDTO, Permission, RepoDTO, UserDTO } from '@/api/types'
import { useRole } from '@/composables/useRole'
import AppShell from '@/components/AppShell.vue'
import AvatarChip from '@/components/AvatarChip.vue'
import EmptyState from '@/components/EmptyState.vue'

const { isAdmin } = useRole()

const users = ref<UserDTO[]>([])
const repos = ref<RepoDTO[]>([])
// Local reactive lookup keyed `${user_id}:${repo_id}` -> GrantDTO. Mutated in
// place on toggle so the matrix updates without re-fetching (success criterion #4).
const grantByCell = ref<Record<string, GrantDTO>>({})

const loading = ref(true)
const errorMessage = ref('')
// Per-cell toggle in-flight guard so a double-click can't fire two mutations.
const pending = ref<Record<string, boolean>>({})

function cellKey(userId: string, repoId: string): string {
  return `${userId}:${repoId}`
}

function grantFor(userId: string, repoId: string): GrantDTO | undefined {
  return grantByCell.value[cellKey(userId, repoId)]
}

// R/W flags for a cell, driving the compact pill toggles (BL-04). A grant lights
// R (read/clone is always implied); a `write` permission additionally lights W
// (write/push). No grant -> both off.
function cellRW(userId: string, repoId: string): { r: boolean; w: boolean } {
  const grant = grantByCell.value[cellKey(userId, repoId)]
  if (grant === undefined) {
    return { r: false, w: false }
  }
  return { r: true, w: grant.permission === 'write' }
}

// Per-repo grant count, derived purely from the already-loaded tenant-wide lookup
// (no extra fetch). Renders under each column header as "N granted".
const repoGrantCounts = computed<Record<string, number>>(() => {
  const counts: Record<string, number> = {}
  for (const grant of Object.values(grantByCell.value)) {
    counts[grant.repo_id] = (counts[grant.repo_id] ?? 0) + 1
  }
  return counts
})

function repoGrantCount(repoId: string): number {
  return repoGrantCounts.value[repoId] ?? 0
}

async function load(): Promise<void> {
  loading.value = true
  errorMessage.value = ''
  try {
    // Three fetches in parallel; the grant fetch is tenant-wide (NO params, D-08).
    const [u, r, g] = await Promise.all([
      get<UserDTO[]>('/api/v1/users'),
      get<RepoDTO[]>('/api/v1/repos'),
      get<GrantDTO[]>('/api/v1/grants'),
    ])
    users.value = u
    repos.value = r
    const lookup: Record<string, GrantDTO> = {}
    for (const grant of g) {
      lookup[cellKey(grant.user_id, grant.repo_id)] = grant
    }
    grantByCell.value = lookup
  } catch (err) {
    // Branch on ApiResponseError FIRST (WR-06): a 4xx on any of the three fetches
    // carries an { error } envelope and must surface its real message, not be
    // collapsed into the generic "couldn't reach the gateway" network copy.
    if (err instanceof ApiResponseError) {
      errorMessage.value = err.message
    } else if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    loading.value = false
  }
}

async function toggle(user: UserDTO, repo: RepoDTO): Promise<void> {
  // Defense-in-depth: the UI gate (server requireAdmin is authoritative, T-15-19).
  if (!isAdmin.value) {
    return
  }
  const key = cellKey(user.id, repo.id)
  if (pending.value[key]) {
    return
  }
  pending.value = { ...pending.value, [key]: true }
  errorMessage.value = ''
  const existing = grantByCell.value[key]
  try {
    if (existing === undefined) {
      // Grant: default to read permission (D-08 cell create).
      const permission: Permission = 'read'
      const created = await post<GrantDTO>('/api/v1/grants', {
        user_id: user.id,
        repo_id: repo.id,
        permission,
      })
      grantByCell.value = { ...grantByCell.value, [key]: created }
    } else {
      // Revoke.
      await del('/api/v1/grants/' + encodeURIComponent(existing.id))
      const next = { ...grantByCell.value }
      delete next[key]
      grantByCell.value = next
    }
  } catch (err) {
    if (err instanceof ApiResponseError) {
      errorMessage.value = err.message
    } else if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    const nextPending = { ...pending.value }
    delete nextPending[key]
    pending.value = nextPending
  }
}

onMounted(load)
</script>

<template>
  <AppShell
    section="Access"
    breadcrumb="grants"
    heading="Grants"
    subtitle="Repository access grants across members."
  >
    <p v-if="loading" class="state" role="status">Loading…</p>

    <div v-else-if="errorMessage && users.length === 0" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <EmptyState
      v-else-if="users.length === 0 || repos.length === 0"
      title="Nothing to grant yet"
      body="Add members and repositories before assigning access."
    />

    <template v-else>
      <p v-if="errorMessage" class="inline-error" role="alert">{{ errorMessage }}</p>
      <p v-if="!isAdmin" class="hint">Administrator role required to change grants.</p>

      <!-- Legend: explains the compact R/W chips so the matrix is self-documenting. -->
      <div class="legend" aria-hidden="true">
        <span class="legend__item">
          <span class="rw rw--on">R</span>
          <span class="legend__label">Read · clone</span>
        </span>
        <span class="legend__item">
          <span class="rw rw--write">W</span>
          <span class="legend__label">Write · push</span>
        </span>
        <span class="legend__item">
          <span class="rw">R</span>
          <span class="legend__label">No access</span>
        </span>
      </div>

      <div class="matrix-wrap">
        <table class="matrix">
          <thead>
            <tr>
              <th class="matrix__corner" scope="col">Member \ Repository</th>
              <th v-for="repo in repos" :key="repo.id" class="matrix__colhead" scope="col">
                <span class="colhead">
                  <span class="colhead__top">
                    <AvatarChip :label="repo.path" size="sm" />
                    <span class="mono colhead__path">{{ repo.path }}</span>
                  </span>
                  <!-- Per-repo grant count, derived from the loaded lookup (no fetch). -->
                  <span class="colhead__count">{{ repoGrantCount(repo.id) }} granted</span>
                </span>
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="user in users" :key="user.id">
              <th class="matrix__rowhead" scope="row">
                <span class="rowhead">
                  <AvatarChip :label="user.email" size="sm" />
                  <span class="mono">{{ user.email }}</span>
                </span>
              </th>
              <td v-for="repo in repos" :key="repo.id" class="matrix__td">
                <button
                  type="button"
                  class="cell"
                  :class="{ 'cell--granted': grantFor(user.id, repo.id) !== undefined }"
                  data-test="grant-cell"
                  :data-user="user.id"
                  :data-repo="repo.id"
                  :data-granted="grantFor(user.id, repo.id) !== undefined ? 'true' : 'false'"
                  :disabled="!isAdmin || pending[cellKey(user.id, repo.id)]"
                  :aria-pressed="grantFor(user.id, repo.id) !== undefined"
                  :aria-label="
                    `${grantFor(user.id, repo.id) ? 'Revoke' : 'Grant'} access for ${user.email} on ${repo.path}`
                  "
                  @click="toggle(user, repo)"
                >
                  <!-- Compact R/W chips replace the verbose 'no access'/'WRITE' text.
                       R lights when granted (read is always implied); W lights on a
                       write grant. The click still drives the existing toggle wiring. -->
                  <span class="rw" :class="{ 'rw--on': cellRW(user.id, repo.id).r }">R</span>
                  <span class="rw" :class="{ 'rw--write': cellRW(user.id, repo.id).w }">W</span>
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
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

.inline-error {
  margin: 0 0 var(--space-md);
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.hint {
  margin: 0 0 var(--space-md);
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.legend {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--space-lg);
  margin: 0 0 var(--space-md);
}

.legend__item {
  display: inline-flex;
  align-items: center;
  gap: var(--space-sm);
}

.legend__label {
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.matrix-wrap {
  overflow-x: auto;
}

.matrix {
  border-collapse: collapse;
  font-size: var(--font-size-body);
  color: var(--color-text);
}

.matrix__corner,
.matrix__colhead {
  padding: var(--space-sm) var(--space-md);
  text-align: left;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  border-bottom: 1px solid var(--color-border);
}

.matrix__rowhead {
  padding: var(--space-sm) var(--space-md);
  text-align: left;
  color: var(--color-text);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  white-space: nowrap;
  border-bottom: 1px solid var(--color-border);
}

.rowhead {
  display: inline-flex;
  align-items: center;
  gap: var(--space-sm);
}

.colhead {
  display: inline-flex;
  flex-direction: column;
  gap: var(--space-xs);
}

.colhead__top {
  display: inline-flex;
  align-items: center;
  gap: var(--space-sm);
}

.colhead__path {
  color: var(--color-text);
}

.colhead__count {
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-regular);
  text-transform: none;
  letter-spacing: 0;
}

.matrix__td {
  padding: var(--space-xs);
  border-bottom: 1px solid var(--color-border);
}

.cell {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: var(--space-xs);
  width: 100%;
  min-width: 96px;
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  font-family: var(--font-sans);
  cursor: pointer;
}

.cell:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

/* Granted cells get the green write/positive border accent. */
.cell--granted {
  border-color: var(--color-green);
}

/* R/W chip — a small mono toggle pill. Off = muted outline; R-on = neutral text;
   W-on = green (write/push binding). Used both in cells and the legend. */
.rw {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 22px;
  height: 22px;
  border-radius: 999px;
  border: 1px solid var(--color-border);
  background: transparent;
  color: var(--color-muted);
  font-family: var(--font-mono);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  line-height: 1;
}

.rw--on {
  border-color: var(--color-text);
  color: var(--color-text);
}

.rw--write {
  border-color: var(--color-green);
  color: var(--color-green);
}
</style>
