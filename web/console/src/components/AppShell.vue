<script setup lang="ts">
// AppShell primitive (D-14, D-15).
//
// Top bar: section + breadcrumb (left); demo role toggle + `demo` badge + theme
// toggle + role pill (right). Page-header slot: H1 + one-line subtitle + a
// primary-action slot (top-right). Technical identifiers render in monospace.
//
// The demo role toggle is a SCAFFOLD affordance (D-16 demonstration): it flips a
// local "viewing as" role so reviewers can see member vs admin adaptation without
// a second account. It drives the store's `effectiveRole` override ONLY — it never
// mutates the cached /me identity (auth.user) and makes no API call (WR-02).

import { computed, onMounted, provide, ref } from 'vue'
import { useAuthStore } from '@/stores/auth'
import { get } from '@/api/client'
import type { Role, TenantDTO, TenantStatus } from '@/api/types'
import PillBadge from '@/components/PillBadge.vue'
import RoleGate from '@/components/RoleGate.vue'
import TenantSwitcher from '@/components/TenantSwitcher.vue'
import ThemeToggle from '@/components/ThemeToggle.vue'

// Primary navigation (Phase-14 gap fill). Every authenticated view wraps AppShell,
// so this is the single nav surface that makes the whole console navigable. The
// links are declared explicitly in the template (one literal RouterLink per route)
// so each destination is statically greppable; order mirrors router/index.ts. Audit
// is admin-only — RoleGate-wrapped below (the server tenant+role gate stays
// authoritative). Active marking + aria-current are derived per-link via RouterLink's
// scoped slot (isActive / isExactActive), so we don't hand-maintain an array.

defineProps<{
  section: string
  breadcrumb?: string
  heading: string
  subtitle?: string
}>()

const auth = useAuthStore()

// Reflect the EFFECTIVE (demo-overridable) role in the toggle state, the role
// pill, and the admin/member affordance gating — not the immutable real identity.
const role = computed<Role>(() => auth.effectiveRole ?? 'member')
const roleLabel = computed(() => (role.value === 'admin' ? 'Admin' : 'Member'))

// Demo-only: set the store's "viewing-as" override to preview member/admin
// adaptation. The real authenticated role (auth.user.user.role) is left untouched.
function setDemoRole(next: Role): void {
  auth.setDemoRole(next)
}

// --- org-suspension state (MGMT-04, D-12, SC#4) ---
//
// The banner is hosted here so it renders above every routed view, exactly once.
// On mount we read the caller's tenant id from the cached /me identity and fetch
// the tenant: reads STAY OPEN while suspended (D-12), so this GET succeeds and
// lets us render the banner. On any failure we leave the status null — the shell
// MUST NOT be blocked or blanked; the banner simply does not render.
const tenantStatus = ref<TenantStatus | null>(null)
const suspended = computed(() => tenantStatus.value === 'suspended')

// Expose the suspended state to descendants so opt-in mutation affordances can
// render disabled-with-tooltip (defense in depth — the server 403 from 16-02 is
// the authoritative gate). Token-only mechanism: a plain Vue provide of a
// computed ref.
provide('orgSuspended', suspended)

onMounted(async () => {
  const tenantId = auth.currentUser?.user.tenant_id
  if (!tenantId) {
    return
  }
  try {
    const tenant = await get<TenantDTO>('/api/v1/tenants/' + tenantId)
    tenantStatus.value = tenant.status
  } catch {
    // Reads are allowed while suspended, but any failure (network, 404, etc.)
    // must NOT break the shell — leave the status null so the banner is absent.
    tenantStatus.value = null
  }
})
</script>

<template>
  <div class="shell">
    <header class="shell__topbar">
      <div class="shell__crumbs">
        <span class="shell__section">{{ section }}</span>
        <template v-if="breadcrumb">
          <span class="shell__sep" aria-hidden="true">/</span>
          <span class="shell__breadcrumb mono">{{ breadcrumb }}</span>
        </template>
      </div>

      <div class="shell__controls">
        <!-- Active-organization switcher (UI-16): Kubernetes-namespace-style chooser,
             first in the controls cluster so the active org is visible at all times. -->
        <TenantSwitcher />
        <div class="shell__roleswitch" role="group" aria-label="Demo role">
          <button
            type="button"
            :class="['shell__rolebtn', { 'is-active': role === 'admin' }]"
            :aria-pressed="role === 'admin'"
            @click="setDemoRole('admin')"
          >
            Admin
          </button>
          <button
            type="button"
            :class="['shell__rolebtn', { 'is-active': role === 'member' }]"
            :aria-pressed="role === 'member'"
            @click="setDemoRole('member')"
          >
            Member
          </button>
        </div>
        <PillBadge tone="warning">demo</PillBadge>
        <ThemeToggle />
        <PillBadge tone="neutral">{{ roleLabel }}</PillBadge>
      </div>
    </header>

    <div class="shell__body">
      <!-- Primary navigation — left sidebar. Single semantic nav landmark for the
           authenticated console. The active link is marked with the reserved blue
           accent token (var(--color-blue)) and RouterLink emits aria-current="page"
           on it; "/" uses exact-active so it isn't perpetually active. Audit is the
           sole admin-gated entry (RoleGate); the server gate stays authoritative. -->
      <nav class="shell__nav" aria-label="Primary">
        <!-- Dashboard: exact-active only — "/" otherwise prefix-matches every route.
             RouterLink natively emits aria-current="page" on the active link (the
             value below is the RouterLink default, set explicitly for clarity). -->
        <RouterLink
          to="/"
          class="shell__navlink"
          active-class="is-loose-active"
          exact-active-class="is-active"
          aria-current-value="page"
        >
          Dashboard
        </RouterLink>

        <RouterLink
          to="/repos"
          class="shell__navlink"
          active-class="is-active"
          aria-current-value="page"
        >
          Repositories
        </RouterLink>

        <RouterLink
          to="/users"
          class="shell__navlink"
          active-class="is-active"
          aria-current-value="page"
        >
          Members
        </RouterLink>

        <RouterLink
          to="/tokens"
          class="shell__navlink"
          active-class="is-active"
          aria-current-value="page"
        >
          Tokens
        </RouterLink>

        <RouterLink
          to="/grants"
          class="shell__navlink"
          active-class="is-active"
          aria-current-value="page"
        >
          Grants
        </RouterLink>

        <!-- Audit log: admin-only. Members never see the entry (RoleGate hides it);
             the server tenant+role gate remains the authoritative control. -->
        <RoleGate>
          <RouterLink
            to="/audit"
            class="shell__navlink"
            active-class="is-active"
            aria-current-value="page"
          >
            Audit log
          </RouterLink>
        </RoleGate>

        <RouterLink
          to="/settings"
          class="shell__navlink"
          active-class="is-active"
          aria-current-value="page"
        >
          Settings
        </RouterLink>
      </nav>

      <div class="shell__page">
        <!-- Org-suspension banner (MGMT-04, D-12, SC#4). Sits BETWEEN the top bar and
             the page header so it appears above every routed view. role="status" (a
             persistent condition, not a transient alert); no dismiss control — it
             disappears automatically when status flips back to active. Amber via the
             locked --color-amber warning binding on a bordered surface (no new fill). -->
        <div
          v-if="suspended"
          class="shell__banner"
          role="status"
          aria-labelledby="shell-suspended-title"
        >
          <p id="shell-suspended-title" class="shell__banner-title">Organization suspended</p>
          <p class="shell__banner-body">
            This Organization is suspended. You can view data, but changes are disabled
            until it's reactivated.
          </p>
        </div>

        <main class="shell__main">
          <div class="shell__pagehead">
            <div class="shell__headtext">
              <h1 class="shell__h1">{{ heading }}</h1>
              <p v-if="subtitle" class="shell__subtitle">{{ subtitle }}</p>
            </div>
            <div class="shell__action"><slot name="action" /></div>
          </div>

          <div class="shell__content">
            <slot />
          </div>
        </main>
      </div>
    </div>
  </div>
</template>

<style scoped>
.shell {
  min-height: 100vh;
  background: var(--color-bg);
  color: var(--color-text);
}

.mono {
  font-family: var(--font-mono);
}

/* Body row: left nav sidebar + the page column (banner + main). The topbar stays
   full-width above this row. Min-height fills the viewport minus the topbar so the
   sidebar border runs the full height. */
.shell__body {
  display: flex;
  align-items: stretch;
  min-height: calc(100vh - var(--hit-target));
}

/* Primary nav — vertical sidebar. Token-only: surface fill, bordered right edge,
   8-point rhythm. Scrollable if it ever overflows; no new dependency. */
.shell__nav {
  display: flex;
  flex-direction: column;
  gap: var(--space-xs);
  flex: 0 0 auto;
  width: 220px;
  padding: var(--space-md) var(--space-sm);
  background: var(--color-surface);
  border-right: 1px solid var(--color-border);
  overflow-y: auto;
}

.shell__navlink {
  display: block;
  min-height: var(--hit-target);
  padding: var(--space-sm) var(--space-md);
  border-radius: 6px;
  border-left: 3px solid transparent;
  color: var(--color-muted);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
  line-height: var(--line-body);
  text-decoration: none;
}

.shell__navlink:hover {
  background: var(--color-bg);
  color: var(--color-text);
}

/* Active route: reserved blue accent (text + left indicator) per the design freeze.
   Blue stays exclusive to the active nav entry. RouterLink applies `is-active`:
   for "/" it is bound to exact-active-class so the dashboard lights only on "/",
   not on nested routes (its broad-active state maps to the unstyled
   `is-loose-active` class); every other link uses prefix active-class. */
.shell__navlink.is-active {
  color: var(--color-blue);
  border-left-color: var(--color-blue);
}

/* The RoleGate wrapper is an inline-flex span; let the gated link fill the column. */
.shell__nav :deep(.role-gate) {
  display: block;
}

/* Page column to the right of the nav — owns the banner and the main region. */
.shell__page {
  flex: 1 1 auto;
  min-width: 0;
}

.shell__topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-md);
  padding: var(--space-sm) var(--space-lg);
  min-height: var(--hit-target);
  background: var(--color-surface);
  border-bottom: 1px solid var(--color-border);
}

.shell__crumbs {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.shell__section {
  color: var(--color-text);
}

.shell__sep {
  color: var(--color-muted);
}

.shell__breadcrumb {
  color: var(--color-muted);
}

.shell__controls {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
}

.shell__roleswitch {
  display: inline-flex;
  border: 1px solid var(--color-border);
  border-radius: 6px;
  overflow: hidden;
}

.shell__rolebtn {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-surface);
  border: none;
  color: var(--color-muted);
  font-family: var(--font-sans);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  cursor: pointer;
}

.shell__rolebtn.is-active {
  background: var(--color-bg);
  color: var(--color-text);
}

/* Suspension banner — bordered amber strip (no filled background, matching the
   bordered-pill idiom). Amber via the locked --color-amber warning binding. */
.shell__banner {
  padding: var(--space-sm) var(--space-lg);
  background: var(--color-surface);
  border-bottom: 1px solid var(--color-border);
  border-left: 4px solid var(--color-amber);
}

.shell__banner-title {
  margin: 0;
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  line-height: var(--line-body);
  color: var(--color-amber);
}

.shell__banner-body {
  margin: var(--space-xs) 0 0;
  font-size: var(--font-size-body);
  line-height: var(--line-body);
  color: var(--color-muted);
}

.shell__main {
  padding: var(--space-lg);
}

.shell__pagehead {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--space-md);
  margin-bottom: var(--space-lg);
}

.shell__h1 {
  margin: 0;
  font-size: var(--font-size-h1);
  font-weight: var(--weight-semibold);
  line-height: var(--line-h1);
}

.shell__subtitle {
  margin: var(--space-xs) 0 0;
  color: var(--color-muted);
  font-size: var(--font-size-body);
}

.shell__content {
  display: flex;
  flex-direction: column;
  gap: var(--space-xl);
}
</style>
