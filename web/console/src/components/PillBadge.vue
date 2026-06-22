<script setup lang="ts">
// PillBadge primitive (D-14).
//
// Neutral surface by default. Semantic color ONLY when the value maps to a
// semantic role (ok -> green, denied/error -> red, expiring -> amber). Role pills
// (admin/member) are NEUTRAL — never blue.
//
// The `mgmt` tone is the sanctioned freeze amendment (16-UI-SPEC.md Decision 1):
// a violet outline pill for the mgmt plane chip ONLY, bound to --color-plane-mgmt.
// The git plane chip stays neutral.

// `solid` is a NON-semantic emphasis tone (BL-01): a filled neutral surface with
// full-strength text, used to distinguish the admin role pill from the muted
// member pill WITHOUT reaching for blue (blue stays reserved for CTA/links) or a
// semantic color (green/amber/red carry meaning). It is the heavier sibling of
// `neutral`, not a new color binding.
withDefaults(
  defineProps<{
    tone?: 'neutral' | 'solid' | 'positive' | 'warning' | 'negative' | 'mgmt'
  }>(),
  { tone: 'neutral' },
)
</script>

<template>
  <span :class="['pill', `pill--${tone}`]"><slot /></span>
</template>

<style scoped>
.pill {
  display: inline-flex;
  align-items: center;
  padding: var(--space-xs) var(--space-sm);
  border: 1px solid var(--color-border);
  border-radius: 999px;
  font-family: var(--font-sans);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  line-height: 1.4;
  white-space: nowrap;
}

/* Neutral — surface chrome, the default for role pills. */
.pill--neutral {
  background: var(--color-surface);
  color: var(--color-muted);
}

/* Solid — heavier neutral for emphasis (admin role). Same surface, full-strength
   text + border; carries NO semantic color and is never blue. */
.pill--solid {
  background: var(--color-surface);
  border-color: var(--color-text);
  color: var(--color-text);
}

/* Semantic tones derive strictly from the locked color bindings. */
.pill--positive {
  background: transparent;
  border-color: var(--color-green);
  color: var(--color-green);
}

.pill--warning {
  background: transparent;
  border-color: var(--color-amber);
  color: var(--color-amber);
}

.pill--negative {
  background: transparent;
  border-color: var(--color-red);
  color: var(--color-red);
}

/* mgmt plane — violet outline pill (sanctioned freeze amendment, Decision 1).
   Same outline idiom as the verdict tones; never a filled background. */
.pill--mgmt {
  background: transparent;
  border-color: var(--color-plane-mgmt);
  color: var(--color-plane-mgmt);
}
</style>
