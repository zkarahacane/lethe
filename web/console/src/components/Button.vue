<script setup lang="ts">
// Button primitive (D-14 semantic bindings).
//
// LOCKED role bindings: blue is ONLY the primary CTA; green = write/positive;
// red = destructive; secondary = surface + border; ghost = muted text, no fill.
// Min 44px hit target on every variant.

import { computed } from 'vue'

type Variant = 'primary' | 'positive' | 'destructive' | 'secondary' | 'ghost'

const props = withDefaults(
  defineProps<{
    variant?: Variant
    type?: 'button' | 'submit' | 'reset'
    disabled?: boolean
    loading?: boolean
  }>(),
  {
    variant: 'secondary',
    type: 'button',
    disabled: false,
    loading: false,
  },
)

const isDisabled = computed(() => props.disabled || props.loading)
</script>

<template>
  <button
    :type="type"
    :class="['btn', `btn--${variant}`]"
    :disabled="isDisabled"
    :aria-busy="loading || undefined"
  >
    <span v-if="loading" class="btn__spinner" aria-hidden="true" />
    <span class="btn__label"><slot /></span>
  </button>
</template>

<style scoped>
.btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: var(--space-xs);
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  border: 1px solid transparent;
  border-radius: 6px;
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
  line-height: 1;
  cursor: pointer;
  transition:
    background-color 0.12s ease,
    opacity 0.12s ease;
}

.btn:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

/* Primary CTA — the ONLY use of blue. */
.btn--primary {
  background: var(--color-blue);
  color: var(--color-on-accent);
  border-color: var(--color-blue);
}

/* Write / push / positive. */
.btn--positive {
  background: var(--color-green);
  color: var(--color-on-accent);
  border-color: var(--color-green);
}

/* Destructive. */
.btn--destructive {
  background: var(--color-red);
  color: var(--color-on-accent);
  border-color: var(--color-red);
}

/* Secondary — surface + subtle border. */
.btn--secondary {
  background: var(--color-surface);
  color: var(--color-text);
  border-color: var(--color-border);
}

/* Ghost — muted text, no fill. */
.btn--ghost {
  background: transparent;
  color: var(--color-muted);
  border-color: transparent;
}

.btn__spinner {
  width: 14px;
  height: 14px;
  border: 2px solid currentColor;
  border-top-color: transparent;
  border-radius: 50%;
  animation: btn-spin 0.6s linear infinite;
}

@keyframes btn-spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
