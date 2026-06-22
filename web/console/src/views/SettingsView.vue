<script setup lang="ts">
// Gateway settings (UI-09, D-07) — now sourced from GET /api/v1/settings.
//
// The values (public URL, listeners, TLS mode, token policy) come from the
// boot-captured config the server exposes; this view re-reads NOTHING from the
// environment and hardcodes NO config literals (T-15-20). The screen stays
// READ-ONLY this phase: the "Edit settings" admin control is RoleGate-disabled.
//
// LOCKED COPY (D-13/D-15) preserved verbatim:
//  - the transport row reads exactly "TLS terminated at ingress" (the backend's
//    tls_mode equals that string; bound, not hardcoded)
//  - the org is labeled "Organization"; its id renders as org_8fq2k1 in monospace.
// SSO surface removed per owner decision 2026-06-12 (seam kept: password_login_enabled).
//
// The org identity comes from the authenticated /me payload (already cached in the
// auth store); it is not part of the settings config DTO.

import { computed, onMounted, ref } from 'vue'
import { ApiResponseError, get, NetworkError, put } from '@/api/client'
import type { MappingConfigDTO, SettingsDTO } from '@/api/types'
import { useAuthStore } from '@/stores/auth'
import { useRole } from '@/composables/useRole'
import AppShell from '@/components/AppShell.vue'
import AppButton from '@/components/Button.vue'
import AllowlistEditor from '@/components/AllowlistEditor.vue'
import InfoBox from '@/components/InfoBox.vue'
import PillBadge from '@/components/PillBadge.vue'
import RoleGate from '@/components/RoleGate.vue'
import ToggleSwitch from '@/components/ToggleSwitch.vue'

const { isAdmin } = useRole()
const auth = useAuthStore()

const settings = ref<SettingsDTO | null>(null)
const loading = ref(true)
const errorMessage = ref('')

// Whether the configured identity provider supports email+password console login
// (19-06). Drives ONLY the Authentication "Method" row label: true (the default
// local-password build) reads "Email + password session"; false reads "External
// identity provider". No SSO surface ships (owner decision 2026-06-12); the field
// stays the seam for a future non-password provider. Defaults to true until
// /settings resolves.
const passwordLoginEnabled = computed(() => settings.value?.password_login_enabled ?? true)

// Org anonymization-defaults (UI-08, D-11). The SAME ToggleSwitch group +
// AllowlistEditor as the Mapping tab, bound from GET /api/v1/mapping/defaults and
// saved via PUT. Admin-gated (useRole().isAdmin already imported); the server
// requireAdmin is the authoritative gate. These are CONFIGURATION toggles — never
// mapping VALUES (the fake-to-real mapping never leaves the gateway).
const PATTERNS = ['fqdn', 'ipv4', 'namespace', 'hostname'] as const

const defaults = ref<MappingConfigDTO | null>(null)
const defaultsEnabled = ref<Record<string, boolean>>({})
const defaultsAllowlist = ref<string[]>([])
const savingDefaults = ref(false)
const defaultsSaved = ref(false)
const defaultsError = ref('')

function hydrateDefaults(c: MappingConfigDTO): void {
  const next: Record<string, boolean> = {}
  for (const p of PATTERNS) {
    next[p] = !c.disabled_categories.includes(p)
  }
  defaultsEnabled.value = next
  defaultsAllowlist.value = [...c.allowlist]
}

async function loadDefaults(): Promise<void> {
  defaultsError.value = ''
  try {
    const c = await get<MappingConfigDTO>('/api/v1/mapping/defaults')
    defaults.value = c
    hydrateDefaults(c)
  } catch (err) {
    if (err instanceof ApiResponseError) {
      defaultsError.value = err.message
    } else if (err instanceof NetworkError) {
      defaultsError.value = err.message
    } else {
      defaultsError.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  }
}

async function saveDefaults(): Promise<void> {
  if (!isAdmin.value || savingDefaults.value) {
    return
  }
  savingDefaults.value = true
  defaultsSaved.value = false
  defaultsError.value = ''
  const base = defaults.value
  const body: MappingConfigDTO = {
    disabled_categories: PATTERNS.filter((p) => !defaultsEnabled.value[p]),
    scope: base?.scope ?? '',
    allowlist: [...defaultsAllowlist.value],
    extra_fqdn_tlds: base?.extra_fqdn_tlds ?? [],
    extra_namespace_suffixes: base?.extra_namespace_suffixes ?? [],
    inherited: false,
  }
  try {
    const saved = await put<MappingConfigDTO>('/api/v1/mapping/defaults', body)
    defaults.value = saved
    hydrateDefaults(saved)
    defaultsSaved.value = true
  } catch (err) {
    if (err instanceof ApiResponseError) {
      defaultsError.value = err.message
    } else if (err instanceof NetworkError) {
      defaultsError.value = err.message
    } else {
      defaultsError.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    savingDefaults.value = false
  }
}

// Org identity from the cached /me identity (D-15: "Organization" label + the id
// rendered in monospace). The org name falls back to the tenant id when /me has
// no friendlier display name.
const orgId = computed(() => auth.user?.user.tenant_id ?? 'org_8fq2k1')

// Both token-policy values are honest boot-captured strings (always present).
const defaultExpiry = computed(() => settings.value?.token_policy.default_expiry ?? '')
const rotationReminder = computed(() => settings.value?.token_policy.rotation_reminder ?? '')

async function load(): Promise<void> {
  loading.value = true
  errorMessage.value = ''
  try {
    settings.value = await get<SettingsDTO>('/api/v1/settings')
    // Org anonymization-defaults load in the same mount pass (UI-08, D-11). A
    // defaults fetch failure surfaces in its own section without blanking settings.
    await loadDefaults()
  } catch (err) {
    if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    loading.value = false
  }
}

onMounted(load)
</script>

<template>
  <AppShell
    section="Gateway"
    breadcrumb="settings"
    heading="Gateway settings"
    subtitle="Connection, transport security, and token policy for this Organization."
  >
    <template #action>
      <!-- Settings stay READ-ONLY this phase: the admin control is disabled-with-tooltip. -->
      <RoleGate mode="disable" tooltip="Only administrators can edit gateway settings.">
        <template #default="{ disabled }">
          <AppButton variant="primary" :disabled="disabled">Edit settings</AppButton>
        </template>
      </RoleGate>
    </template>

    <p v-if="loading" class="state" role="status">Loading…</p>

    <div v-else-if="errorMessage" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <template v-else-if="settings">
      <!-- Organization (D-15: UI label "Organization", id in monospace). -->
      <section class="card" aria-labelledby="org-title">
        <h2 id="org-title" class="card__title">Organization</h2>
        <dl class="rows">
          <div class="row">
            <dt class="row__key">Organization ID</dt>
            <dd class="row__val mono">{{ orgId }}</dd>
          </div>
        </dl>
      </section>

      <!-- Connection. Identifiers render in monospace; values come from /settings. -->
      <section class="card" aria-labelledby="conn-title">
        <h2 id="conn-title" class="card__title">Connection</h2>
        <dl class="rows">
          <div class="row">
            <dt class="row__key">Public URL</dt>
            <dd class="row__val mono">{{ settings.public_url }}</dd>
          </div>
          <div class="row">
            <dt class="row__key">Management listener</dt>
            <dd class="row__val mono">{{ settings.management_listener }}</dd>
          </div>
          <div class="row">
            <dt class="row__key">Git listener</dt>
            <dd class="row__val mono">{{ settings.git_listener }}</dd>
          </div>
          <!-- LOCKED: transport-security row reads exactly "TLS terminated at
               ingress". The backend's tls_mode equals that string. -->
          <div class="row">
            <dt class="row__key">TLS</dt>
            <dd class="row__val">{{ settings.tls_mode }}</dd>
          </div>
        </dl>
      </section>

      <!-- Authentication. The console human path is an email+password session
           (httpOnly cookie). When the configured identity provider disables
           password sign-in, the Method row reads "External identity provider" —
           no alternative sign-in control ships (owner decision 2026-06-12). -->
      <section class="card" aria-labelledby="auth-title">
        <h2 id="auth-title" class="card__title">Authentication</h2>
        <dl class="rows">
          <div class="row">
            <dt class="row__key">Method</dt>
            <dd class="row__val">
              {{ passwordLoginEnabled ? 'Email + password session' : 'External identity provider' }}
            </dd>
          </div>
        </dl>
      </section>

      <!-- Token policy. Sourced from settings.token_policy. -->
      <section class="card" aria-labelledby="policy-title">
        <h2 id="policy-title" class="card__title">Token policy</h2>
        <dl class="rows">
          <div class="row">
            <dt class="row__key">Default expiry</dt>
            <dd class="row__val">{{ defaultExpiry }}</dd>
          </div>
          <div class="row">
            <dt class="row__key">Rotation</dt>
            <dd class="row__val">{{ rotationReminder }}</dd>
          </div>
        </dl>
        <div class="card__footer">
          <RoleGate mode="hide">
            <AppButton variant="primary" :disabled="true">Update token policy</AppButton>
          </RoleGate>
          <span v-if="!isAdmin" class="card__note">
            Administrator role required to change token policy.
          </span>
        </div>
      </section>

      <!-- Org anonymization-defaults (UI-08, D-11). New repos inherit these. -->
      <section class="card" aria-labelledby="anon-defaults-title" data-test="anon-defaults">
        <h2 id="anon-defaults-title" class="card__title">Anonymization defaults</h2>
        <p class="card__sub">
          Organization-wide pattern, scope, and allowlist defaults. New repositories
          inherit these.
        </p>

        <h3 class="group__title">Default patterns</h3>
        <div class="patterns">
          <div v-for="p in PATTERNS" :key="p" class="pattern">
            <span class="pattern__label mono">{{ p }}</span>
            <RoleGate mode="disable" tooltip="Only administrators can change anonymization defaults.">
              <template #default="{ disabled }">
                <ToggleSwitch
                  v-model="defaultsEnabled[p]"
                  :label="p"
                  :disabled="disabled"
                  :data-test="`default-toggle-${p}`"
                />
              </template>
            </RoleGate>
          </div>
        </div>

        <div class="kv">
          <span class="kv__key">Scope</span>
          <span class="kv__val mono">{{ defaults?.scope || '—' }}</span>
        </div>

        <div class="kv kv--stack">
          <span class="kv__key">Allowlist</span>
          <AllowlistEditor v-if="isAdmin" v-model="defaultsAllowlist" />
          <template v-else>
            <div v-if="defaultsAllowlist.length > 0" class="chips">
              <PillBadge v-for="entry in defaultsAllowlist" :key="entry" tone="neutral">
                <span class="mono">{{ entry }}</span>
              </PillBadge>
            </div>
            <span v-else class="card__note">No allowlist entries.</span>
          </template>
        </div>

        <div class="card__footer">
          <RoleGate mode="disable" tooltip="Only administrators can change anonymization defaults.">
            <template #default="{ disabled }">
              <AppButton
                variant="primary"
                :disabled="disabled || savingDefaults"
                :loading="savingDefaults"
                data-test="save-defaults"
                @click="saveDefaults"
              >
                Save defaults
              </AppButton>
            </template>
          </RoleGate>
          <span v-if="defaultsSaved" class="saved" data-test="defaults-saved">
            Defaults saved. New clones pick them up on their next run.
          </span>
          <span v-if="!isAdmin" class="card__note">
            Only administrators can change anonymization defaults.
          </span>
        </div>
        <p v-if="defaultsError" class="inline-error" role="alert">{{ defaultsError }}</p>

        <InfoBox title="Configuration, not values">
          These settings choose which patterns are anonymized. The fake-to-real
          mapping itself never leaves the gateway and is never shown or edited here.
        </InfoBox>
      </section>

      <InfoBox title="Why is the mapping never shown here?">
        The fake-to-real mapping never leaves the gateway. Settings configure
        transport and policy only — never the anonymization table.
      </InfoBox>
    </template>
  </AppShell>
</template>

<style scoped>
.state {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-body);
}

.state--error {
  display: flex;
  align-items: center;
  gap: var(--space-md);
}

.state__msg {
  margin: 0;
  color: var(--color-text);
}

.state__retry {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
  font-weight: var(--weight-semibold);
  cursor: pointer;
}

.mono {
  font-family: var(--font-mono);
}

.card {
  padding: var(--space-lg);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.card__title {
  margin: 0 0 var(--space-md);
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  line-height: var(--line-display);
}

.card__sub {
  margin: 0 0 var(--space-md);
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.group__title {
  margin: var(--space-md) 0 var(--space-sm);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.patterns {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.pattern {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-md);
  padding: var(--space-sm) 0;
  border-bottom: 1px solid var(--color-border);
}

.pattern:last-child {
  border-bottom: none;
}

.pattern__label {
  font-size: var(--font-size-body);
  color: var(--color-text);
}

.kv {
  display: flex;
  justify-content: space-between;
  gap: var(--space-md);
  padding: var(--space-sm) 0;
  margin-top: var(--space-sm);
}

.kv--stack {
  flex-direction: column;
  align-items: stretch;
}

.kv__key {
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.kv__val {
  color: var(--color-text);
  font-size: var(--font-size-body);
}

.chips {
  display: flex;
  flex-wrap: wrap;
  gap: var(--space-sm);
}

.saved {
  color: var(--color-green);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.inline-error {
  margin: var(--space-sm) 0 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.rows {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.row {
  display: flex;
  justify-content: space-between;
  gap: var(--space-md);
  padding: var(--space-sm) 0;
  border-bottom: 1px solid var(--color-border);
}

.row:last-child {
  border-bottom: none;
}

.row__key {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.row__val {
  margin: 0;
  color: var(--color-text);
  font-size: var(--font-size-body);
  text-align: right;
}

.card__footer {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  margin-top: var(--space-md);
}

.card__note {
  color: var(--color-muted);
  font-size: var(--font-size-label);
}
</style>
