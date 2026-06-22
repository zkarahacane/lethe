<script setup lang="ts" generic="T">
// Table primitive — locked contract (14-UI-SPEC.md:163).
//
// Slot-driven, generic over the row type. The header row is built from the
// `columns` prop; each row is rendered via the `#row` slot. When `items` is
// empty the table delegates to EmptyState (an empty <tbody> is never rendered) —
// either through the optional `#empty` slot or the pass-through title/body props.
// Colors/spacing come from tokens only.

import EmptyState from '@/components/EmptyState.vue'

interface Column {
  key: string
  label: string
}

withDefaults(
  defineProps<{
    columns: Column[]
    items: T[]
    /** EmptyState title when items is empty (overridable via the #empty slot). */
    emptyTitle?: string
    /** EmptyState body when items is empty. */
    emptyBody?: string
  }>(),
  {
    emptyTitle: 'Nothing here yet',
    emptyBody: 'When data exists it will appear here.',
  },
)
</script>

<template>
  <div class="table">
    <template v-if="items.length === 0">
      <slot name="empty">
        <EmptyState :title="emptyTitle" :body="emptyBody" />
      </slot>
    </template>

    <table v-else class="table__el">
      <thead>
        <tr>
          <th v-for="col in columns" :key="col.key" class="table__th" scope="col">
            {{ col.label }}
          </th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="(item, index) in items" :key="index" class="table__tr">
          <slot name="row" :item="item" :index="index" />
        </tr>
      </tbody>
    </table>
  </div>
</template>

<style scoped>
.table {
  width: 100%;
}

.table__el {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--font-size-body);
  color: var(--color-text);
}

.table__th {
  padding: var(--space-sm) var(--space-md);
  text-align: left;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  text-transform: uppercase;
  letter-spacing: 0.04em;
  border-bottom: 1px solid var(--color-border);
}

.table__tr {
  /* Interactive rows keep the 44px hit target via min row height. */
  min-height: var(--hit-target);
  border-bottom: 1px solid var(--color-border);
}

.table__tr:last-child {
  border-bottom: none;
}
</style>
