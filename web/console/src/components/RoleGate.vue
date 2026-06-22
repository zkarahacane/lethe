<script setup lang="ts">
// RoleGate primitive (D-16, UI-14).
//
// Wraps admin-only mutation controls. For a member it either HIDES the slot
// (mode="hide", default) or renders it DISABLED-WITH-TOOLTIP (mode="disable").
// Visibility is driven by useRole().isAdmin.
//
// DEFENSE-IN-DEPTH (T-14-09): this is a UI affordance only. The server
// (requireAdmin) is the authorization source of truth — a member who bypasses
// the UI still hits a server-enforced 403/404.

import { computed } from 'vue'
import { useRole } from '@/composables/useRole'

const props = withDefaults(
  defineProps<{
    mode?: 'hide' | 'disable'
    tooltip?: string
  }>(),
  {
    mode: 'hide',
    tooltip: 'Requires an administrator role.',
  },
)

const { isAdmin } = useRole()

const shouldRender = computed(() => isAdmin.value || props.mode === 'disable')
const isDisabled = computed(() => !isAdmin.value && props.mode === 'disable')
</script>

<template>
  <span
    v-if="shouldRender"
    :class="['role-gate', { 'role-gate--disabled': isDisabled }]"
    :title="isDisabled ? tooltip : undefined"
    :aria-disabled="isDisabled || undefined"
  >
    <slot :disabled="isDisabled" />
  </span>
</template>

<style scoped>
.role-gate {
  display: inline-flex;
}

.role-gate--disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

/* Block any interaction reaching disabled admin controls for a member. */
.role-gate--disabled :deep(*) {
  pointer-events: none;
}
</style>
