<script setup lang="ts">
// CloneButton — a GitLab/GitHub-style "Clone" dropdown for the repo detail header.
// The trigger reveals an anchored panel showing the gateway git-clone command with
// a Copy button (copy-to-clipboard + DOM-selection fallback, mirroring AccountView).
//
// SECURITY: this component never touches a PAT. The command is built upstream
// (useCloneUrl.buildCloneCommand) and already carries the literal <your-token>
// placeholder — the real PAT is never read, rendered, or logged here.

import { onBeforeUnmount, onMounted, ref } from 'vue'
import AppButton from '@/components/Button.vue'

const props = defineProps<{ command: string; idBase: string }>()

const open = ref(false)
const copied = ref(false)
const root = ref<HTMLElement | null>(null)

function toggle(): void {
  open.value = !open.value
  if (!open.value) {
    copied.value = false
  }
}

function close(): void {
  open.value = false
  copied.value = false
}

async function onCopy(): Promise<void> {
  try {
    await navigator.clipboard.writeText(props.command)
  } catch {
    // Fallback for environments without the async clipboard API: select the
    // rendered command so the operator can copy it manually.
    const el = document.getElementById(props.idBase)
    if (el) {
      const range = document.createRange()
      range.selectNodeContents(el)
      const sel = window.getSelection()
      sel?.removeAllRanges()
      sel?.addRange(range)
    }
  }
  copied.value = true
}

// Close on an outside click or Escape while the panel is open. The trigger click
// bubbles to this document handler AFTER toggle() has run, but the target is
// inside `root`, so it never self-closes the panel it just opened.
function onDocClick(e: MouseEvent): void {
  if (!open.value) {
    return
  }
  if (root.value && !root.value.contains(e.target as Node)) {
    close()
  }
}

function onKeydown(e: KeyboardEvent): void {
  if (e.key === 'Escape' && open.value) {
    close()
  }
}

onMounted(() => {
  document.addEventListener('click', onDocClick)
  document.addEventListener('keydown', onKeydown)
})

onBeforeUnmount(() => {
  document.removeEventListener('click', onDocClick)
  document.removeEventListener('keydown', onKeydown)
})
</script>

<template>
  <div ref="root" class="clone-btn">
    <AppButton
      variant="secondary"
      :data-test="idBase + '-toggle'"
      :aria-expanded="open"
      aria-haspopup="dialog"
      @click="toggle"
    >
      Clone ▾
    </AppButton>

    <div v-if="open" class="clone-btn__panel" role="dialog" aria-label="Clone repository">
      <p class="clone-btn__label">Clone with HTTPS</p>
      <div class="clone">
        <code :id="idBase" class="clone__cmd mono">{{ command }}</code>
        <button
          type="button"
          class="clone__copy"
          :data-test="idBase + '-copy'"
          @click="onCopy"
        >
          {{ copied ? 'Copied' : 'Copy' }}
        </button>
      </div>
      <p class="clone__hint">
        Replace <code class="mono">&lt;your-token&gt;</code> with one of your personal
        access tokens. The token never leaves your machine — this gateway URL is safe
        to share with your tooling.
      </p>
    </div>
  </div>
</template>

<style scoped>
.clone-btn {
  position: relative;
  display: inline-block;
}

/* Anchored dropdown panel — top-right under the trigger (GitLab/GitHub idiom). */
.clone-btn__panel {
  position: absolute;
  top: calc(100% + var(--space-sm));
  right: 0;
  z-index: 20;
  width: min(480px, 90vw);
  padding: var(--space-md);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.18);
  text-align: left;
}

.clone-btn__label {
  margin: 0 0 var(--space-sm);
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.mono {
  font-family: var(--font-mono);
}

/* Copyable clone-command box — patterned on AccountView's .clone*. */
.clone {
  display: flex;
  align-items: stretch;
  gap: var(--space-sm);
}

.clone__cmd {
  flex: 1 1 auto;
  display: block;
  padding: var(--space-sm) var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-label);
  word-break: break-all;
  user-select: all;
}

.clone__copy {
  flex: 0 0 auto;
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  cursor: pointer;
}

.clone__hint {
  margin: var(--space-md) 0 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  line-height: var(--line-body);
}
</style>
