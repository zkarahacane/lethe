<script setup lang="ts">
// EmptyState primitive (stub for later list screens, Phases 15-18).
// Centered icon + locked default copy + optional CTA slot.

import { Inbox } from '@lucide/vue'

withDefaults(
  defineProps<{
    title?: string
    body?: string
  }>(),
  {
    title: 'Nothing here yet',
    body: 'When data exists it will appear here.',
  },
)
</script>

<template>
  <div class="empty">
    <Inbox class="empty__icon" :size="40" aria-hidden="true" />
    <p class="empty__title">{{ title }}</p>
    <p class="empty__body">{{ body }}</p>
    <div class="empty__cta"><slot /></div>
  </div>
</template>

<style scoped>
.empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  text-align: center;
  padding: var(--space-2xl) var(--space-lg);
  color: var(--color-muted);
}

.empty__icon {
  color: var(--color-muted);
  margin-bottom: var(--space-md);
}

.empty__title {
  margin: 0;
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.empty__body {
  margin: var(--space-xs) 0 var(--space-md);
  font-size: var(--font-size-body);
}

.empty__cta:empty {
  display: none;
}
</style>
