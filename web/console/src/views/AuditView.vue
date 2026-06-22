<script setup lang="ts">
// AuditView (UI-07, D-15/D-16/D-17/D-18) — the audit log screen.
//
// Admin-only in practice (16-UI-SPEC Decision 2): the SERVER tenant+role gate is
// authoritative; a member who deep-links here sees the server's denial surfaced as
// the inline error. Read-only — no #action primary slot.
//
// Filtering is SERVER-side (D-15/D-18 — the store is paginated): every filter
// change re-fetches GET /api/v1/audit with the active query params and the cursor
// reset. NOT client-side Array.filter. Pagination is a created_at cursor (?before=,
// D-18): a full page shows "Load more", which appends the next page passing the
// last row's created_at as ?before=. Export (CSV/JSON) is a direct AUTHENTICATED
// browser GET (D-16) — it does NOT go through the JSON typed client; the PAT comes
// from the auth-store closure (getToken()), never web storage. All styling is
// tokens-only; the plane chip uses the sanctioned mgmt tone (violet) vs neutral git.

import { onMounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { ApiResponseError, get, NetworkError } from '@/api/client'
import type { AuditEventDTO, AuditResult } from '@/api/types'
import { useAuthStore } from '@/stores/auth'
import AppShell from '@/components/AppShell.vue'
import AppButton from '@/components/Button.vue'
import EmptyState from '@/components/EmptyState.vue'
import PillBadge from '@/components/PillBadge.vue'
import Table from '@/components/Table.vue'

const PAGE_LIMIT = 25

const columns = [
  { key: 'created_at', label: 'Timestamp' },
  { key: 'plane', label: 'Plane' },
  { key: 'actor', label: 'Actor' },
  { key: 'action', label: 'Action' },
  { key: 'resource', label: 'Resource' },
  { key: 'result', label: 'Result' },
]

// Server-side filter refs (D-15). Each change re-fetches with the cursor reset.
const actor = ref('')
const action = ref('')
const repo = ref('')
const from = ref('') // <input type="date"> value: yyyy-mm-dd
const to = ref('')

const events = ref<AuditEventDTO[]>([])
const loading = ref(true)
const loadingMore = ref(false)
const errorMessage = ref('')
const hasMore = ref(false)
// The created_at cursor for the next page (the last row's created_at). Empty when
// the list is reset; passed as ?before= on "Load more" (D-18).
const cursor = ref('')

const auth = useAuthStore()

// Has the operator narrowed the view? Drives the no-events vs zero-results copy.
function anyFilterSet(): boolean {
  return (
    actor.value.trim() !== '' ||
    action.value.trim() !== '' ||
    repo.value.trim() !== '' ||
    from.value !== '' ||
    to.value !== ''
  )
}

// A yyyy-mm-dd date input -> an RFC3339 instant. `from` anchors the start of the
// day; `to` anchors the end of the day so the whole `to` day is inclusive.
function dateToRFC3339(value: string, endOfDay: boolean): string {
  const time = endOfDay ? 'T23:59:59.999Z' : 'T00:00:00.000Z'
  return value + time
}

// Build the GET /api/v1/audit query string from the active filters. When a
// pagination cursor is supplied it overrides the `to`-derived before bound (the
// next page is always older than both). `from` maps to ?after=.
function buildQuery(beforeCursor: string): string {
  const params = new URLSearchParams()
  if (actor.value.trim() !== '') params.set('actor', actor.value.trim())
  if (action.value.trim() !== '') params.set('action', action.value.trim())
  if (repo.value.trim() !== '') params.set('repo', repo.value.trim())
  if (from.value !== '') params.set('after', dateToRFC3339(from.value, false))
  if (beforeCursor !== '') {
    params.set('before', beforeCursor)
  } else if (to.value !== '') {
    params.set('before', dateToRFC3339(to.value, true))
  }
  params.set('limit', String(PAGE_LIMIT))
  return params.toString()
}

function setError(err: unknown): void {
  // WR-06 branch order: ApiResponseError -> NetworkError -> generic.
  if (err instanceof ApiResponseError) {
    errorMessage.value = err.message
  } else if (err instanceof NetworkError) {
    errorMessage.value = err.message
  } else {
    errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
  }
}

// reset=true clears events + cursor (a fresh filtered fetch); reset=false appends
// the next cursor page (Load more).
async function load(reset = true): Promise<void> {
  if (reset) {
    loading.value = true
    cursor.value = ''
  } else {
    loadingMore.value = true
  }
  errorMessage.value = ''
  try {
    const query = buildQuery(reset ? '' : cursor.value)
    const page = await get<AuditEventDTO[]>('/api/v1/audit?' + query)
    if (reset) {
      events.value = page
    } else {
      events.value = events.value.concat(page)
    }
    hasMore.value = page.length === PAGE_LIMIT
    if (page.length > 0) {
      cursor.value = page[page.length - 1].created_at
    }
  } catch (err) {
    setError(err)
  } finally {
    loading.value = false
    loadingMore.value = false
  }
}

// A filter change re-fetches from the server with the cursor reset (server-side,
// never Array.filter).
function onFilterChange(): void {
  void load(true)
}

function loadMore(): void {
  void load(false)
}

function verdictTone(result: AuditResult): 'positive' | 'negative' | 'warning' {
  if (result === 'ok') return 'positive'
  if (result === 'denied') return 'negative'
  return 'warning' // unauthorized
}

// Null/blank-tolerant locale datetime; never the epoch.
function formatTimestamp(iso: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

// Authenticated direct-browser GET of the export, carrying the SAME active filters
// (so the file matches the on-screen view). NOT the typed JSON client (D-16): the
// download must be a raw fetch so the response is a Blob. Authentication rides on
// `credentials: 'same-origin'` (the httpOnly session cookie — 19-06); the optional
// Bearer header is omitted on the console session path (getToken() returns null) and
// kept only for a PAT caller. The export is a GET (safe method) so it is CSRF-exempt.
async function download(format: 'csv' | 'json'): Promise<void> {
  if (events.value.length === 0) return
  // format leads; the active filters follow so the export matches the on-screen
  // view. The pagination cursor is intentionally NOT applied (export the whole
  // filtered set, not the current page).
  const params = new URLSearchParams()
  params.set('format', format)
  const filters = new URLSearchParams(buildQuery(''))
  for (const [k, v] of filters) {
    if (k !== 'limit') params.set(k, v)
  }
  const url = '/api/v1/audit/export?' + params.toString()
  const token = auth.getToken()
  const headers: Record<string, string> = {}
  if (token !== null) headers.Authorization = 'Bearer ' + token
  try {
    const res = await fetch(url, { headers, credentials: 'same-origin' })
    if (!res.ok) {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
      return
    }
    const blob = await res.blob()
    const objectURL = URL.createObjectURL(blob)
    const anchor = document.createElement('a')
    anchor.href = objectURL
    anchor.download = format === 'csv' ? 'audit.csv' : 'audit.json'
    document.body.appendChild(anchor)
    anchor.click()
    anchor.remove()
    URL.revokeObjectURL(objectURL)
  } catch {
    errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
  }
}

// Seed the action filter from the route query (?action=…) so deep links like the
// Push-review tab's "View in audit log" → /audit?action=git.push.held arrive
// pre-filtered (PUSH-03 affordance). The value only ever feeds the server-side
// filter param via buildQuery's URLSearchParams (never interpolated raw).
const route = useRoute()

onMounted(() => {
  const seeded = route.query.action
  if (typeof seeded === 'string' && seeded.trim() !== '') {
    action.value = seeded.trim()
  }
  void load(true)
})
</script>

<template>
  <AppShell
    section="Organization"
    breadcrumb="audit"
    heading="Audit log"
    subtitle="Every management and git-plane event in this Organization."
  >
    <p v-if="loading" class="state" role="status">Loading…</p>

    <div v-else-if="errorMessage && events.length === 0" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load(true)">Retry</button>
    </div>

    <template v-else>
      <p v-if="errorMessage" class="inline-error" role="alert">{{ errorMessage }}</p>

      <div class="toolbar">
        <div class="toolbar__filters">
          <input
            v-model="actor"
            class="toolbar__filter"
            type="search"
            placeholder="Filter by actor…"
            aria-label="Filter by actor"
            @input="onFilterChange"
          />
          <input
            v-model="action"
            class="toolbar__filter"
            type="search"
            placeholder="Filter by action…"
            aria-label="Filter by action"
            @input="onFilterChange"
          />
          <input
            v-model="repo"
            class="toolbar__filter"
            type="search"
            placeholder="Filter by repository…"
            aria-label="Filter by repository"
            @input="onFilterChange"
          />
          <input
            v-model="from"
            class="toolbar__date"
            type="date"
            aria-label="From date"
            @change="onFilterChange"
          />
          <input
            v-model="to"
            class="toolbar__date"
            type="date"
            aria-label="To date"
            @change="onFilterChange"
          />
        </div>

        <div class="toolbar__right">
          <span class="toolbar__count">{{ events.length }} shown</span>
          <AppButton
            variant="secondary"
            data-test="export-csv"
            :disabled="events.length === 0"
            @click="download('csv')"
          >
            Export CSV
          </AppButton>
          <AppButton
            variant="secondary"
            data-test="export-json"
            :disabled="events.length === 0"
            @click="download('json')"
          >
            Export JSON
          </AppButton>
        </div>
      </div>

      <Table :columns="columns" :items="events">
        <template #empty>
          <!-- Distinguish the no-events case from the zero-results-from-a-filter
               case with the verbatim UI-SPEC copy (D-17, §Copywriting Contract). -->
          <EmptyState
            v-if="anyFilterSet()"
            title="No matching events"
            body="No events match these filters. Clear or widen them to see more."
          />
          <EmptyState
            v-else
            title="No activity yet"
            body="Events appear here as members and the gateway act on this Organization."
          />
        </template>
        <template #row="{ item }">
          <td class="cell">{{ formatTimestamp(item.created_at) }}</td>
          <td class="cell">
            <PillBadge
              data-test="plane-chip"
              :tone="item.plane === 'mgmt' ? 'mgmt' : 'neutral'"
            >
              <span class="mono">{{ item.plane }}</span>
            </PillBadge>
          </td>
          <td class="cell mono">{{ item.actor }}</td>
          <td class="cell mono">{{ item.action }}</td>
          <td class="cell mono">{{ item.resource }}</td>
          <td class="cell">
            <PillBadge data-test="verdict-chip" :tone="verdictTone(item.result)">
              {{ item.result }}
            </PillBadge>
          </td>
        </template>
      </Table>

      <div v-if="hasMore" class="loadmore">
        <AppButton
          variant="secondary"
          data-test="load-more"
          :loading="loadingMore"
          @click="loadMore"
        >
          Load more
        </AppButton>
      </div>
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

.inline-error {
  margin: 0 0 var(--space-md);
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.mono {
  font-family: var(--font-mono);
}

.toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: var(--space-md);
  margin-bottom: var(--space-md);
}

.toolbar__filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--space-md);
}

.toolbar__filter {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
}

.toolbar__date {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: var(--font-size-body);
}

.toolbar__filter:focus,
.toolbar__date:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.toolbar__right {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
}

.toolbar__count {
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  white-space: nowrap;
}

.cell {
  padding: var(--space-sm) var(--space-md);
  vertical-align: middle;
}

.loadmore {
  margin-top: var(--space-md);
}
</style>
