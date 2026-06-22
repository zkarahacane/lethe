<script setup lang="ts">
// Sign-in screen: full-height auth shell hosting SignInForm.
// Heading "Sign in to Lethe". Successful sign-in routes to '/' (the dashboard,
// handled inside SignInForm).

import SignInForm from '@/components/SignInForm.vue'
</script>

<template>
  <main class="signin-view">
    <section class="signin-view__card">
      <h1 class="signin-view__heading">Sign in to Lethe</h1>
      <SignInForm />
    </section>
  </main>
</template>

<style scoped>
.signin-view {
  display: flex;
  align-items: center;
  justify-content: center;
  min-height: 100vh;
  padding: var(--space-3xl) var(--space-lg);
  background: var(--color-bg);
}

.signin-view__card {
  width: 100%;
  max-width: 420px;
  padding: var(--space-xl);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 12px;
}

.signin-view__heading {
  margin: 0 0 var(--space-lg);
  font-size: var(--font-size-h1);
  font-weight: var(--weight-semibold);
  line-height: var(--line-h1);
  color: var(--color-text);
}
</style>
