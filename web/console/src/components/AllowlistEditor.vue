<script setup lang="ts">
// AllowlistEditor primitive (FLAG-3, approved 17-UI-SPEC).
//
// An editable chip input composed from locked tokens — adds no new color/token:
//   - a mono <input> (the locked .rf__input recipe: --color-bg inset,
//     --color-border, blue focus ring, mono font, 44px min-height)
//   - each entry renders as a NEUTRAL PillBadge (mono); the remove affordance is a
//     MUTED `×` (--color-muted) — red stays reserved strictly for errors
//   - v-model is string[]; Enter trims and appends a non-empty, non-duplicate entry
//   - empty state: muted "No allowlist entries."
//   - when `disabled` (member / read-only) the input + remove are non-interactive.

import { computed, ref } from 'vue'
import PillBadge from '@/components/PillBadge.vue'

const props = withDefaults(
  defineProps<{
    modelValue: string[]
    disabled?: boolean
  }>(),
  {
    disabled: false,
  },
)

const emit = defineEmits<{
  (e: 'update:modelValue', value: string[]): void
}>()

const draft = ref('')

const entries = computed(() => props.modelValue)

function addEntry(): void {
  if (props.disabled) {
    return
  }
  const value = draft.value.trim()
  if (value === '' || props.modelValue.includes(value)) {
    draft.value = ''
    return
  }
  emit('update:modelValue', [...props.modelValue, value])
  draft.value = ''
}

function removeEntry(value: string): void {
  if (props.disabled) {
    return
  }
  emit(
    'update:modelValue',
    props.modelValue.filter((e) => e !== value),
  )
}
</script>

<template>
  <div class="allowlist" data-test="allowlist-editor">
    <div v-if="entries.length > 0" class="allowlist__chips">
      <span v-for="entry in entries" :key="entry" class="allowlist__chip">
        <PillBadge tone="neutral">
          <span class="allowlist__entry mono">{{ entry }}</span>
          <button
            v-if="!disabled"
            type="button"
            class="allowlist__remove"
            :aria-label="`Remove ${entry}`"
            data-test="allowlist-remove"
            @click="removeEntry(entry)"
          >
            ×
          </button>
        </PillBadge>
      </span>
    </div>
    <p v-else class="allowlist__empty">No allowlist entries.</p>

    <input
      v-if="!disabled"
      v-model="draft"
      class="allowlist__input mono"
      type="text"
      autocomplete="off"
      spellcheck="false"
      placeholder="Add an entry and press Enter"
      data-test="allowlist-input"
      @keydown.enter.prevent="addEntry"
    />
  </div>
</template>

<style scoped>
.allowlist {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.mono {
  font-family: var(--font-mono);
}

.allowlist__chips {
  display: flex;
  flex-wrap: wrap;
  gap: var(--space-sm);
}

.allowlist__chip {
  display: inline-flex;
}

.allowlist__entry {
  font-size: var(--font-size-label);
}

/* Muted remove affordance — red is reserved for errors, never a chip ×. */
.allowlist__remove {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  margin-left: var(--space-xs);
  padding: 0;
  min-width: 16px;
  min-height: 16px;
  background: transparent;
  border: none;
  color: var(--color-muted);
  font-family: var(--font-mono);
  font-size: var(--font-size-body);
  line-height: 1;
  cursor: pointer;
}

.allowlist__remove:hover {
  color: var(--color-text);
}

.allowlist__empty {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.allowlist__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
}

.allowlist__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}
</style>
