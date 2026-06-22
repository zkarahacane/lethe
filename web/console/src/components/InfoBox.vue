<script setup lang="ts">
// InfoBox primitive — read-only / constraint explainer.
// Muted surface, NO semantic color (it is informational, never a status).

withDefaults(defineProps<{ title?: string }>(), { title: '' })
</script>

<template>
  <aside class="infobox">
    <p v-if="title" class="infobox__title">{{ title }}</p>
    <div class="infobox__body"><slot /></div>
  </aside>
</template>

<style scoped>
.infobox {
  padding: var(--space-md);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
  color: var(--color-muted);
}

.infobox__title {
  margin: 0 0 var(--space-xs);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.infobox__body {
  font-size: var(--font-size-body);
  line-height: var(--line-body);
}
</style>
