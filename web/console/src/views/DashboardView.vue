<script setup lang="ts">
// DashboardView (UI-01, D-05).
//
// Live stat cards from GET /api/v1/stats (repos / members / active tokens /
// grants). The recent-activity feed (D-05 backfill) is wired to the Phase 16 audit
// store via a SECOND, INDEPENDENT fetch GET /api/v1/audit?limit=8: a feed failure
// sets a feed-local error and NEVER blanks the stat cards (UI-SPEC §4). When the
// feed is non-empty it renders a compact list (NOT the full Table) with the SAME
// plane/verdict vocabulary as AuditView; when empty it keeps the honest EmptyState
// (never fabricated rows). The "View all activity →" link to /audit is admin-only
// (the audit screen is admin-only, Decision 2). All colors/spacing/fonts via tokens.

import { onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { get, NetworkError } from '@/api/client'
import type { AuditEventDTO, AuditResult, StatsDTO } from '@/api/types'
import { useRole } from '@/composables/useRole'
import AppShell from '@/components/AppShell.vue'
import EmptyState from '@/components/EmptyState.vue'
import PillBadge from '@/components/PillBadge.vue'

const { isAdmin } = useRole()

const stats = ref<StatsDTO | null>(null)
const loading = ref(true)
const errorMessage = ref('')

// Recent-activity feed — INDEPENDENT of the stats fetch (UI-SPEC §4). A feed error
// degrades only the card; it must not touch stats / errorMessage.
const feed = ref<AuditEventDTO[]>([])
const feedError = ref('')

async function load(): Promise<void> {
  loading.value = true
  errorMessage.value = ''
  try {
    stats.value = await get<StatsDTO>('/api/v1/stats')
  } catch (err) {
    // AuthError is handled by the client interceptor (bounce to sign-in); only
    // network/5xx and other failures surface here.
    if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    loading.value = false
  }
}

// Fetched separately so a feed failure can never blank the stat cards (UI-SPEC §4).
async function loadFeed(): Promise<void> {
  feedError.value = ''
  try {
    feed.value = await get<AuditEventDTO[]>('/api/v1/audit?limit=8')
  } catch {
    // Degrade only the card — DO NOT assign to stats or errorMessage.
    feedError.value = "Couldn't load recent activity."
  }
}

function verdictTone(result: AuditResult): 'positive' | 'negative' | 'warning' {
  if (result === 'ok') return 'positive'
  if (result === 'denied') return 'negative'
  return 'warning' // unauthorized
}

function formatTimestamp(iso: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

onMounted(() => {
  void load()
  void loadFeed()
})
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="dashboard"
    heading="Dashboard"
    subtitle="Overview of this Organization's repositories, members, and tokens."
  >
    <p v-if="loading" class="state" role="status">Loading…</p>

    <div v-else-if="errorMessage" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <template v-else-if="stats">
      <section class="cards" aria-label="Organization metrics" data-test="stat-cards">
        <article class="stat">
          <p class="stat__label">Repositories</p>
          <p class="stat__value">{{ stats.repos }}</p>
        </article>
        <article class="stat">
          <p class="stat__label">Members</p>
          <p class="stat__value">{{ stats.users }}</p>
        </article>
        <article class="stat">
          <p class="stat__label">Active tokens</p>
          <p class="stat__value">{{ stats.active_tokens }}</p>
          <p v-if="stats.expired_tokens > 0" class="stat__sub">
            {{ stats.expired_tokens }} expired
          </p>
        </article>
        <article class="stat">
          <p class="stat__label">Grants</p>
          <p class="stat__value">{{ stats.grants.read + stats.grants.write }}</p>
          <p class="stat__sub">{{ stats.grants.read }} read · {{ stats.grants.write }} write</p>
        </article>
      </section>

      <!-- Recent activity (D-05 backfill). Wired to GET /api/v1/audit?limit=8 via
           an INDEPENDENT fetch — a feed failure degrades only this card and never
           blanks the stat cards above (UI-SPEC §4). Honest EmptyState for zero
           events; never fabricated rows. -->
      <section class="card" aria-labelledby="activity-title">
        <h2 id="activity-title" class="card__title">Recent activity</h2>

        <p v-if="feedError" class="feed__error" role="alert">{{ feedError }}</p>

        <ul v-if="feed.length > 0" class="feed">
          <li v-for="event in feed" :key="event.id" class="feed__row">
            <span class="feed__time">{{ formatTimestamp(event.created_at) }}</span>
            <PillBadge :tone="event.plane === 'mgmt' ? 'mgmt' : 'neutral'">
              <span class="mono">{{ event.plane }}</span>
            </PillBadge>
            <span class="feed__action mono">{{ event.action }}</span>
            <span class="feed__resource mono">{{ event.resource }}</span>
            <PillBadge :tone="verdictTone(event.result)">{{ event.result }}</PillBadge>
          </li>
        </ul>

        <EmptyState
          v-else-if="!feedError"
          title="No activity yet"
          body="Events appear here as members and the gateway act on this Organization."
        />

        <p v-if="isAdmin" class="feed__viewall">
          <RouterLink class="feed__link" to="/audit">View all activity →</RouterLink>
        </p>
      </section>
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

.cards {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
  gap: var(--space-md);
}

.stat {
  padding: var(--space-lg);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.stat__label {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  text-transform: uppercase;
  letter-spacing: 0.04em;
}

.stat__value {
  margin: var(--space-sm) 0 0;
  color: var(--color-text);
  font-size: var(--font-size-h1);
  font-weight: var(--weight-semibold);
  line-height: var(--line-h1);
}

.stat__sub {
  margin: var(--space-xs) 0 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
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

.mono {
  font-family: var(--font-mono);
}

.feed__error {
  margin: 0 0 var(--space-md);
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.feed {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
}

.feed__row {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  padding: var(--space-sm) 0;
  border-bottom: 1px solid var(--color-border);
  font-size: var(--font-size-body);
  min-height: var(--hit-target);
}

.feed__row:last-child {
  border-bottom: none;
}

.feed__time {
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  white-space: nowrap;
}

.feed__action {
  color: var(--color-text);
}

/* Resource is secondary metadata — muted, truncates on overflow. */
.feed__resource {
  flex: 1 1 auto;
  min-width: 0;
  color: var(--color-muted);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.feed__viewall {
  margin: var(--space-md) 0 0;
  text-align: right;
}

.feed__link {
  color: var(--color-blue);
  text-decoration: none;
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.feed__link:hover {
  text-decoration: underline;
}
</style>
