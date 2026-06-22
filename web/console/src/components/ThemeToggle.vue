<script setup lang="ts">
// ThemeToggle primitive (D-14).
//
// Icon-only control — MUST declare a state-dependent accessible name:
//   dark active  -> "Switch to light theme"
//   light active -> "Switch to dark theme"
// Persists the preference via the theme store (localStorage allowed — NOT the PAT).

import { computed } from 'vue'
import { Moon, Sun } from '@lucide/vue'
import { useThemeStore } from '@/stores/theme'

const theme = useThemeStore()

const isDark = computed(() => theme.theme === 'dark')
const ariaLabel = computed(() =>
  isDark.value ? 'Switch to light theme' : 'Switch to dark theme',
)
</script>

<template>
  <button
    type="button"
    class="theme-toggle"
    :aria-label="ariaLabel"
    :title="ariaLabel"
    @click="theme.toggle()"
  >
    <Sun v-if="isDark" :size="18" aria-hidden="true" />
    <Moon v-else :size="18" aria-hidden="true" />
  </button>
</template>

<style scoped>
.theme-toggle {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: var(--hit-target);
  min-height: var(--hit-target);
  padding: 0;
  background: transparent;
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  cursor: pointer;
}

.theme-toggle:hover {
  background: var(--color-surface);
}
</style>
