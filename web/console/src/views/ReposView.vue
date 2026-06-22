<script setup lang="ts">
// ReposView (UI-02) — the repositories list.
//
// Fetches GET /api/v1/repos and renders the RepoDTO list via the Table primitive
// with a filter input + an "N of M" count and an EmptyState when the org has no
// repos. Each row links to /repos/:id. The "New repository" primary action is
// RoleGate-gated and routes to the create form (the form itself ships in 15-06 —
// we link to the route, we do not import RepoForm here, to keep file ownership
// disjoint between the read-views plan and the write-forms plan).

import { computed, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { get, NetworkError } from '@/api/client'
import type { GrantDTO, RepoDTO } from '@/api/types'
import { buildCloneCommand, useCloneContext } from '@/composables/useCloneUrl'
import AppShell from '@/components/AppShell.vue'
import AppButton from '@/components/Button.vue'
import EmptyState from '@/components/EmptyState.vue'
import PillBadge from '@/components/PillBadge.vue'
import RoleGate from '@/components/RoleGate.vue'
import Table from '@/components/Table.vue'

const baseColumns = [
  { key: 'path', label: 'Path' },
  { key: 'upstream', label: 'Upstream' },
  { key: 'auth', label: 'Auth' },
  { key: 'grants', label: 'Grants' },
  { key: 'created', label: 'Created' },
]

// Clone affordance: the gateway git-clone command per repo (useCloneUrl), copied
// straight from the list. The CLONE column header + the per-row <td> are BOTH gated
// on `cloneReady` so they stay in sync (no empty column before host/slug resolve).
// The command carries the literal <your-token> placeholder, never a real PAT.
const clone = useCloneContext()
const cloneReady = computed(() => clone.ready.value)
const copiedRepo = ref<string | null>(null)
const columns = computed(() =>
  cloneReady.value ? [...baseColumns, { key: 'clone', label: 'Clone' }] : baseColumns,
)

async function copyClone(item: RepoDTO): Promise<void> {
  const command = buildCloneCommand({
    host: clone.host.value,
    slug: clone.slug.value,
    repoPath: item.path,
  })
  if (command === '') {
    return
  }
  try {
    await navigator.clipboard.writeText(command)
  } catch {
    // No rendered command element in the list row to select as a fallback; the
    // async clipboard API is universally available in supported browsers.
  }
  copiedRepo.value = item.id
}

const repos = ref<RepoDTO[]>([])
const grants = ref<GrantDTO[]>([])
const loading = ref(true)
const errorMessage = ref('')
const filter = ref('')

// Per-repo grant counts, aggregated CLIENT-SIDE from ONE tenant-wide grant fetch
// (GET /api/v1/grants, no params — mirrors GrantsView's Alt A). No per-repo fetch:
// the GRANTS column reads this lookup in O(1).
const grantCountByRepo = computed<Record<string, number>>(() => {
  const counts: Record<string, number> = {}
  for (const grant of grants.value) {
    counts[grant.repo_id] = (counts[grant.repo_id] ?? 0) + 1
  }
  return counts
})

function repoGrantCount(repoId: string): number {
  return grantCountByRepo.value[repoId] ?? 0
}

const filtered = computed<RepoDTO[]>(() => {
  const q = filter.value.trim().toLowerCase()
  if (q === '') {
    return repos.value
  }
  return repos.value.filter(
    (r) => r.path.toLowerCase().includes(q) || r.upstream.toLowerCase().includes(q),
  )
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

async function load(): Promise<void> {
  loading.value = true
  errorMessage.value = ''
  try {
    // Two fetches in parallel: the repo list and the tenant-wide grant list (no
    // params, D-08) used to derive the per-repo GRANTS counts (BL-01a).
    const [r, g] = await Promise.all([
      get<RepoDTO[]>('/api/v1/repos'),
      get<GrantDTO[]>('/api/v1/grants'),
    ])
    repos.value = r
    grants.value = g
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

onMounted(load)
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="repositories"
    heading="Repositories"
    subtitle="Anonymized repositories proxied by this gateway."
  >
    <template #action>
      <RoleGate mode="disable" tooltip="Only administrators can add repositories.">
        <template #default="{ disabled }">
          <RouterLink to="/repos/new" custom v-slot="{ navigate }">
            <AppButton variant="primary" :disabled="disabled" @click="navigate">
              New repository
            </AppButton>
          </RouterLink>
        </template>
      </RoleGate>
    </template>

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
          placeholder="Filter repositories…"
          aria-label="Filter repositories"
        />
        <span class="toolbar__count">{{ filtered.length }} of {{ repos.length }}</span>
      </div>

      <Table :columns="columns" :items="filtered">
        <template #empty>
          <!-- Two distinct copy paths via the Table #empty slot (D-06): a
               zero-results state when a filter is active vs a true empty state
               when the org has no repos at all. Wording mirrors AuditView. -->
          <EmptyState
            v-if="hasActiveFilter"
            title="No matching repositories"
            body="No repositories match your filter. Clear the search to see all."
          >
            <AppButton variant="secondary" @click="filter = ''">Clear filter</AppButton>
          </EmptyState>
          <EmptyState
            v-else
            title="No repositories yet"
            body="Create a repository to start anonymizing clones."
          />
        </template>
        <template #row="{ item }">
          <td class="cell">
            <RouterLink class="cell__link mono" :to="`/repos/${item.id}`">
              {{ item.path }}
            </RouterLink>
          </td>
          <td class="cell mono">{{ item.upstream }}</td>
          <td class="cell">
            <!-- Auth mode as a pill: `token` (private upstream) gets emphasis,
                 `public` stays neutral. Neither is semantic — both NON-blue. -->
            <PillBadge :tone="item.upstream_auth_type === 'token' ? 'solid' : 'neutral'">
              {{ item.upstream_auth_type }}
            </PillBadge>
          </td>
          <td class="cell">
            <!-- Per-repo grant count, derived from the tenant-wide grant fetch
                 (BL-01a). A neutral pill with a mono count — non-semantic. -->
            <PillBadge tone="neutral">
              <span class="mono" data-test="repo-grant-count">{{ repoGrantCount(item.id) }}</span>
            </PillBadge>
          </td>
          <td class="cell">{{ formatDate(item.created_at) }}</td>
          <td v-if="cloneReady" class="cell">
            <!-- Copy the gateway git-clone command straight from the list row. The
                 command carries the literal <your-token> placeholder, never a PAT. -->
            <button
              type="button"
              class="clone-copy"
              :data-test="'repo-clone-copy-' + item.id"
              @click="copyClone(item)"
            >
              {{ copiedRepo === item.id ? 'Copied' : 'Copy clone URL' }}
            </button>
          </td>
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

.cell__link {
  color: var(--color-blue);
  text-decoration: none;
}

.cell__link:hover {
  text-decoration: underline;
}

/* Per-row "Copy clone URL" button — patterned on AccountView's .clone__copy. */
.clone-copy {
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
  white-space: nowrap;
}
</style>
