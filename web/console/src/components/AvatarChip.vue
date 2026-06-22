<script setup lang="ts">
// AvatarChip primitive (BL-01) — a 2-letter monogram chip for a person.
//
// Derives initials from an email or display name and renders them inside a small,
// themed, circular surface chip. Used in member lists and the grants-matrix
// headers so a person is identifiable at a glance. Tokens-only styling; the chip
// is decorative (aria-hidden) — the adjacent email/name is the accessible label.
//
// Initial derivation:
//   - "ada.lovelace@acme.example" -> "AL" (split the local-part on . _ - +)
//   - "Ada Lovelace"              -> "AL" (split a display name on whitespace)
//   - single-token inputs         -> first two letters ("root@x" -> "RO")
//   - empty / non-alpha inputs    -> "?"

import { computed } from 'vue'

const props = withDefaults(
  defineProps<{
    /** Email or display name to derive initials from. */
    label: string
    /** Visual size. `sm` for table rows, `md` for matrix headers. */
    size?: 'sm' | 'md'
  }>(),
  { size: 'sm' },
)

const initials = computed<string>(() => {
  const raw = props.label.trim()
  if (raw === '') {
    return '?'
  }
  // Use the local-part for emails so the domain doesn't pollute the monogram.
  const base = raw.includes('@') ? raw.slice(0, raw.indexOf('@')) : raw
  const tokens = base.split(/[\s._\-+]+/u).filter((t) => t.length > 0)
  let letters: string
  if (tokens.length >= 2) {
    letters = tokens[0][0] + tokens[1][0]
  } else if (tokens.length === 1) {
    letters = tokens[0].slice(0, 2)
  } else {
    letters = base.slice(0, 2)
  }
  const cleaned = letters.replace(/[^a-z0-9]/giu, '').toUpperCase()
  return cleaned === '' ? '?' : cleaned
})
</script>

<template>
  <span :class="['avatar', `avatar--${size}`]" aria-hidden="true">{{ initials }}</span>
</template>

<style scoped>
.avatar {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: 0 0 auto;
  border-radius: 999px;
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  color: var(--color-muted);
  font-family: var(--font-sans);
  font-weight: var(--weight-semibold);
  letter-spacing: 0.02em;
  text-transform: uppercase;
  line-height: 1;
  user-select: none;
}

.avatar--sm {
  width: 24px;
  height: 24px;
  font-size: var(--font-size-label);
}

.avatar--md {
  width: 32px;
  height: 32px;
  font-size: var(--font-size-body);
}
</style>
