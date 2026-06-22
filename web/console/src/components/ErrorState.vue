<script setup lang="ts">
// Shared full-page ErrorState component (UI-13, D-04/D-05).
//
// Switched on the HTTP `status` prop — NOT a new error class (D-05). It renders
// the three full-page conditions a consuming view surfaces when it catches an
// ApiResponseError:
//   - 403  forbidden full-page + a "Back to My Account" link (the server's
//          requireAdmin gate stays authoritative — this is presentation only).
//   - 404  the LOCKED cross-tenant-safe copy ("does not exist in your
//          Organization") so the 404 state is never an existence oracle that
//          distinguishes "not found" from "exists in another tenant" (T-18-03-IE).
//   - 502  the SANITIZED "upstream unavailable" copy + a Retry button (D-05).
//          The Retry control appears only when an onRetry handler is supplied.
//
// 401 is handled by the client interceptor (redirect, unchanged) and 409/400
// stay inline-on-form — none of those render through this component.
//
// Structurally mirrors EmptyState.vue (centered icon + title/body + CTA region);
// styling is design-token-only (no raw hex/rgb).

import { computed } from 'vue'
import { ServerCrash, ShieldOff, SearchX } from '@lucide/vue'
import type { Component } from 'vue'

const props = defineProps<{
  status: 403 | 404 | 502
  onRetry?: () => void
}>()

interface Copy {
  icon: Component
  title: string
  body: string
}

const COPY: Record<403 | 404 | 502, Copy> = {
  403: {
    icon: ShieldOff,
    title: 'Forbidden',
    body: 'You do not have permission to view this page.',
  },
  404: {
    icon: SearchX,
    title: 'Not found',
    body: 'This resource does not exist in your Organization.',
  },
  502: {
    icon: ServerCrash,
    title: 'Upstream unavailable',
    body: 'The upstream repository is unavailable. Try again shortly.',
  },
}

const copy = computed<Copy>(() => COPY[props.status])

// Retry is only meaningful for the (transient) 502 condition, and only when a
// handler was supplied — otherwise the control stays absent (inert).
const showRetry = computed(() => props.status === 502 && typeof props.onRetry === 'function')

function retry(): void {
  props.onRetry?.()
}
</script>

<template>
  <div class="state" role="alert">
    <component :is="copy.icon" class="state__icon" :size="40" aria-hidden="true" />
    <p class="state__title">{{ copy.title }}</p>
    <p class="state__body">{{ copy.body }}</p>

    <div class="state__cta">
      <RouterLink v-if="status === 403" class="state__link" to="/account">
        Back to My Account
      </RouterLink>
      <button
        v-if="showRetry"
        type="button"
        class="state__retry"
        data-test="error-retry"
        @click="retry"
      >
        Retry
      </button>
    </div>
  </div>
</template>

<style scoped>
.state {
  display: flex;
  flex-direction: column;
  align-items: center;
  text-align: center;
  padding: var(--space-2xl) var(--space-lg);
  color: var(--color-muted);
}

.state__icon {
  color: var(--color-muted);
  margin-bottom: var(--space-md);
}

.state__title {
  margin: 0;
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.state__body {
  margin: var(--space-xs) 0 var(--space-md);
  font-size: var(--font-size-body);
}

.state__cta:empty {
  display: none;
}

.state__link {
  color: var(--color-blue);
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
  text-decoration: none;
}

.state__link:hover {
  text-decoration: underline;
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
</style>
