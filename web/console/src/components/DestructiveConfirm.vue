<script setup lang="ts">
// DestructiveConfirm primitive — locked contract (14-UI-SPEC.md:145, D-13, UI-12).
//
// Red icon, the LOCKED copy "This can't be undone." verbatim, a blast-radius
// description, and — for high-stakes deletes (tenant, repo with active grants) —
// a type-to-confirm input. The destructive confirm button is variant="destructive"
// and stays DISABLED until the typed value EXACTLY matches resourceName. `confirm`
// fires only when enabled; `cancel` always fires. Composes Modal.vue. Tokens only.

import { computed, ref, watch } from 'vue'
import { AlertTriangle } from '@lucide/vue'
import AppButton from '@/components/Button.vue'
import Modal from '@/components/Modal.vue'

const props = withDefaults(
  defineProps<{
    open: boolean
    /** The exact resource identifier the operator must type to confirm. */
    resourceName: string
    /** Human description of what the delete affects (e.g. "revokes 3 grants"). */
    blastRadius: string
    /** When true, the operator must type resourceName to enable the confirm button. */
    requireTypeToConfirm?: boolean
    /** Label for the destructive action (e.g. "Delete repository"). */
    confirmLabel?: string
  }>(),
  {
    requireTypeToConfirm: false,
    confirmLabel: 'Delete',
  },
)

const emit = defineEmits<{
  (e: 'confirm'): void
  (e: 'cancel'): void
}>()

const typed = ref('')

// Reset the typed value whenever the dialog re-opens so a prior attempt never
// leaks into the next confirmation.
watch(
  () => props.open,
  (isOpen) => {
    if (isOpen) {
      typed.value = ''
    }
  },
)

const confirmEnabled = computed(
  () => !props.requireTypeToConfirm || typed.value.trim() === props.resourceName,
)

function onConfirm(): void {
  // Defense in depth: the button is also :disabled, but never emit while gated.
  if (!confirmEnabled.value) {
    return
  }
  emit('confirm')
}

function onCancel(): void {
  emit('cancel')
}
</script>

<template>
  <Modal :open="open" labelledby="destructive-title" @close="onCancel">
    <div class="dc">
      <AlertTriangle class="dc__icon" :size="28" aria-hidden="true" />
      <h2 id="destructive-title" class="dc__title">Confirm deletion</h2>

      <p class="dc__undone">This can't be undone.</p>
      <p class="dc__blast">{{ blastRadius }}</p>

      <template v-if="requireTypeToConfirm">
        <label class="dc__label" for="destructive-confirm-input">
          Type <span class="dc__name">{{ resourceName }}</span> to confirm
        </label>
        <input
          id="destructive-confirm-input"
          v-model="typed"
          class="dc__input"
          type="text"
          autocomplete="off"
          spellcheck="false"
          data-test="confirm-input"
        />
      </template>

      <div class="dc__actions">
        <AppButton variant="secondary" data-test="cancel" @click="onCancel">Cancel</AppButton>
        <AppButton
          variant="destructive"
          :disabled="!confirmEnabled"
          data-test="confirm"
          @click="onConfirm"
        >
          {{ confirmLabel }}
        </AppButton>
      </div>
    </div>
  </Modal>
</template>

<style scoped>
.dc {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.dc__icon {
  color: var(--color-red);
}

.dc__title {
  margin: var(--space-xs) 0 0;
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  line-height: var(--line-display);
  color: var(--color-text);
}

.dc__undone {
  margin: 0;
  color: var(--color-red);
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
}

.dc__blast {
  margin: 0 0 var(--space-sm);
  color: var(--color-muted);
  font-size: var(--font-size-body);
  line-height: var(--line-body);
}

.dc__label {
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.dc__name {
  font-family: var(--font-mono);
  color: var(--color-text);
}

.dc__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-mono);
  font-size: var(--font-size-body);
}

.dc__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.dc__actions {
  display: flex;
  justify-content: flex-end;
  gap: var(--space-md);
  margin-top: var(--space-md);
}
</style>
