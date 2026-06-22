<script setup lang="ts">
// ToggleSwitch primitive (FLAG-1, approved 17-UI-SPEC).
//
// A locked-token on/off switch composed ENTIRELY from existing Phase-14 tokens —
// it adds no new color/spacing/type token and no new color binding:
//   - track: --color-border when OFF / --color-green when ON (the locked
//     green = "active/positive" binding the PillBadge--positive chip already uses)
//   - knob:  --color-surface
//   - focus: a --color-blue focus ring (the reserved focus accent)
//   - a 44px (--hit-target) minimum hit target
//
// Accessibility (matches the ThemeToggle / Modal a11y bar): a native <button
// type="button" role="switch"> with aria-checked reflecting modelValue. The
// on/off STATE is conveyed by aria-checked + the green-on / neutral-off treatment
// — no separate "Enabled"/"Disabled" word (per UI-SPEC). A `label` prop, when
// given, is surfaced as the accessible name so a pattern toggle announces e.g.
// "fqdn". `disabled` blocks the toggle (member / read-only context).

import { computed } from 'vue'

const props = withDefaults(
  defineProps<{
    modelValue: boolean
    disabled?: boolean
    /** Accessible name for the control (e.g. the pattern category "fqdn"). */
    label?: string
  }>(),
  {
    disabled: false,
    label: '',
  },
)

const emit = defineEmits<{
  (e: 'update:modelValue', value: boolean): void
}>()

const ariaLabel = computed(() => (props.label === '' ? undefined : props.label))

function toggle(): void {
  if (props.disabled) {
    return
  }
  emit('update:modelValue', !props.modelValue)
}
</script>

<template>
  <button
    type="button"
    role="switch"
    class="toggle"
    :class="{ 'toggle--on': modelValue }"
    :aria-checked="modelValue ? 'true' : 'false'"
    :aria-label="ariaLabel"
    :disabled="disabled || undefined"
    @click="toggle"
  >
    <span class="toggle__knob" aria-hidden="true" />
  </button>
</template>

<style scoped>
/* Track. Off = neutral border token; on = the locked green positive binding. */
.toggle {
  position: relative;
  display: inline-flex;
  align-items: center;
  /* 44px hit target via min-height; the visible track is centered within it. */
  min-width: var(--hit-target);
  min-height: var(--hit-target);
  width: var(--hit-target);
  padding: 0;
  background: transparent;
  border: none;
  cursor: pointer;
}

/* The visible track is a pill drawn inside the 44px hit area. */
.toggle::before {
  content: '';
  position: absolute;
  left: var(--space-xs);
  right: var(--space-xs);
  height: 24px;
  border-radius: 999px;
  background: var(--color-border);
  transition: background-color 0.12s ease;
}

.toggle--on::before {
  background: var(--color-green);
}

.toggle__knob {
  position: absolute;
  left: var(--space-sm);
  width: 18px;
  height: 18px;
  border-radius: 50%;
  background: var(--color-surface);
  transition: transform 0.12s ease;
}

.toggle--on .toggle__knob {
  transform: translateX(16px);
}

.toggle:focus-visible {
  outline: 2px solid var(--color-blue);
  outline-offset: 2px;
  border-radius: 999px;
}

.toggle:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
</style>
