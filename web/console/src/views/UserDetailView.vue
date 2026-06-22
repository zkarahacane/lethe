<script setup lang="ts">
// UserDetailView (UI-04) — a single member's identity, tokens, and grants, plus
// the admin-only edit controls (BL-05): change role (admin↔member) and remove
// from the organization.
//
// Reads :id from the route and fetches the user, their tokens, and their grants.
// SECURITY (T-15-21): TokenDTO carries NO secret/hash field by construction, so
// no token secret can be rendered here — the raw secret only ever appears in the
// 15-06 shown-once create modal. A cross-tenant id 404s server-side, surfaced as
// a not-found state (existence is never revealed across orgs).
//
// EDIT CONTROLS (BL-05): the role control + "Remove from organization" are
// admin-gated (RoleGate / useRole). The server is the authority for both guards
// — the last-admin demotion guard and the self/last-admin removal guard surface
// as a 409 rendered inline — but the UI also avoids OFFERING an impossible
// demotion: when this is the last admin in the org it disables the member option
// and the remove action and explains why. A member viewing their own page sees
// the role read-only (RoleGate hides the controls).

import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter, RouterLink } from 'vue-router'
import {
  ApiResponseError,
  get,
  NetworkError,
  removeUser,
  updateUserRole,
} from '@/api/client'
import type { GrantDTO, Role, TokenDTO, UserDTO } from '@/api/types'
import { useRole } from '@/composables/useRole'
import { useAuthStore } from '@/stores/auth'
import AppShell from '@/components/AppShell.vue'
import AppButton from '@/components/Button.vue'
import PillBadge from '@/components/PillBadge.vue'
import RoleGate from '@/components/RoleGate.vue'
import DestructiveConfirm from '@/components/DestructiveConfirm.vue'
import EmptyState from '@/components/EmptyState.vue'
import Table from '@/components/Table.vue'

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const { isAdmin } = useRole()

const userId = computed(() => String(route.params.id))

const user = ref<UserDTO | null>(null)
const tokens = ref<TokenDTO[]>([])
const grants = ref<GrantDTO[]>([])
const loading = ref(true)
const notFound = ref(false)
const errorMessage = ref('')

// Org-wide admin count, used ONLY to avoid offering an impossible demotion/removal
// in the UI (the server 409 stays authoritative). Null until the admin list loads.
const adminCount = ref<number | null>(null)

// Role-change control state.
const savingRole = ref(false)
const roleError = ref('')

// Remove-from-org control state.
const removeOpen = ref(false)
const removing = ref(false)
const removeError = ref('')

const tokenColumns = [
  { key: 'name', label: 'Name' },
  { key: 'scopes', label: 'Scopes' },
  { key: 'expires', label: 'Expires' },
  { key: 'last_used', label: 'Last used' },
]

const grantColumns = [
  { key: 'repo', label: 'Repository' },
  { key: 'permission', label: 'Permission' },
  { key: 'created', label: 'Granted' },
]

// True when the viewer is looking at their own detail page. A member viewing self
// sees the role read-only (RoleGate hides the controls); even an admin cannot
// remove themselves (the server self-guard 409s), so the remove action is hidden.
const isSelf = computed(() => auth.currentUser?.user.id === user.value?.id)

// This user is the org's only admin when they are an admin and exactly one admin
// exists. Demotion/removal would orphan the org, so the UI blocks both (the
// server enforces this regardless via a 409).
const isLastAdmin = computed(
  () => user.value?.role === 'admin' && adminCount.value === 1,
)

function formatDate(iso: string | null): string {
  if (iso === null) {
    return 'Never'
  }
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleDateString()
}

function describeError(err: unknown): string {
  if (err instanceof ApiResponseError) {
    return err.message
  }
  if (err instanceof NetworkError) {
    return err.message
  }
  return "Couldn't reach the gateway. Check your connection and retry."
}

async function load(): Promise<void> {
  loading.value = true
  notFound.value = false
  errorMessage.value = ''
  roleError.value = ''
  removeError.value = ''
  user.value = null
  tokens.value = []
  grants.value = []
  adminCount.value = null
  const id = userId.value
  try {
    // Fetch identity first: a cross-tenant / unknown id 404s here.
    user.value = await get<UserDTO>('/api/v1/users/' + encodeURIComponent(id))
    const [t, g] = await Promise.all([
      get<TokenDTO[]>('/api/v1/tokens?user_id=' + encodeURIComponent(id)),
      get<GrantDTO[]>('/api/v1/grants?user_id=' + encodeURIComponent(id)),
    ])
    tokens.value = t
    grants.value = g
    // Admins additionally fetch the member list to count admins for the
    // last-admin UI guard. A member cannot list users, so skip it for them — the
    // edit controls are admin-only anyway.
    if (isAdmin.value) {
      await loadAdminCount()
    }
  } catch (err) {
    if (err instanceof ApiResponseError && err.status === 404) {
      notFound.value = true
    } else {
      errorMessage.value = describeError(err)
    }
  } finally {
    loading.value = false
  }
}

async function loadAdminCount(): Promise<void> {
  try {
    const users = await get<UserDTO[]>('/api/v1/users')
    adminCount.value = users.filter((u) => u.role === 'admin').length
  } catch {
    // Non-fatal: if the count can't load, leave it null. The server 409 still
    // protects the last admin; we just can't pre-disable the control.
    adminCount.value = null
  }
}

// The blast radius shown in the remove confirmation: how much access is dropped.
const removeBlastRadius = computed(() => {
  const t = tokens.value.length
  const g = grants.value.length
  const tokenWord = t === 1 ? 'token' : 'tokens'
  const grantWord = g === 1 ? 'grant' : 'grants'
  return `${t} ${tokenWord} + ${g} ${grantWord} lose access. The member is removed from this organization.`
})

async function onChangeRole(next: Role): Promise<void> {
  if (user.value === null || next === user.value.role) {
    return
  }
  roleError.value = ''
  savingRole.value = true
  try {
    const updated = await updateUserRole(user.value.id, next)
    user.value = updated
    // Refresh the admin count so the last-admin guard reflects the new role mix.
    await loadAdminCount()
  } catch (err) {
    roleError.value = describeError(err)
  } finally {
    savingRole.value = false
  }
}

function onRoleSelect(event: Event): void {
  const next = (event.target as HTMLSelectElement).value as Role
  void onChangeRole(next)
}

async function onConfirmRemove(): Promise<void> {
  if (user.value === null) {
    return
  }
  removeError.value = ''
  removing.value = true
  try {
    await removeUser(user.value.id)
    removeOpen.value = false
    await router.push('/users')
  } catch (err) {
    removeError.value = describeError(err)
  } finally {
    removing.value = false
  }
}

onMounted(load)
watch(userId, load)
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="member"
    :heading="user ? user.email : 'Member'"
    subtitle="Member identity, tokens, and grants."
  >
    <p v-if="loading" class="state" role="status">Loading…</p>

    <EmptyState
      v-else-if="notFound"
      title="Member not found"
      body="This member does not exist in your Organization."
    >
      <RouterLink class="cell__link" to="/users">Back to members</RouterLink>
    </EmptyState>

    <div v-else-if="errorMessage" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <template v-else-if="user">
      <section class="card" aria-labelledby="identity-title">
        <h2 id="identity-title" class="card__title">Identity</h2>
        <dl class="rows">
          <div class="row">
            <dt class="row__key">Email</dt>
            <dd class="row__val mono">{{ user.email }}</dd>
          </div>
          <div class="row">
            <dt class="row__key">Role</dt>
            <dd class="row__val">
              <!--
                Admin-gated role control. RoleGate HIDES it for a member (they see
                only the read-only badge fallback). The last admin cannot be
                demoted: the member option is disabled and a hint explains why
                (the server also 409s the demotion regardless).
              -->
              <RoleGate>
                <div class="role-edit">
                  <select
                    class="role-edit__select"
                    :value="user.role"
                    :disabled="savingRole"
                    aria-label="Member role"
                    data-test="role-select"
                    @change="onRoleSelect"
                  >
                    <option value="admin">Admin</option>
                    <option value="member" :disabled="isLastAdmin">Member</option>
                  </select>
                  <span v-if="savingRole" class="role-edit__status" role="status">Saving…</span>
                </div>
                <p
                  v-if="isLastAdmin"
                  class="role-edit__hint"
                  data-test="last-admin-hint"
                >
                  This is the only admin. Promote another member to admin before
                  demoting them.
                </p>
                <p v-if="roleError" class="role-edit__error" role="alert" data-test="role-error">
                  {{ roleError }}
                </p>
              </RoleGate>
              <!-- Member (or self-as-member) read-only fallback: just the badge. -->
              <PillBadge v-if="!isAdmin" tone="neutral">
                {{ user.role === 'admin' ? 'Admin' : 'Member' }}
              </PillBadge>
            </dd>
          </div>
          <div class="row">
            <dt class="row__key">User ID</dt>
            <dd class="row__val mono">{{ user.id }}</dd>
          </div>
          <div class="row">
            <dt class="row__key">Created</dt>
            <dd class="row__val">{{ formatDate(user.created_at) }}</dd>
          </div>
        </dl>
      </section>

      <section class="card" aria-labelledby="tokens-title">
        <h2 id="tokens-title" class="card__title">Tokens</h2>
        <!-- TokenDTO has no secret field — no secret is rendered (T-15-21). -->
        <Table
          :columns="tokenColumns"
          :items="tokens"
          empty-title="No tokens"
          empty-body="This member has no personal access tokens."
        >
          <template #row="{ item }">
            <td class="cell mono">{{ item.name }}</td>
            <td class="cell mono">{{ item.scopes.join(', ') }}</td>
            <td class="cell">{{ formatDate(item.expires_at) }}</td>
            <td class="cell">{{ formatDate(item.last_used_at) }}</td>
          </template>
        </Table>
      </section>

      <section class="card" aria-labelledby="grants-title">
        <h2 id="grants-title" class="card__title">Grants</h2>
        <Table
          :columns="grantColumns"
          :items="grants"
          empty-title="No grants"
          empty-body="This member has no repository access grants."
        >
          <template #row="{ item }">
            <td class="cell mono">
              <RouterLink class="cell__link" :to="`/repos/${item.repo_id}`">
                {{ item.repo_id }}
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

      <!--
        Danger zone — admin-only, hidden for the viewer's own page (an admin
        cannot remove themselves; the server self-guard 409s) and disabled for the
        last admin (removing them would orphan the org; the server also 409s).
      -->
      <RoleGate v-if="!isSelf">
        <section class="card card--danger" aria-labelledby="danger-title">
          <h2 id="danger-title" class="card__title">Danger zone</h2>
          <p class="danger__copy">
            Removing a member revokes their tokens and grants immediately and
            removes them from this organization.
          </p>
          <p v-if="isLastAdmin" class="role-edit__hint" data-test="remove-last-admin-hint">
            The only admin cannot be removed. Promote another member to admin first.
          </p>
          <div class="danger__actions">
            <AppButton
              variant="destructive"
              :disabled="isLastAdmin || removing"
              :loading="removing"
              data-test="remove-user"
              @click="removeOpen = true"
            >
              Remove from organization
            </AppButton>
          </div>
          <p v-if="removeError" class="role-edit__error" role="alert" data-test="remove-error">
            {{ removeError }}
          </p>
        </section>
      </RoleGate>

      <DestructiveConfirm
        :open="removeOpen"
        :resource-name="user.email"
        :blast-radius="removeBlastRadius"
        confirm-label="Remove member"
        @confirm="onConfirmRemove"
        @cancel="removeOpen = false"
      />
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

.card {
  padding: var(--space-lg);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.card--danger {
  border-color: var(--color-red);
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

.role-edit {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: var(--space-sm);
}

.role-edit__select {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
}

.role-edit__select:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.role-edit__status {
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.role-edit__hint {
  margin: var(--space-xs) 0 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  text-align: right;
}

.role-edit__error {
  margin: var(--space-xs) 0 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  text-align: right;
}

.danger__copy {
  margin: 0 0 var(--space-md);
  color: var(--color-muted);
  font-size: var(--font-size-body);
  line-height: var(--line-body);
}

.danger__actions {
  display: flex;
  justify-content: flex-start;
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
