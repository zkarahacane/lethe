// Application entry point.
//
// Wires Pinia + Router, imports the locked design-system tokens, configures the
// api client with the auth-store/router collaborators (the 401 interceptor needs
// them), and applies the persisted theme before mount.

import { createApp } from 'vue'
import { createPinia } from 'pinia'
import App from './App.vue'
import router from './router'
import { configureClient } from '@/api/client'
import { useAuthStore } from '@/stores/auth'
import { useThemeStore } from '@/stores/theme'
import './styles/tokens.css'

const app = createApp(App)
const pinia = createPinia()

app.use(pinia)

// Configure the api client BEFORE the router so the 401 interceptor is wired by
// the time any guarded navigation can trigger an API call. getCsrfToken supplies the
// double-submit CSRF token (session-cookie auth — 19-06); getToken stays for the
// optional Bearer attach and is null on the console human path.
const auth = useAuthStore(pinia)
configureClient({
  getToken: () => auth.getToken(),
  getCsrfToken: () => auth.getCsrfToken(),
  onUnauthorized: () => auth.signOut(),
  redirectToSignIn: () => {
    // HARD-CODED literal — `reason` is never sourced from input (no open redirect).
    void router.push('/sign-in?reason=session_expired')
  },
})

// Apply the persisted theme on boot (theme preference only — never a secret).
useThemeStore(pinia).applyOnBoot()

// Re-hydrate the session from the httpOnly cookie a returning user still holds, so a
// hard reload / deep-link lands authenticated rather than bouncing to /sign-in. A
// 401 (no/expired session) leaves the store signed out and the router guard bounces.
// Await it so isAuthenticated is settled before the first guarded navigation resolves.
void auth.hydrate().finally(() => {
  app.use(router)
  app.mount('#app')
})
