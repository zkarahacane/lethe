<script setup lang="ts">
// SignInForm — email + password console login (BL-12, Plan 06, T-19-06-PW/ENUM; UI-17).
//
// The PAT-paste field is GONE, and so is the Organization field — sign-in is org-free
// (UI-17): the active organization defaults from the session's default, server-side.
// The form composes the locked design-system primitives (Button + the existing
// signin__* input markup/tokens) into an email + password form. On submit it calls
// auth.login(email, password); on success it routes to '/' (the dashboard). A rejected
// login surfaces a single GENERIC inline error ("Those credentials were not accepted")
// — never email-vs-password specific (no enumeration oracle). The password input is
// type=password and its value is never rendered back to the DOM, logged, or stored.
//
// Conditional sign-in switch: the password form renders only when the server reports
// `password_login_enabled: true` (GET /api/v1/settings). When false (a non-password
// identity provider) the page renders a neutral "Password sign-in is disabled by the
// configured identity provider." notice — no action, no SSO control ships (owner
// decision 2026-06-12). The `password_login_enabled` read stays as the seam for a
// future non-password provider.

import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useAuthStore, InvalidCredentialsError } from '@/stores/auth'
import { get, NetworkError } from '@/api/client'
import type { SettingsDTO } from '@/api/types'
import AppButton from '@/components/Button.vue'

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()

const email = ref('')
const password = ref('')
const submitting = ref(false)
const errorMessage = ref('')

// Whether email+password login is offered. Defaults to true (the local-password
// build) so the form renders without waiting on /settings; flipped to false only if
// the server explicitly reports a non-password provider (the page then shows the
// neutral disabled-password notice instead of the form). A /settings failure leaves
// the password form shown (fail-safe — the default OSS build is password-capable).
const passwordLoginEnabled = ref(true)

const showSessionExpired = computed(() => route.query.reason === 'session_expired')

onMounted(async () => {
  try {
    const settings = await get<SettingsDTO>('/api/v1/settings')
    passwordLoginEnabled.value = settings.password_login_enabled
  } catch {
    // Keep the password form visible if settings can't be read (default build).
    passwordLoginEnabled.value = true
  }
})

async function onSubmit(): Promise<void> {
  errorMessage.value = ''
  if (email.value.trim() === '' || password.value === '') {
    errorMessage.value = 'Those credentials were not accepted.'
    return
  }
  submitting.value = true
  try {
    await auth.login(email.value.trim(), password.value)
    // Clear the password from memory immediately after a successful exchange.
    password.value = ''
    await router.push('/')
  } catch (err) {
    if (err instanceof InvalidCredentialsError) {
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
  <form
    v-if="passwordLoginEnabled"
    class="signin"
    novalidate
    @submit.prevent="onSubmit"
  >
    <p v-if="showSessionExpired" class="signin__notice" role="status">
      Your session expired. Sign in again to continue.
    </p>

    <label class="signin__label" for="email-field">Email</label>
    <input
      id="email-field"
      v-model="email"
      class="signin__input"
      type="email"
      name="email"
      autocomplete="username"
      spellcheck="false"
      placeholder="you@example.com"
      :aria-invalid="errorMessage !== '' || undefined"
    />

    <label class="signin__label" for="password-field">Password</label>
    <input
      id="password-field"
      v-model="password"
      class="signin__input"
      type="password"
      name="password"
      autocomplete="current-password"
      spellcheck="false"
      :aria-invalid="errorMessage !== '' || undefined"
    />

    <p v-if="errorMessage" class="signin__error" role="alert">{{ errorMessage }}</p>

    <AppButton type="submit" variant="primary" :loading="submitting" :disabled="submitting">
      Sign in
    </AppButton>
  </form>

  <!-- Disabled-password build: the configured identity provider does not offer
       email+password sign-in. A neutral notice renders — no action, no alternative
       sign-in control ships (owner decision 2026-06-12). -->
  <div v-else class="signin">
    <p v-if="showSessionExpired" class="signin__notice" role="status">
      Your session expired. Sign in again to continue.
    </p>
    <p class="signin__notice signin__notice--muted" role="status" data-test="password-login-disabled">
      Password sign-in is disabled by the configured identity provider.
    </p>
  </div>
</template>

<style scoped>
.signin {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.signin__notice {
  margin: 0 0 var(--space-sm);
  padding: var(--space-sm) var(--space-md);
  border: 1px solid var(--color-amber);
  border-radius: 6px;
  color: var(--color-amber);
  font-size: var(--font-size-body);
}

/* Neutral (non-warning) variant for the disabled-password notice — existing tokens only. */
.signin__notice--muted {
  border-color: var(--color-border);
  color: var(--color-muted);
}

.signin__label {
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.signin__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-mono);
  font-size: var(--font-size-body);
}

.signin__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.signin__error {
  margin: 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}
</style>
