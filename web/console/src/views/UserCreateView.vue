<script setup lang="ts">
// UserCreateView (UI-04, CR-02) — the invite-member surface.
//
// UsersView's "Invite member" primary action routes here (/users/new). This view
// POSTs an email + role to /api/v1/users; on success it navigates to the new
// member's detail page, on cancel it returns to the members list. The POST is
// admin-gated by the server requireAdmin (the real authority) — the list action
// is additionally RoleGate-disabled for non-admins.

import { reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { ApiResponseError, NetworkError, post } from '@/api/client'
import type { CreateUserRequest, Role, UserDTO } from '@/api/types'
import AppShell from '@/components/AppShell.vue'
import AppButton from '@/components/Button.vue'

const router = useRouter()

const form = reactive<{ email: string; role: Role }>({
  email: '',
  role: 'member',
})

const roleOptions: { value: Role; label: string }[] = [
  { value: 'member', label: 'Member' },
  { value: 'admin', label: 'Admin' },
]

const submitting = ref(false)
const errorMessage = ref('')

async function onSubmit(): Promise<void> {
  errorMessage.value = ''
  if (form.email.trim() === '') {
    errorMessage.value = 'An email address is required.'
    return
  }
  submitting.value = true
  try {
    const body: CreateUserRequest = {
      email: form.email.trim(),
      role: form.role,
    }
    const created = await post<UserDTO>('/api/v1/users', body)
    void router.push('/users/' + encodeURIComponent(created.id))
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

function onCancel(): void {
  void router.push('/users')
}
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="invite member"
    heading="Invite member"
    subtitle="Give a person access to this Organization."
  >
    <section class="card">
      <form class="uf" novalidate data-test="user-invite-form" @submit.prevent="onSubmit">
        <label class="uf__label" for="user-email">Email</label>
        <input
          id="user-email"
          v-model="form.email"
          class="uf__input mono"
          type="email"
          autocomplete="off"
          spellcheck="false"
          placeholder="person@example.com"
          data-test="user-email"
        />

        <label class="uf__label" for="user-role">Role</label>
        <select id="user-role" v-model="form.role" class="uf__input" data-test="user-role">
          <option v-for="opt in roleOptions" :key="opt.value" :value="opt.value">
            {{ opt.label }}
          </option>
        </select>

        <p v-if="errorMessage" class="uf__error" role="alert" data-test="user-error">
          {{ errorMessage }}
        </p>

        <div class="uf__actions">
          <AppButton variant="secondary" data-test="user-cancel" @click="onCancel">
            Cancel
          </AppButton>
          <AppButton type="submit" variant="primary" :loading="submitting" :disabled="submitting">
            Send invite
          </AppButton>
        </div>
      </form>
    </section>
  </AppShell>
</template>

<style scoped>
.card {
  padding: var(--space-lg);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.uf {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.mono {
  font-family: var(--font-mono);
}

.uf__label {
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.uf__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
}

.uf__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.uf__error {
  margin: 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.uf__actions {
  display: flex;
  justify-content: flex-end;
  gap: var(--space-md);
  margin-top: var(--space-md);
}
</style>
