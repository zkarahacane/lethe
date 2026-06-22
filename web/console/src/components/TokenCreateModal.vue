<script setup lang="ts">
// TokenCreateModal — shown-once copy-to-continue secret (UI-05, D-09, T-15-23).
//
// SECURITY INVARIANT: the raw PAT secret returned by POST /api/v1/tokens is held
// ONLY in this component's local `secret` ref. It is NEVER written to Pinia, to
// any browser web-storage surface, nor logged — mirroring the PAT-in-closure
// discipline of stores/auth.ts (no local/session storage, no cookie). The secret
// is shown EXACTLY once; closing the modal without copying it is blocked (the
// Modal's `blockClose` stays true until a copy action fires). After close the
// host's tokens list refreshes and shows only metadata (TokenDTO has no secret).

import { computed, ref, watch } from 'vue'
import { ApiResponseError, get, NetworkError, post } from '@/api/client'
import { useAuthStore } from '@/stores/auth'
import type { CreateTokenRequest, CreateTokenResponse, UserDTO } from '@/api/types'
import AppButton from '@/components/Button.vue'
import Modal from '@/components/Modal.vue'

const props = defineProps<{
  /** Whether the modal is mounted/visible. */
  open: boolean
  /** The user the token is created for (tokens are per-user). */
  userId: string
}>()

const emit = defineEmits<{
  // Allowed to close (host hides the modal).
  (e: 'close'): void
  // A token was created — the host re-fetches its list (carries NO secret).
  (e: 'created'): void
}>()

const auth = useAuthStore()
// Admin may mint a token for any user; a member is locked to self (BL-03). The
// real authority is the server; this is the UI affordance only.
const isAdmin = computed(() => auth.effectiveRole === 'admin')

// --- create-form state ---
const name = ref('')
const expiresAt = ref('') // optional RFC3339 / date string; '' means non-expiring
const submitting = ref(false)
const errorMessage = ref('')

// --- scopes (BL-03) ---
// clone/push checkboxes; push implies clone (checking push auto-checks + locks
// clone). Wire mapping: clone -> 'read', push -> 'write'. The create payload
// already supports a scopes array, so we send exactly the selected set.
const cloneScope = ref(true)
const pushScope = ref(false)
// push⇒clone: when push is on, clone is forced on and locked.
const cloneLocked = computed(() => pushScope.value)
watch(pushScope, (on) => {
  if (on) {
    cloneScope.value = true
  }
})
const scopes = computed<string[]>(() => {
  const s: string[] = []
  if (cloneScope.value) {
    s.push('read')
  }
  if (pushScope.value) {
    s.push('write')
  }
  return s
})

// --- owner picker (BL-03) ---
// Admin: pick any user (fetched on open). Member: locked to self (props.userId).
// `ownerId` is the user the token is minted for; it seeds from props.userId.
const ownerId = ref(props.userId)
const users = ref<UserDTO[]>([])

async function loadUsers(): Promise<void> {
  if (!isAdmin.value) {
    return
  }
  try {
    users.value = await get<UserDTO[]>('/api/v1/users')
  } catch {
    // The picker degrades to the seeded owner if the list can't be fetched —
    // never block token creation on it.
    users.value = []
  }
}

// --- shown-once secret state (local ONLY, never persisted) ---
const secret = ref<string | null>(null)
const copied = ref(false)

// The Modal must stay non-dismissable while the secret is shown and not yet
// copied (D-09). Before the secret exists the create form is dismissable.
const blockClose = computed(() => secret.value !== null && !copied.value)
const secretShown = computed(() => secret.value !== null)

// Reset all state whenever the modal re-opens so a prior secret/attempt never
// leaks into the next creation.
watch(
  () => props.open,
  (isOpen) => {
    if (isOpen) {
      name.value = ''
      expiresAt.value = ''
      submitting.value = false
      errorMessage.value = ''
      secret.value = null
      copied.value = false
      // Reset scopes + owner to defaults on each open.
      cloneScope.value = true
      pushScope.value = false
      ownerId.value = props.userId
      users.value = []
      void loadUsers()
    }
  },
)

async function onSubmit(): Promise<void> {
  errorMessage.value = ''
  if (name.value.trim() === '') {
    errorMessage.value = 'A token name is required.'
    return
  }
  if (scopes.value.length === 0) {
    errorMessage.value = 'Select at least one scope.'
    return
  }
  submitting.value = true
  try {
    const body: CreateTokenRequest = {
      // The token is minted FOR the selected owner (admin) or self (member). The
      // Go handler requires user_id and 400s without it — admins may pick any
      // user, a member is locked to props.userId.
      user_id: isAdmin.value ? ownerId.value : props.userId,
      name: name.value.trim(),
      // Selected scopes (BL-03): clone -> read, push -> write; push implies clone.
      scopes: scopes.value,
      // Send a non-null expiry only when the operator provided one.
      expires_at: expiresAt.value.trim() === '' ? null : new Date(expiresAt.value).toISOString(),
    }
    const resp = await post<CreateTokenResponse>('/api/v1/tokens', body)
    // Hold the raw secret in component-local state ONLY (T-15-23). Switch the
    // modal into the shown-once state; close is now blocked until copy.
    secret.value = resp.token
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
    // shown secret so the operator can copy it manually. We still flip `copied`
    // so the operator is not permanently locked in the modal.
    const el = document.getElementById('token-secret-value')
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
// emits when blockClose is false). When dismissing the create form (no secret
// yet) we just close; if a secret were shown, Modal would not emit close.
function onModalClose(): void {
  emit('close')
}
</script>

<template>
  <Modal :open="open" labelledby="token-create-title" :block-close="blockClose" @close="onModalClose">
    <!-- Step 1: the create form. -->
    <form
      v-if="!secretShown"
      class="tc"
      novalidate
      data-test="token-create-form"
      @submit.prevent="onSubmit"
    >
      <h2 id="token-create-title" class="tc__title">Create token</h2>
      <p class="tc__lead">
        The secret is shown once at creation. Copy it before closing — it is never
        stored and can't be retrieved again.
      </p>

      <label class="tc__label" for="token-name">Name</label>
      <input
        id="token-name"
        v-model="name"
        class="tc__input mono"
        type="text"
        autocomplete="off"
        spellcheck="false"
        placeholder="ci-runner"
        data-test="token-name"
      />

      <!-- Owner picker (BL-03). Admin can mint a token for any user; a member is
           locked to self. The server is the real authority. -->
      <label class="tc__label" for="token-owner">Owner</label>
      <select
        v-if="isAdmin"
        id="token-owner"
        v-model="ownerId"
        class="tc__input"
        data-test="token-owner"
      >
        <option value="" disabled>Select a user…</option>
        <option v-for="u in users" :key="u.id" :value="u.id">{{ u.email }}</option>
      </select>
      <input
        v-else
        id="token-owner"
        class="tc__input mono"
        type="text"
        :value="props.userId"
        readonly
        disabled
        data-test="token-owner-self"
      />
      <p v-if="!isAdmin" class="tc__hint">
        Members can only mint their own tokens.
      </p>

      <!-- Scopes (BL-03). Push implies clone — checking push auto-checks and locks
           clone (wire: clone -> read, push -> write). -->
      <span class="tc__label">Scopes</span>
      <label class="tc__check">
        <input
          v-model="cloneScope"
          type="checkbox"
          :disabled="cloneLocked"
          data-test="token-scope-clone"
        />
        <span>Clone <span class="tc__scope-note">(read)</span></span>
      </label>
      <label class="tc__check">
        <input v-model="pushScope" type="checkbox" data-test="token-scope-push" />
        <span>Push <span class="tc__scope-note">(write — implies clone)</span></span>
      </label>

      <label class="tc__label" for="token-expiry">Expires (optional)</label>
      <input
        id="token-expiry"
        v-model="expiresAt"
        class="tc__input"
        type="date"
        data-test="token-expiry"
      />

      <p v-if="errorMessage" class="tc__error" role="alert">{{ errorMessage }}</p>

      <div class="tc__actions">
        <AppButton variant="secondary" data-test="token-cancel" @click="onModalClose">
          Cancel
        </AppButton>
        <AppButton type="submit" variant="primary" :loading="submitting" :disabled="submitting">
          Create token
        </AppButton>
      </div>
    </form>

    <!-- Step 2: the shown-once secret (copy-to-continue). -->
    <div v-else class="tc" data-test="token-secret-panel">
      <h2 id="token-create-title" class="tc__title">Copy your token</h2>
      <p class="tc__lead">
        This is the only time the secret is shown. Copy it now — closing is blocked
        until you do, and it can never be retrieved again.
      </p>

      <code id="token-secret-value" class="tc__secret mono" data-test="token-secret">{{ secret }}</code>

      <p v-if="copied" class="tc__copied" role="status" data-test="token-copied">
        Copied. You can close this dialog now.
      </p>

      <div class="tc__actions">
        <AppButton variant="secondary" data-test="token-copy" @click="onCopy">
          {{ copied ? 'Copy again' : 'Copy' }}
        </AppButton>
        <AppButton
          variant="primary"
          :disabled="!copied"
          data-test="token-done"
          @click="onDone"
        >
          Done
        </AppButton>
      </div>
    </div>
  </Modal>
</template>

<style scoped>
.tc {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.mono {
  font-family: var(--font-mono);
}

.tc__title {
  margin: 0;
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  line-height: var(--line-display);
  color: var(--color-text);
}

.tc__lead {
  margin: 0 0 var(--space-sm);
  color: var(--color-muted);
  font-size: var(--font-size-body);
  line-height: var(--line-body);
}

.tc__label {
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.tc__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
}

.tc__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.tc__check {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  min-height: var(--hit-target);
  font-size: var(--font-size-body);
  color: var(--color-text);
}

.tc__scope-note {
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.tc__hint {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  line-height: var(--line-label);
}

.tc__secret {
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

.tc__error {
  margin: 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.tc__copied {
  margin: 0;
  color: var(--color-green);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.tc__actions {
  display: flex;
  justify-content: flex-end;
  gap: var(--space-md);
  margin-top: var(--space-md);
}
</style>
