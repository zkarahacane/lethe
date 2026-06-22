<script setup lang="ts">
// RepoDetailView (UI-02/UI-11/UI-12) — a single repository's overview, grants, and
// a recent-activity slot, with admin edit + destructive delete.
//
// Fetches the RepoDTO and its grants (?repo_id=, ListByRepo — D-08). The Overview
// panel renders path / upstream / auth-type (PillBadge) / created. The grants
// sub-panel lists the repo's grants via the Table primitive. The recent-activity
// sub-panel renders an EmptyState — there is no data source until the Phase 16
// audit store (D-05). A RoleGate-gated "Edit" opens RepoForm in edit mode (in a
// Modal); on `saved` the detail re-fetches. A RoleGate-gated "Delete" opens
// DestructiveConfirm with the repo path as the resource name and a blast-radius
// string; when the repo has active grants the delete REQUIRES type-to-confirm
// (high-stakes, D-13/UI-12). A cross-tenant / unknown id 404s server-side and is
// surfaced as a not-found state. The server requireAdmin is the real authority.

import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter, RouterLink } from 'vue-router'
import { ApiResponseError, del, get, getPushMaturity, NetworkError } from '@/api/client'
import type { GrantDTO, PushMaturity, RepoDTO } from '@/api/types'
import { buildCloneCommand, useCloneContext } from '@/composables/useCloneUrl'
import { useRole } from '@/composables/useRole'
import AppShell from '@/components/AppShell.vue'
import AppButton from '@/components/Button.vue'
import CloneButton from '@/components/CloneButton.vue'
import DestructiveConfirm from '@/components/DestructiveConfirm.vue'
import EmptyState from '@/components/EmptyState.vue'
import MappingTab from '@/views/MappingTab.vue'
import Modal from '@/components/Modal.vue'
import PillBadge from '@/components/PillBadge.vue'
import PushReviewTab from '@/views/PushReviewTab.vue'
import RepoForm from '@/components/RepoForm.vue'
import RoleGate from '@/components/RoleGate.vue'
import Table from '@/components/Table.vue'

const route = useRoute()
const router = useRouter()
const repoId = computed(() => String(route.params.id))

// Overview | Mapping | Push review segmented toggle (D-10, 29 D-08). The active
// tab carries the reserved blue indicator (the AppShell active-nav idiom). Local
// state keeps RepoDetailView a single component rather than a child route.
type Tab = 'overview' | 'mapping' | 'push'
const activeTab = ref<Tab>('overview')

const repo = ref<RepoDTO | null>(null)
const grants = ref<GrantDTO[]>([])

// Compact read-only maturity badge (PUSH-02, D-01): fed solely by
// GET .../push/maturity (computed server-side on read — no client derivation,
// no override). The endpoint is requireAdmin, so the fetch is admin-guarded and
// best-effort: null (member / nil seam 503 / transient failure) hides the row.
const { isAdmin } = useRole()
const maturityLevel = ref<PushMaturity['level'] | null>(null)

async function loadMaturity(): Promise<void> {
  if (!isAdmin.value) {
    return
  }
  try {
    const m = await getPushMaturity(repoId.value)
    maturityLevel.value = m.level
  } catch {
    maturityLevel.value = null
  }
}
const loading = ref(true)
const notFound = ref(false)
const errorMessage = ref('')

const editOpen = ref(false)
const deleteOpen = ref(false)
const deleting = ref(false)
const deleteError = ref('')

// Clone affordance (GitLab/GitHub idiom): the gateway git-clone command for this
// repo, built from the member-safe host + the caller's own tenant slug + repo.path
// (useCloneUrl). Hidden until host + slug resolve and the repo has loaded; the
// command carries the literal <your-token> placeholder, never a real PAT.
const clone = useCloneContext()
const cloneReady = computed(() => clone.ready.value && repo.value !== null)
const cloneCommand = computed(() =>
  repo.value === null
    ? ''
    : buildCloneCommand({ host: clone.host.value, slug: clone.slug.value, repoPath: repo.value.path }),
)

const grantColumns = [
  { key: 'user', label: 'Member' },
  { key: 'permission', label: 'Permission' },
  { key: 'created', label: 'Granted' },
]

// High-stakes delete: a repo with active grants requires type-to-confirm (D-13).
const hasGrants = computed(() => grants.value.length > 0)
const blastRadius = computed(() => {
  const n = grants.value.length
  const grantsLine = n === 0 ? 'It has no active grants.' : `Removes ${n} active grant${n === 1 ? '' : 's'}.`
  return `Deletes the repository proxy and its anonymization mapping. ${grantsLine} The upstream repository is not touched.`
})

function formatDate(iso: string | null): string {
  if (iso === null) {
    return 'Never'
  }
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleDateString()
}

async function load(): Promise<void> {
  loading.value = true
  notFound.value = false
  errorMessage.value = ''
  repo.value = null
  grants.value = []
  maturityLevel.value = null
  const id = repoId.value
  try {
    // Fetch the repo first: a cross-tenant / unknown id 404s here.
    repo.value = await get<RepoDTO>('/api/v1/repos/' + encodeURIComponent(id))
    grants.value = await get<GrantDTO[]>('/api/v1/grants?repo_id=' + encodeURIComponent(id))
    // Best-effort, non-blocking: the Maturity row appears when it resolves.
    void loadMaturity()
  } catch (err) {
    if (err instanceof ApiResponseError && err.status === 404) {
      notFound.value = true
    } else if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    loading.value = false
  }
}

function onEditSaved(updated: RepoDTO): void {
  repo.value = updated
  editOpen.value = false
  void load()
}

async function onConfirmDelete(): Promise<void> {
  deleteError.value = ''
  deleting.value = true
  try {
    await del('/api/v1/repos/' + encodeURIComponent(repoId.value))
    deleteOpen.value = false
    await router.push('/repos')
  } catch (err) {
    if (err instanceof ApiResponseError) {
      deleteError.value = err.message
    } else if (err instanceof NetworkError) {
      deleteError.value = err.message
    } else {
      deleteError.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    deleting.value = false
  }
}

onMounted(load)
watch(repoId, load)
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="repository"
    :heading="repo ? repo.path : 'Repository'"
    subtitle="Repository configuration, grants, and recent activity."
  >
    <template #action>
      <div v-if="repo" class="actions">
        <CloneButton v-if="cloneReady" :command="cloneCommand" id-base="repo-clone" />
        <RoleGate mode="disable" tooltip="Only administrators can edit repositories.">
          <template #default="{ disabled }">
            <AppButton variant="secondary" :disabled="disabled" data-test="repo-edit" @click="editOpen = true">
              Edit
            </AppButton>
          </template>
        </RoleGate>
        <RoleGate mode="disable" tooltip="Only administrators can delete repositories.">
          <template #default="{ disabled }">
            <AppButton variant="destructive" :disabled="disabled" data-test="repo-delete" @click="deleteOpen = true">
              Delete
            </AppButton>
          </template>
        </RoleGate>
      </div>
    </template>

    <p v-if="loading" class="state" role="status">Loading…</p>

    <EmptyState
      v-else-if="notFound"
      title="Repository not found"
      body="This repository does not exist in your Organization."
    >
      <RouterLink class="cell__link" to="/repos">Back to repositories</RouterLink>
    </EmptyState>

    <div v-else-if="errorMessage" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <template v-else-if="repo">
      <!-- Overview | Mapping segmented toggle (D-10). Active = reserved blue. -->
      <div class="tabs" role="tablist" aria-label="Repository sections">
        <button
          type="button"
          role="tab"
          class="tab"
          :class="{ 'tab--active': activeTab === 'overview' }"
          :aria-selected="activeTab === 'overview'"
          data-test="tab-overview"
          @click="activeTab = 'overview'"
        >
          Overview
        </button>
        <button
          type="button"
          role="tab"
          class="tab"
          :class="{ 'tab--active': activeTab === 'mapping' }"
          :aria-selected="activeTab === 'mapping'"
          data-test="tab-mapping"
          @click="activeTab = 'mapping'"
        >
          Mapping
        </button>
        <button
          type="button"
          role="tab"
          class="tab"
          :class="{ 'tab--active': activeTab === 'push' }"
          :aria-selected="activeTab === 'push'"
          data-test="tab-push"
          @click="activeTab = 'push'"
        >
          Push review
        </button>
      </div>

      <template v-if="activeTab === 'overview'">
      <section class="card" aria-labelledby="overview-title">
        <h2 id="overview-title" class="card__title">Overview</h2>
        <dl class="rows">
          <div class="row">
            <dt class="row__key">Path</dt>
            <dd class="row__val mono">{{ repo.path }}</dd>
          </div>
          <div class="row">
            <dt class="row__key">Upstream</dt>
            <dd class="row__val mono">{{ repo.upstream }}</dd>
          </div>
          <div class="row">
            <dt class="row__key">Upstream auth</dt>
            <dd class="row__val">
              <PillBadge tone="neutral">{{ repo.upstream_auth_type }}</PillBadge>
            </dd>
          </div>
          <!-- Compact two-state maturity badge (PUSH-02, D-01): read-only,
               amber LOW / green HIGH, never blue, never a score. Renders only
               when the admin-gated maturity fetch resolved. -->
          <div v-if="maturityLevel !== null" class="row">
            <dt class="row__key">Maturity</dt>
            <dd class="row__val">
              <PillBadge :tone="maturityLevel === 'HIGH' ? 'positive' : 'warning'" data-test="repo-maturity">
                {{
                  maturityLevel === 'HIGH'
                    ? 'Maturity: HIGH — pushes flow transparently'
                    : 'Maturity: LOW — pushes held for review'
                }}
              </PillBadge>
            </dd>
          </div>
          <div class="row">
            <dt class="row__key">Created</dt>
            <dd class="row__val">{{ formatDate(repo.created_at) }}</dd>
          </div>
        </dl>
      </section>

      <section class="card" aria-labelledby="grants-title">
        <h2 id="grants-title" class="card__title">Access grants</h2>
        <Table
          :columns="grantColumns"
          :items="grants"
          empty-title="No grants"
          empty-body="No members have access to this repository yet."
        >
          <template #row="{ item }">
            <td class="cell mono">
              <RouterLink class="cell__link" :to="`/users/${item.user_id}`">
                {{ item.user_id }}
              </RouterLink>
            </td>
            <td class="cell">
              <PillBadge :tone="item.permission === 'write' ? 'positive' : 'neutral'">
                {{ item.permission }}
              </PillBadge>
            </td>
            <td class="cell">{{ formatDate(item.created_at) }}</td>
          </template>
        </Table>
      </section>

      <section class="card" aria-labelledby="activity-title">
        <h2 id="activity-title" class="card__title">Recent activity</h2>
        <!-- No data source until the Phase 16 audit store (D-05). -->
        <EmptyState
          title="No activity yet"
          body="Activity will appear here once the audit store is enabled."
        />
      </section>
      </template>

      <!-- Mapping panel (UI-03/UI-15, D-10). Mounted on tab activation so its
           fetches don't run until the operator opens it. -->
      <MappingTab v-if="activeTab === 'mapping'" :repo-id="repoId" />

      <!-- Push review panel (PUSH-01/PUSH-02, 29 D-08). Same lazy-mount idiom:
           the held-push list + revealed diff fetches run only when opened. -->
      <PushReviewTab v-if="activeTab === 'push'" :repo-id="repoId" />
    </template>

    <!-- Edit form in a Modal (admin-gated by the action above + server requireAdmin). -->
    <Modal :open="editOpen" labelledby="repo-form-title" @close="editOpen = false">
      <RepoForm
        v-if="repo"
        mode="edit"
        :repo="repo"
        @saved="onEditSaved"
        @cancel="editOpen = false"
      />
    </Modal>

    <!-- Destructive delete: type-to-confirm when the repo has active grants (D-13). -->
    <DestructiveConfirm
      :open="deleteOpen"
      :resource-name="repo?.path ?? ''"
      :blast-radius="blastRadius"
      :require-type-to-confirm="hasGrants"
      confirm-label="Delete repository"
      @confirm="onConfirmDelete"
      @cancel="deleteOpen = false"
    />
    <p v-if="deleteError" class="state state--error" role="alert">{{ deleteError }}</p>
  </AppShell>
</template>

<style scoped>
.actions {
  display: flex;
  gap: var(--space-sm);
}

/* Overview | Mapping segmented toggle. Active tab = the reserved blue accent
   (the AppShell active-nav idiom); inactive tabs are muted. Tokens only. */
.tabs {
  display: flex;
  gap: var(--space-sm);
  border-bottom: 1px solid var(--color-border);
}

.tab {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: transparent;
  border: none;
  border-bottom: 2px solid transparent;
  color: var(--color-muted);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
  cursor: pointer;
}

.tab:hover {
  color: var(--color-text);
}

.tab--active {
  color: var(--color-blue);
  border-bottom-color: var(--color-blue);
}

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

.cell__link {
  color: var(--color-blue);
  text-decoration: none;
}

.cell__link:hover {
  text-decoration: underline;
}
</style>
