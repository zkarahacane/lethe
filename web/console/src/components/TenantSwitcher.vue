<script setup lang="ts">
// TenantSwitcher — the in-app organization switcher in the console header (UI-16).
//
// A Kubernetes-namespace-style chooser: the trigger shows the active organization;
// the anchored panel lists every membership from /me (auth.tenants) with the active
// one marked, and selecting a different one calls auth.switchTenant(id) — the store
// POSTs the CSRF-protected switch and triggers a full reload so every view re-fetches
// under the new tenant scope (Plan 23-01). A single-tenant user gets a NON-interactive
// static label instead of a chooser (nothing to switch to).
//
// SECURITY (T-23-04/05/06): the frontend is NOT the authz boundary. This component
// only offers the server-returned memberships (auth.tenants); the switch goes through
// the shared api client post() (X-CSRF-Token attached for free — no bespoke fetch),
// and the server membership-checks the target (404 no-oracle for non-members). Only
// non-secret tenant name/slug is rendered — never a token/secret.
//
// The dropdown mechanics (open ref, toggle/close, outside-click + Escape close,
// onMounted/onBeforeUnmount listener teardown, anchored __panel) mirror CloneButton.vue.

import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useAuthStore } from '@/stores/auth'
import AppButton from '@/components/Button.vue'

const auth = useAuthStore()

// The caller's memberships and the currently-active one, derived from /me (23-01).
const tenants = computed(() => auth.tenants)
const active = computed(() => auth.activeTenant)
// Multi-tenant => an interactive chooser; otherwise a static label (no switch target).
const isMulti = computed(() => tenants.value.length > 1)
// The label shown on the trigger / static span: the active tenant's name, slug fallback.
const activeLabel = computed(() => {
  const a = active.value ?? tenants.value[0] ?? null
  return a ? a.name || a.slug : ''
})

const open = ref(false)
const root = ref<HTMLElement | null>(null)

function toggle(): void {
  open.value = !open.value
}

function close(): void {
  open.value = false
}

// Select a tenant: the already-active one is a no-op (just close); any other one
// triggers the store switch (POST -> swap MeDTO -> reload). try/finally so the panel
// always closes; errors propagate (the client's 401 interceptor handles the bounce).
async function onSelect(id: string): Promise<void> {
  if (id === active.value?.id) {
    close()
    return
  }
  try {
    await auth.switchTenant(id)
  } finally {
    close()
  }
}

// Close on an outside click or Escape while the panel is open (CloneButton parity).
// The trigger click bubbles here AFTER toggle() runs, but its target is inside `root`,
// so it never self-closes the panel it just opened.
function onDocClick(e: MouseEvent): void {
  if (!open.value) {
    return
  }
  if (root.value && !root.value.contains(e.target as Node)) {
    close()
  }
}

function onKeydown(e: KeyboardEvent): void {
  if (e.key === 'Escape' && open.value) {
    close()
  }
}

onMounted(() => {
  document.addEventListener('click', onDocClick)
  document.addEventListener('keydown', onKeydown)
})

onBeforeUnmount(() => {
  document.removeEventListener('click', onDocClick)
  document.removeEventListener('keydown', onKeydown)
})
</script>

<template>
  <div ref="root" class="tenant-switcher">
    <!-- Multi-tenant: an interactive trigger + anchored chooser. -->
    <template v-if="isMulti">
      <AppButton
        variant="secondary"
        data-test="tenant-switcher-toggle"
        :aria-expanded="open"
        aria-haspopup="menu"
        @click="toggle"
      >
        <span class="tenant-switcher__active">{{ activeLabel }}</span>
        <span class="tenant-switcher__caret" aria-hidden="true">▾</span>
      </AppButton>

      <div
        v-if="open"
        class="tenant-switcher__panel"
        role="menu"
        aria-label="Switch organization"
      >
        <button
          v-for="m in tenants"
          :key="m.id"
          type="button"
          role="menuitemradio"
          :aria-checked="m.id === active?.id"
          :class="['tenant-switcher__item', { 'is-active': m.id === active?.id }]"
          :data-test="'tenant-switcher-item-' + m.slug"
          @click="onSelect(m.id)"
        >
          <span class="tenant-switcher__name">{{ m.name || m.slug }}</span>
          <span class="tenant-switcher__slug mono">{{ m.slug }}</span>
          <span
            v-if="m.id === active?.id"
            class="tenant-switcher__check"
            aria-hidden="true"
            >✓</span
          >
        </button>
      </div>
    </template>

    <!-- Single-tenant (or zero): a NON-interactive static label — no chooser. -->
    <span
      v-else-if="tenants.length === 1"
      class="tenant-switcher__label"
      data-test="tenant-switcher-label"
    >
      {{ activeLabel }}
    </span>
  </div>
</template>

<style scoped>
.tenant-switcher {
  position: relative;
  display: inline-flex;
  align-items: center;
}

.mono {
  font-family: var(--font-mono);
}

.tenant-switcher__active {
  font-weight: var(--weight-semibold);
}

.tenant-switcher__caret {
  margin-left: var(--space-xs);
  color: var(--color-muted);
}

/* Anchored chooser panel — top-right under the trigger (CloneButton idiom). */
.tenant-switcher__panel {
  position: absolute;
  top: calc(100% + var(--space-sm));
  right: 0;
  z-index: 20;
  min-width: 220px;
  padding: var(--space-xs);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.18);
  text-align: left;
}

.tenant-switcher__item {
  display: flex;
  align-items: baseline;
  gap: var(--space-sm);
  width: 100%;
  min-height: var(--hit-target);
  padding: var(--space-sm) var(--space-md);
  background: transparent;
  border: none;
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
  text-align: left;
  cursor: pointer;
}

.tenant-switcher__item:hover {
  background: var(--color-bg);
}

/* Active membership: the reserved blue accent (matching the nav active-link idiom).
   Blue stays exclusive to the active marker. */
.tenant-switcher__item.is-active {
  color: var(--color-blue);
}

.tenant-switcher__name {
  flex: 0 1 auto;
  font-weight: var(--weight-semibold);
}

.tenant-switcher__slug {
  flex: 1 1 auto;
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.tenant-switcher__item.is-active .tenant-switcher__slug {
  color: var(--color-blue);
}

.tenant-switcher__check {
  flex: 0 0 auto;
  color: var(--color-blue);
}

/* Single-tenant static label — sized like the other header controls, muted slug. */
.tenant-switcher__label {
  display: inline-flex;
  align-items: center;
  min-height: var(--hit-target);
  padding: 0 var(--space-sm);
  color: var(--color-muted);
  font-family: var(--font-mono);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}
</style>
