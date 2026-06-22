// Application router (D-01, D-06, D-09).
//
// HTML5 history mode (`createWebHistory`) is REQUIRED by the Go SPA fallback
// (plan 14-01): deep-link / refresh on any non-/api path returns index.html (200)
// and the client router resolves the route.
//
// The beforeEach guard protects `requiresAuth` routes when the in-memory PAT is
// absent. The session-expired redirect on HTTP 401 is performed by the api client
// interceptor (client.ts), not here.

import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'
import { useAuthStore } from '@/stores/auth'

const routes: RouteRecordRaw[] = [
  {
    path: '/sign-in',
    name: 'sign-in',
    // Public — the unauthenticated shell.
    component: () => import('@/views/SignInView.vue'),
  },
  {
    // First authed surface (D-12): the dashboard now owns '/', replacing the
    // former '/' -> '/settings' redirect.
    path: '/',
    name: 'dashboard',
    meta: { requiresAuth: true },
    component: () => import('@/views/DashboardView.vue'),
  },
  {
    path: '/repos',
    name: 'repos',
    meta: { requiresAuth: true },
    component: () => import('@/views/ReposView.vue'),
  },
  {
    // Create surface (CR-02): MUST precede '/repos/:id' so '/repos/new' resolves
    // to the create form rather than matching the detail view with id="new".
    path: '/repos/new',
    name: 'repo-create',
    meta: { requiresAuth: true },
    component: () => import('@/views/RepoCreateView.vue'),
  },
  {
    path: '/repos/:id',
    name: 'repo-detail',
    meta: { requiresAuth: true },
    component: () => import('@/views/RepoDetailView.vue'),
  },
  {
    path: '/users',
    name: 'users',
    meta: { requiresAuth: true },
    component: () => import('@/views/UsersView.vue'),
  },
  {
    // Create surface (CR-02): MUST precede '/users/:id' so '/users/new' resolves
    // to the invite form rather than matching the detail view with id="new".
    path: '/users/new',
    name: 'user-create',
    meta: { requiresAuth: true },
    component: () => import('@/views/UserCreateView.vue'),
  },
  {
    path: '/users/:id',
    name: 'user-detail',
    meta: { requiresAuth: true },
    component: () => import('@/views/UserDetailView.vue'),
  },
  {
    path: '/tokens',
    name: 'tokens',
    meta: { requiresAuth: true },
    component: () => import('@/views/TokensView.vue'),
  },
  {
    path: '/grants',
    name: 'grants',
    meta: { requiresAuth: true },
    component: () => import('@/views/GrantsView.vue'),
  },
  {
    // Audit log (UI-07, D-17). Admin-only in practice (16-UI-SPEC Decision 2):
    // the nav entry is RoleGate-hidden and the SERVER tenant+role gate is
    // authoritative. The route guard only enforces auth presence — a member who
    // deep-links here gets the server's denial surfaced as the inline error.
    path: '/audit',
    name: 'audit',
    meta: { requiresAuth: true },
    component: () => import('@/views/AuditView.vue'),
  },
  {
    path: '/settings',
    name: 'settings',
    meta: { requiresAuth: true },
    component: () => import('@/views/SettingsView.vue'),
  },
  {
    // My Account (UI-10, D-01) — the member self-service surface. Member-accessible:
    // it reads the cached /me (no admin-gated fetch), so the guard only enforces
    // auth presence (no requiresAdmin). MUST stay before the catch-all below.
    path: '/account',
    name: 'account',
    meta: { requiresAuth: true },
    component: () => import('@/views/AccountView.vue'),
  },
  {
    // Catch-all: client-side fallback. Authenticated users land on '/'
    // (the dashboard); everyone else on /sign-in (the guard below enforces it).
    path: '/:pathMatch(.*)*',
    redirect: '/',
  },
]

export const router = createRouter({
  history: createWebHistory(),
  routes,
})

router.beforeEach((to) => {
  const auth = useAuthStore()
  if (to.meta.requiresAuth === true && !auth.isAuthenticated) {
    return { path: '/sign-in' }
  }
  return true
})

export default router
