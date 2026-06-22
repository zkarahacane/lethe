<script setup lang="ts">
// RepoForm — new/edit repository form (UI-11, D-01/D-04/D-14).
//
// The upstream-auth selector exposes EXACTLY two options: { public, token }.
// Secure-shell key upstream auth is NOT a UI option (D-01) — the gateway upstream
// fetch is HTTPS-only and the Phase 14 freeze removed it from all copy; it is
// deferred to V2. The credential input is shown ONLY when `token` is selected and is
// REQUEST-ONLY: it is sent in the POST/PATCH body and is NEVER prefilled from a
// RepoDTO (which carries no credential field, D-04). In EDIT mode `path` is
// read-only (D-14). The whole form is intended for admins — the host gates it via
// RoleGate, and the server requireAdmin is the real authority (defense in depth).

import { computed, onMounted, reactive, ref } from 'vue'
import { ApiResponseError, get, NetworkError, patch, post } from '@/api/client'
import { useAuthStore } from '@/stores/auth'
import type {
  CreateRepoRequest,
  RepoDTO,
  TenantDTO,
  UpdateRepoRequest,
  UpstreamAuthType,
} from '@/api/types'
import AppButton from '@/components/Button.vue'

const props = withDefaults(
  defineProps<{
    mode: 'create' | 'edit'
    /** The repo being edited (edit mode only). Never carries a credential (D-04). */
    repo?: RepoDTO | null
  }>(),
  {
    repo: null,
  },
)

const emit = defineEmits<{
  // The repo was created/updated — the host re-fetches and closes the form.
  (e: 'saved', repo: RepoDTO): void
  (e: 'cancel'): void
}>()

const isEdit = computed(() => props.mode === 'edit')

// Form state. Note: the credential is intentionally seeded EMPTY in edit mode —
// it is request-only and never read back from a RepoDTO (D-04). A blank credential
// on edit means "leave the stored credential unchanged".
const form = reactive<{
  path: string
  upstream: string
  upstreamAuthType: UpstreamAuthType
  credential: string
  anonymizeOverride: boolean
}>({
  path: props.repo?.path ?? '',
  upstream: props.repo?.upstream ?? '',
  upstreamAuthType: props.repo?.upstream_auth_type ?? 'public',
  credential: '',
  anonymizeOverride: false,
})

// Upstream-auth radio-cards (BL-02). The UI exposes EXACTLY two selectable modes
// (D-01) — public and token. The SSH-key card is rendered for design fidelity with
// the mockup's three-card layout but is DISABLED ("deferred to V2", GW-V2-03): the
// UpstreamAuthType union has no `ssh_key` member by construction (types.ts).
type AuthCard = {
  value: UpstreamAuthType | 'ssh_key'
  label: string
  description: string
  disabled?: boolean
}
const authCards: AuthCard[] = [
  {
    value: 'token',
    label: 'Token',
    description: 'HTTPS personal access token, stored encrypted on the gateway.',
  },
  {
    value: 'ssh_key',
    label: 'SSH key',
    description: 'Deferred to V2 — the upstream fetch is HTTPS-only today.',
    disabled: true,
  },
  {
    value: 'public',
    label: 'Public',
    description: 'No credential — the upstream is publicly cloneable.',
  },
]

function selectAuth(card: AuthCard): void {
  if (card.disabled) {
    return
  }
  form.upstreamAuthType = card.value as UpstreamAuthType
}

const showCredential = computed(() => form.upstreamAuthType === 'token')

// Slug-prefix split field (BL-02). The locked `<org-slug>/` segment is illustrative
// — the editable path still carries the full routing value the backend stores. The
// slug is fetched from the caller's own tenant (same source as AccountView); it
// falls back to a generic placeholder if the read fails (it must never break the
// form). Edit mode shows the existing path read-only, so the prefix is decorative.
const auth = useAuthStore()
const orgSlug = ref('')
const slugPrefix = computed(() => (orgSlug.value === '' ? '<org-slug>' : orgSlug.value) + '/')

onMounted(async () => {
  const tenantId = auth.currentUser?.user.tenant_id
  if (!tenantId) {
    return
  }
  try {
    const tenant = await get<TenantDTO>('/api/v1/tenants/' + encodeURIComponent(tenantId))
    orgSlug.value = tenant.slug
  } catch {
    // Decorative only — leave the placeholder, never break the form.
  }
})

const submitting = ref(false)
const errorMessage = ref('')

async function onSubmit(): Promise<void> {
  errorMessage.value = ''
  if (!isEdit.value && form.path.trim() === '') {
    errorMessage.value = 'A repository path is required.'
    return
  }
  if (form.upstream.trim() === '') {
    errorMessage.value = 'An upstream URL is required.'
    return
  }
  submitting.value = true
  try {
    let saved: RepoDTO
    if (isEdit.value) {
      const id = props.repo?.id ?? ''
      const body: UpdateRepoRequest = {
        upstream: form.upstream.trim(),
        upstream_auth_type: form.upstreamAuthType,
      }
      // Send the credential ONLY when token-auth and the operator typed a new one
      // (request-only rotation). For public, never send a credential.
      if (form.upstreamAuthType === 'token' && form.credential !== '') {
        body.upstream_credential = form.credential
      }
      saved = await patch<RepoDTO>('/api/v1/repos/' + encodeURIComponent(id), body)
    } else {
      const body: CreateRepoRequest = {
        path: form.path.trim(),
        upstream: form.upstream.trim(),
        upstream_auth_type: form.upstreamAuthType,
      }
      if (form.upstreamAuthType === 'token' && form.credential !== '') {
        body.upstream_credential = form.credential
      }
      saved = await post<RepoDTO>('/api/v1/repos', body)
    }
    // Drop the credential from memory immediately after the request.
    form.credential = ''
    emit('saved', saved)
  } catch (err) {
    if (err instanceof ApiResponseError) {
      // 409 (duplicate path) and 400 (validation) carry an { error } envelope.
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
</script>

<template>
  <form class="rf" novalidate data-test="repo-form" @submit.prevent="onSubmit">
    <h2 id="repo-form-title" class="rf__title">
      {{ isEdit ? 'Edit repository' : 'New repository' }}
    </h2>

    <label class="rf__label" for="repo-path">Incoming path</label>
    <div class="rf__split" :class="{ 'rf__split--disabled': isEdit }">
      <span class="rf__prefix mono" aria-hidden="true">{{ slugPrefix }}</span>
      <input
        id="repo-path"
        v-model="form.path"
        class="rf__input rf__input--split mono"
        type="text"
        autocomplete="off"
        spellcheck="false"
        placeholder="team/service"
        :disabled="isEdit"
        :readonly="isEdit"
        data-test="repo-path"
      />
    </div>
    <p v-if="isEdit" class="rf__hint">The path is fixed once a repository is created.</p>
    <p v-else class="rf__hint">
      The incoming clone/push path. It feeds Git routing and is required.
    </p>

    <label class="rf__label" for="repo-upstream">Upstream URL</label>
    <input
      id="repo-upstream"
      v-model="form.upstream"
      class="rf__input mono"
      type="url"
      autocomplete="off"
      spellcheck="false"
      placeholder="https://git.example.com/team/service.git"
      data-test="repo-upstream"
    />

    <span class="rf__label">Upstream authentication</span>
    <!-- Radio-cards (BL-02). Keeps the same form-state binding (`repo-auth` hidden
         select preserved for the e2e/data-test hook) while presenting the three
         modes as selectable cards. -->
    <div class="rf__cards" role="radiogroup" aria-label="Upstream authentication">
      <button
        v-for="card in authCards"
        :key="card.value"
        type="button"
        role="radio"
        class="rf__card"
        :class="{
          'rf__card--active': form.upstreamAuthType === card.value,
          'rf__card--disabled': card.disabled,
        }"
        :aria-checked="form.upstreamAuthType === card.value ? 'true' : 'false'"
        :disabled="card.disabled || undefined"
        :data-test="'repo-auth-' + card.value"
        @click="selectAuth(card)"
      >
        <span class="rf__card-label">{{ card.label }}</span>
        <span class="rf__card-desc">{{ card.description }}</span>
      </button>
    </div>
    <!-- Hidden mirror of the selected mode — preserves the `repo-auth` test hook
         and keeps the value in the form for any selector relying on it. -->
    <select
      id="repo-auth"
      v-model="form.upstreamAuthType"
      class="rf__hidden-select"
      tabindex="-1"
      aria-hidden="true"
      data-test="repo-auth"
    >
      <option value="public">public</option>
      <option value="token">token</option>
    </select>

    <!-- Credential is request-only and shown only for token auth (D-04). It is
         NEVER prefilled from a RepoDTO. On edit, a blank value leaves the stored
         credential unchanged. -->
    <template v-if="showCredential">
      <label class="rf__label" for="repo-credential">Upstream credential</label>
      <input
        id="repo-credential"
        v-model="form.credential"
        class="rf__input mono"
        type="password"
        autocomplete="off"
        spellcheck="false"
        :placeholder="isEdit ? 'Leave blank to keep the current credential' : 'Personal access token'"
        data-test="repo-credential"
      />
      <p class="rf__hint">
        Stored encrypted on the gateway and injected at clone/push time. It is never
        returned to the console.
      </p>
    </template>

    <span class="rf__label">Anonymization</span>
    <!-- Segmented control (BL-02) replacing the inherit/override checkbox. The
         hidden checkbox mirror preserves the `repo-anon-override` test hook. -->
    <div class="rf__segmented" role="radiogroup" aria-label="Anonymization">
      <button
        type="button"
        role="radio"
        class="rf__segment"
        :class="{ 'rf__segment--active': !form.anonymizeOverride }"
        :aria-checked="!form.anonymizeOverride ? 'true' : 'false'"
        data-test="repo-anon-inherit"
        @click="form.anonymizeOverride = false"
      >
        Inherit org defaults
      </button>
      <button
        type="button"
        role="radio"
        class="rf__segment"
        :class="{ 'rf__segment--active': form.anonymizeOverride }"
        :aria-checked="form.anonymizeOverride ? 'true' : 'false'"
        data-test="repo-anon-override-seg"
        @click="form.anonymizeOverride = true"
      >
        Override
      </button>
    </div>
    <input
      v-model="form.anonymizeOverride"
      type="checkbox"
      class="rf__hidden-check"
      tabindex="-1"
      aria-hidden="true"
      data-test="repo-anon-override"
    />
    <p class="rf__hint">
      Inherit applies the Organization defaults. Override lets you configure
      per-pattern rules on the repository's Mapping tab.
    </p>

    <p v-if="errorMessage" class="rf__error" role="alert" data-test="repo-error">
      {{ errorMessage }}
    </p>

    <div class="rf__actions">
      <AppButton variant="secondary" data-test="repo-cancel" @click="emit('cancel')">
        Cancel
      </AppButton>
      <AppButton type="submit" variant="primary" :loading="submitting" :disabled="submitting">
        {{ isEdit ? 'Save changes' : 'Create repository' }}
      </AppButton>
    </div>
  </form>
</template>

<style scoped>
.rf {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.mono {
  font-family: var(--font-mono);
}

.rf__title {
  margin: 0 0 var(--space-sm);
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  line-height: var(--line-display);
  color: var(--color-text);
}

.rf__label {
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.rf__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
}

.rf__input:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.rf__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

/* Slug-prefix split field. */
.rf__split {
  display: flex;
  align-items: stretch;
  border: 1px solid var(--color-border);
  border-radius: 6px;
  background: var(--color-bg);
  overflow: hidden;
}

.rf__split:focus-within {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.rf__split--disabled {
  opacity: 0.6;
}

.rf__prefix {
  display: inline-flex;
  align-items: center;
  padding: 0 var(--space-md);
  background: var(--color-surface);
  border-right: 1px solid var(--color-border);
  color: var(--color-muted);
  font-size: var(--font-size-body);
  white-space: nowrap;
}

.rf__input--split {
  flex: 1;
  min-width: 0;
  border: none;
  border-radius: 0;
}

.rf__input--split:focus {
  outline: none;
}

/* Upstream-auth radio-cards. */
.rf__cards {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
  gap: var(--space-sm);
}

.rf__card {
  display: flex;
  flex-direction: column;
  gap: var(--space-xs);
  padding: var(--space-md);
  text-align: left;
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  cursor: pointer;
}

.rf__card--active {
  border-color: var(--color-blue);
  outline: 1px solid var(--color-blue);
}

.rf__card--disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.rf__card:focus-visible {
  outline: 2px solid var(--color-blue);
  outline-offset: 2px;
}

.rf__card-label {
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
}

.rf__card-desc {
  font-size: var(--font-size-label);
  line-height: var(--line-label);
  color: var(--color-muted);
}

/* Anonymization segmented control. */
.rf__segmented {
  display: inline-flex;
  align-self: flex-start;
  padding: var(--space-xs);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 8px;
  gap: var(--space-xs);
}

.rf__segment {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: transparent;
  border: none;
  border-radius: 6px;
  color: var(--color-muted);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
  cursor: pointer;
}

.rf__segment--active {
  background: var(--color-surface);
  color: var(--color-text);
}

.rf__segment:focus-visible {
  outline: 2px solid var(--color-blue);
  outline-offset: 2px;
}

/* Hidden mirrors preserving the original test hooks / form state. */
.rf__hidden-select,
.rf__hidden-check {
  position: absolute;
  width: 1px;
  height: 1px;
  padding: 0;
  margin: -1px;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}

.rf__check {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  min-height: var(--hit-target);
  font-size: var(--font-size-body);
  color: var(--color-text);
}

.rf__hint {
  margin: 0 0 var(--space-sm);
  color: var(--color-muted);
  font-size: var(--font-size-label);
  line-height: var(--line-label);
}

.rf__error {
  margin: 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.rf__actions {
  display: flex;
  justify-content: flex-end;
  gap: var(--space-md);
  margin-top: var(--space-md);
}
</style>
