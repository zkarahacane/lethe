<script setup lang="ts">
// InviteCreateModal — shown-once copy-to-continue invite token (MGMT-05, D-13/D-14,
// T-16-22/T-16-23). Built from the TokenCreateModal pattern near-verbatim.
//
// SECURITY INVARIANT: the raw invite token returned by POST /api/v1/users/invite
// is held ONLY in this component's local `secret` ref. It is NEVER written to
// Pinia, to any browser web-storage surface, nor logged — mirroring the PAT-in-
// closure discipline of stores/auth.ts (no local/session storage, no cookie). The
// token is shown EXACTLY once; closing the modal without copying it is blocked
// (the Modal's `blockClose` stays true until a copy action fires). After close the
// host's users list refreshes and shows only metadata (UserDTO has no token).
//
// NO EMAIL (D-13): there is no SMTP/email — the admin copies the token out-of-band
// and hands it to the recipient. No copy below promises an email is sent.

import { computed, ref, watch } from 'vue'
import { ApiResponseError, NetworkError, post } from '@/api/client'
import type { CreateInviteResponse, InviteRequest, Role } from '@/api/types'
import AppButton from '@/components/Button.vue'
import Modal from '@/components/Modal.vue'

const props = defineProps<{
  /** Whether the modal is mounted/visible. */
  open: boolean
}>()

const emit = defineEmits<{
  // Allowed to close (host hides the modal).
  (e: 'close'): void
  // A pending member was invited — the host re-fetches its list (carries NO token).
  (e: 'created'): void
}>()

// --- invite-form state ---
const email = ref('')
const role = ref<Role>('member')
const submitting = ref(false)
const errorMessage = ref('')

// --- shown-once token state (local ONLY, never persisted) ---
const secret = ref<string | null>(null)
const copied = ref(false)

// The Modal must stay non-dismissable while the token is shown and not yet copied
// (D-14). Before the token exists the invite form is dismissable.
const blockClose = computed(() => secret.value !== null && !copied.value)
const secretShown = computed(() => secret.value !== null)

// Reset all state whenever the modal re-opens so a prior token/attempt never
// leaks into the next invite.
watch(
  () => props.open,
  (isOpen) => {
    if (isOpen) {
      email.value = ''
      role.value = 'member'
      submitting.value = false
      errorMessage.value = ''
      secret.value = null
      copied.value = false
    }
  },
)

async function onSubmit(): Promise<void> {
  errorMessage.value = ''
  if (email.value.trim() === '') {
    errorMessage.value = 'An email is required.'
    return
  }
  submitting.value = true
  try {
    const body = {
      email: email.value.trim(),
      role: role.value,
    } satisfies InviteRequest
    const resp = await post<CreateInviteResponse>('/api/v1/users/invite', body)
    // Hold the raw invite token in component-local state ONLY (T-16-22). Switch
    // the modal into the shown-once state; close is now blocked until copy.
    secret.value = resp.invite_token
    copied.value = false
  } catch (err) {
    if (err instanceof ApiResponseError) {
      errorMessage.value = err.message
    } else if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    submitting.value = false
  }
}

async function onCopy(): Promise<void> {
  const value = secret.value
  if (value === null) {
    return
  }
  try {
    await navigator.clipboard.writeText(value)
  } catch {
    // Fallback for environments without the async clipboard API: select the
    // shown token so the operator can copy it manually. We still flip `copied`
    // so the operator is not permanently locked in the modal.
    const el = document.getElementById('invite-secret-value')
    if (el) {
      const range = document.createRange()
      range.selectNodeContents(el)
      const sel = window.getSelection()
      sel?.removeAllRanges()
      sel?.addRange(range)
    }
  }
  // Copy fired (or was offered as a manual fallback) — unlock close.
  copied.value = true
}

// Done: only meaningful once copied. Emits `created` so the host refreshes and
// `close` so the host hides the modal. Defense in depth: the button is also
// :disabled, but we never emit while still gated.
function onDone(): void {
  if (!copied.value) {
    return
  }
  emit('created')
  emit('close')
}

// ESC / overlay close (routed through Modal's `close` event, which Modal only
// emits when blockClose is false). When dismissing the invite form (no token
// yet) we just close; if a token were shown, Modal would not emit close.
function onModalClose(): void {
  emit('close')
}
</script>

<template>
  <Modal :open="open" labelledby="invite-create-title" :block-close="blockClose" @close="onModalClose">
    <!-- Step 1: the invite form. -->
    <form
      v-if="!secretShown"
      class="ic"
      novalidate
      data-test="invite-create-form"
      @submit.prevent="onSubmit"
    >
      <h2 id="invite-create-title" class="ic__title">Invite member</h2>
      <p class="ic__lead">
        This creates a pending member and a one-time invite token. There is no email —
        copy the token and send it to them yourself.
      </p>

      <label class="ic__label" for="invite-email">Email</label>
      <input
        id="invite-email"
        v-model="email"
        class="ic__input mono"
        type="email"
        autocomplete="off"
        spellcheck="false"
        placeholder="name@company.com"
        data-test="invite-email"
      />

      <label class="ic__label" for="invite-role">Role</label>
      <select id="invite-role" v-model="role" class="ic__input" data-test="invite-role">
        <option value="member">Member</option>
        <option value="admin">Admin</option>
      </select>

      <p v-if="errorMessage" class="ic__error" role="alert">{{ errorMessage }}</p>

      <div class="ic__actions">
        <AppButton variant="secondary" data-test="invite-cancel" @click="onModalClose">
          Cancel
        </AppButton>
        <AppButton type="submit" variant="primary" :loading="submitting" :disabled="submitting">
          Send invite
        </AppButton>
      </div>
    </form>

    <!-- Step 2: the shown-once invite token (copy-to-continue). -->
    <div v-else class="ic" data-test="invite-secret-panel">
      <h2 id="invite-create-title" class="ic__title">Copy invite token</h2>
      <p class="ic__lead">
        This is the only time the invite token is shown. Copy it now and send it to
        the recipient — closing is blocked until you do, and it can't be retrieved
        again.
      </p>

      <code id="invite-secret-value" class="ic__secret mono" data-test="invite-secret">{{ secret }}</code>

      <p v-if="copied" class="ic__copied" role="status" data-test="invite-copied">
        Copied. Send it to the recipient, then close this dialog.
      </p>

      <div class="ic__actions">
        <AppButton variant="secondary" data-test="invite-copy" @click="onCopy">
          {{ copied ? 'Copy again' : 'Copy' }}
        </AppButton>
        <AppButton
          variant="primary"
          :disabled="!copied"
          data-test="invite-done"
          @click="onDone"
        >
          Done
        </AppButton>
      </div>
    </div>
  </Modal>
</template>

<style scoped>
.ic {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.mono {
  font-family: var(--font-mono);
}

.ic__title {
  margin: 0;
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  line-height: var(--line-display);
  color: var(--color-text);
}

.ic__lead {
  margin: 0 0 var(--space-sm);
  color: var(--color-muted);
  font-size: var(--font-size-body);
  line-height: var(--line-body);
}

.ic__label {
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.ic__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
}

.ic__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.ic__secret {
  display: block;
  padding: var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
  word-break: break-all;
  user-select: all;
}

.ic__error {
  margin: 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.ic__copied {
  margin: 0;
  color: var(--color-green);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.ic__actions {
  display: flex;
  justify-content: flex-end;
  gap: var(--space-md);
  margin-top: var(--space-md);
}
</style>
