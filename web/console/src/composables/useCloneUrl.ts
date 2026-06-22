// useCloneUrl — shared helpers + composable for the gateway git-clone command
// shown by the console's "Clone" affordance (the repos list + the repo detail).
// Mirrors AccountView's clone-command construction (D-02):
//   git clone http://<slug>:<your-token>@<gateway-host>/<slug>/<repo-path>
//
// SECURITY (mirrors AccountView): the credential segment is ALWAYS the literal
// <your-token> placeholder. The real PAT (held only in the auth-store module
// closure) is NEVER read here, NEVER rendered, NEVER logged. The repo upstream
// URL/credential never appears — the command is built solely from the gateway
// public_url host + the caller's own tenant slug + the repo path.

import { onMounted, ref, type Ref } from 'vue'
import { get } from '@/api/client'
import { useAuthStore } from '@/stores/auth'
import type { SettingsDTO, TenantDTO } from '@/api/types'

/** The literal non-secret credential placeholder (mirrors AccountView). */
export const TOKEN_PLACEHOLDER = '<your-token>'

/**
 * Extract the host (host[:port]) from the gateway public_url. Falls back to a
 * best-effort strip when the value is not a parseable absolute URL (still never
 * the upstream). Ported from AccountView.hostFromPublicUrl so both surfaces share
 * one tested implementation.
 */
export function hostFromPublicUrl(raw: string): string {
  if (raw === '') {
    return ''
  }
  try {
    return new URL(raw).host
  } catch {
    return raw.replace(/^[a-z]+:\/\//i, '').replace(/\/.*$/, '')
  }
}

/**
 * Build the git-clone command for a repo (D-02):
 *   git clone http://<slug>:<your-token>@<host>/<slug>/<repoPath>
 * The credential is the LITERAL placeholder; the host is the GATEWAY public_url
 * host; the path is the repo's own path. Returns '' when host or slug is unknown
 * so the caller hides the affordance rather than rendering a half-built command.
 */
export function buildCloneCommand(opts: { host: string; slug: string; repoPath: string }): string {
  const { host, slug, repoPath } = opts
  if (host === '' || slug === '') {
    return ''
  }
  return `git clone http://${slug}:${TOKEN_PLACEHOLDER}@${host}/${slug}/${repoPath}`
}

/** The reactive clone context shared by the list + detail Clone affordances. */
export interface CloneContext {
  /** The gateway host (host[:port]) derived from settings.public_url. */
  host: Ref<string>
  /** The caller's own tenant slug. */
  slug: Ref<string>
  /** True once host + slug are both resolved — gates the Clone affordance. */
  ready: Ref<boolean>
  /** Re-resolve the host + slug (e.g. a Retry). */
  reload: () => Promise<void>
}

/**
 * Resolve the two member-safe sources needed to build a clone command: the
 * gateway host (GET /api/v1/settings -> public_url) and the caller's own tenant
 * slug (GET /api/v1/tenants/{tenant_id}; handleGetTenant self-scopes to the
 * caller's tenant, so this is not a cross-tenant oracle).
 *
 * On ANY failure the context stays `ready=false`, so the consuming view simply
 * hides the Clone affordance rather than breaking — the clone URL is a
 * convenience, never load-bearing. Mirrors AccountView's mount fetches.
 */
export function useCloneContext(): CloneContext {
  const auth = useAuthStore()
  const host = ref('')
  const slug = ref('')
  const ready = ref(false)

  async function reload(): Promise<void> {
    ready.value = false
    const tenantId = auth.currentUser?.user.tenant_id ?? ''
    if (tenantId === '') {
      return
    }
    try {
      const [s, t] = await Promise.all([
        get<SettingsDTO>('/api/v1/settings'),
        get<TenantDTO>('/api/v1/tenants/' + encodeURIComponent(tenantId)),
      ])
      host.value = hostFromPublicUrl(s.public_url)
      slug.value = t.slug
      ready.value = host.value !== '' && slug.value !== ''
    } catch {
      // Non-fatal: the Clone affordance is hidden when not ready. The clone URL
      // is a convenience, so a settings/tenant fetch failure must not break the
      // host view.
      ready.value = false
    }
  }

  onMounted(reload)

  return { host, slug, ready, reload }
}
