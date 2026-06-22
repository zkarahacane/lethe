<script setup lang="ts">
// Modal primitive — locked contract (14-UI-SPEC.md:163).
//
// role="dialog" + aria-modal + aria-labelledby; ESC and overlay-click request a
// close that the parent honors via the `close` event — UNLESS `blockClose` is
// true (the shown-once-token case where the modal must not be dismissable until
// the secret is copied, D-09). Focus moves into the dialog on open (mirrors the
// SignInForm focus discipline). Surface/border/radius come from tokens only.

import { nextTick, ref, watch } from 'vue'

const props = withDefaults(
  defineProps<{
    /** Whether the dialog is mounted/visible. */
    open: boolean
    /** id of the element labelling the dialog (wired to aria-labelledby). */
    labelledby: string
    /** When true, ESC and overlay-click do NOT emit `close` (e.g. copy-to-continue). */
    blockClose?: boolean
  }>(),
  {
    blockClose: false,
  },
)

const emit = defineEmits<{
  (e: 'close'): void
}>()

const dialogRef = ref<HTMLElement | null>(null)

// Emit `close` only when dismissal is allowed. ESC and overlay-click both route
// here so the block-close rule is enforced in exactly one place.
function requestClose(): void {
  if (props.blockClose) {
    return
  }
  emit('close')
}

function onOverlayClick(): void {
  requestClose()
}

function onKeydown(event: KeyboardEvent): void {
  if (event.key === 'Escape') {
    requestClose()
  }
}

// Move focus into the dialog when it opens so keyboard users land inside it.
watch(
  () => props.open,
  async (isOpen) => {
    if (isOpen) {
      await nextTick()
      dialogRef.value?.focus()
    }
  },
  { immediate: true },
)
</script>

<template>
  <Teleport to="body">
    <div
      v-if="open"
      class="modal__overlay"
      @click.self="onOverlayClick"
      @keydown="onKeydown"
    >
      <div
        ref="dialogRef"
        class="modal__dialog"
        role="dialog"
        aria-modal="true"
        :aria-labelledby="labelledby"
        tabindex="-1"
      >
        <slot />
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.modal__overlay {
  position: fixed;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: var(--space-lg);
  /* Scrim derives from the bg token so it tracks the theme. */
  background: color-mix(in srgb, var(--color-bg) 70%, transparent);
}

.modal__dialog {
  width: 100%;
  max-width: 480px;
  padding: var(--space-xl);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 12px;
  color: var(--color-text);
}

.modal__dialog:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 2px;
}
</style>
