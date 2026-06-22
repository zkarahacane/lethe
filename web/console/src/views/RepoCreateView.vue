<script setup lang="ts">
// RepoCreateView (UI-11, D-14, CR-02) — the create-repository surface.
//
// ReposView's "New repository" primary action routes here (/repos/new). This view
// hosts RepoForm in CREATE mode; on `saved` it navigates to the new repo's detail
// page, on `cancel` it returns to the repositories list. The form (and its POST)
// is admin-gated by the server requireAdmin (the real authority) — the list
// action is additionally RoleGate-disabled for non-admins.

import { useRouter } from 'vue-router'
import type { RepoDTO } from '@/api/types'
import AppShell from '@/components/AppShell.vue'
import RepoForm from '@/components/RepoForm.vue'

const router = useRouter()

function onSaved(repo: RepoDTO): void {
  void router.push('/repos/' + encodeURIComponent(repo.id))
}

function onCancel(): void {
  void router.push('/repos')
}
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="new repository"
    heading="New repository"
    subtitle="Add a repository to start proxying it through the gateway."
  >
    <section class="card">
      <RepoForm mode="create" @saved="onSaved" @cancel="onCancel" />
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
</style>
