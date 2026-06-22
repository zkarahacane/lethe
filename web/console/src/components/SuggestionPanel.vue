<script setup lang="ts">
// SuggestionPanel — the Inspect-engine "mapping suggestion review" surface,
// reviewable AT VOLUME (SUGG-05).
//
// Mounted inside the per-repo Mapping tab. ADMIN-ONLY: the entire panel renders
// only for an admin (useRole().isAdmin, the same effective-role gate the rest of
// MappingTab uses). A SuggestionCandidate.value is the REAL infra value, so this
// surface MUST never paint for a member — the v-if isAdmin gate is the first line
// of that defense (the server requireAdmin stays authoritative). The free-text
// value filter lives INSIDE that gate (T-28C-01).
//
// SUGG-05 surface (purely client-side over the existing inspect.v1 DTO fields —
// NO ProposalVersion bump, D-06):
//   - Candidates are GROUPED by category (Term / FQDN / Namespace / IP), each
//     group collapsible with a `{Category} · {N}` header and a select-all toggle.
//   - A FILTER BAR narrows the visible candidates: a segmented confidence
//     multi-select (Confident/Likely/Unclear → high/medium/low), a "Show only
//     unchecked" toggle, and a mono free-text value filter.
//   - LOW-SIGNAL surfacing: low-confidence entities arrive `checked:false`
//     (respected); confidenceTone maps low → 'warning' (amber "Unclear"); a
//     persistent count line states "{N} low-signal candidates unchecked by
//     default".
//   - PER-ROW approval (quick-260612-hyz FIX 3): each candidate row carries its
//     own toggle (candidate.checked ?? entity.checked); unchecking ONE row
//     leaves the entity's other rows approved; unchecking the LAST row
//     unselects the entity (freeze-gate coherence).
//   - BULK: "Check all shown" / "Uncheck all shown" operate over the currently
//     FILTERED set.
//   - FREEZE is a lightweight INLINE two-step confirm (NOT a DestructiveConfirm —
//     freezing is additive/reversible). The success span renders frozen / skipped
//     / refused.
//
// Flow:
//   1. Admin clicks "Suggest mapping" -> suggestMapping(repoId). Loading state.
//      A 502 renders the shared upstream-unavailable ErrorState (with Retry);
//      any other error is shown inline. (A 409 is not expected on suggest.)
//   2. Render grouped/filterable entities (see above).
//   3. "Approve & Freeze selected" -> inline confirm -> freezeMapping(repoId,
//      proposal) posting the proposal with the admin's toggles. On success: a
//      "{frozen} mappings frozen · {skipped} skipped · {refused} refused" summary
//      + emit('frozen') so MappingTab refreshes the masked list. A 409 conflict is
//      surfaced as a SANITIZED inline error (no raw value echoed).
//   4. Empty proposal -> an EmptyState. Zero filter result -> an EmptyState.

import { computed, ref } from 'vue'
import { ApiResponseError, freezeMapping, NetworkError, suggestMapping } from '@/api/client'
import type {
  FreezeResult,
  SuggestionConfidence,
  SuggestionEntity,
  SuggestionProposal,
} from '@/api/types'
import { useRole } from '@/composables/useRole'
import AppButton from '@/components/Button.vue'
import EmptyState from '@/components/EmptyState.vue'
import ErrorState from '@/components/ErrorState.vue'
import InfoBox from '@/components/InfoBox.vue'
import PillBadge from '@/components/PillBadge.vue'
import ToggleSwitch from '@/components/ToggleSwitch.vue'
import { ChevronDown, ChevronRight, Sparkles } from '@lucide/vue'

const props = defineProps<{ repoId: string }>()

// MappingTab listens for `frozen` to re-fetch the masked mapping list after a
// successful freeze (same refresh path as the rest of the tab).
const emit = defineEmits<{ (e: 'frozen'): void }>()

const { isAdmin } = useRole()

const proposal = ref<SuggestionProposal | null>(null)

const analyzing = ref(false)
// Full-page 502 condition (upstream unavailable) — drives the shared ErrorState.
const upstreamDown = ref(false)
// Inline (non-502) error for the suggest step.
const suggestError = ref('')

const freezing = ref(false)
const freezeError = ref('')
const freezeResult = ref<FreezeResult | null>(null)
// Inline two-step freeze confirm: false = step 1 ("Approve & Freeze selected"),
// true = step 2 (the count-summary button + ghost Cancel). NOT a modal.
const confirmingFreeze = ref(false)

const entities = computed<SuggestionEntity[]>(() => proposal.value?.entities ?? [])
const hasProposal = computed(() => proposal.value !== null)
const isEmpty = computed(() => hasProposal.value && entities.value.length === 0)

// --- Confidence ↔ tone / label (the locked SUGG-05 amendment) ----------------
// PillBadge tone per confidence tier: high = positive (green "Confident"),
// medium = warning (amber "Likely"), low = warning (amber "Unclear"). The locked
// Phase-28 change surfaces low-signal rows in amber — NOT neutral (UI-SPEC color
// table). No new token: reuses the existing positive/warning semantic bindings.
function confidenceTone(c: SuggestionConfidence): 'positive' | 'warning' | 'neutral' {
  if (c === 'high') return 'positive'
  if (c === 'medium') return 'warning'
  return 'warning'
}

// The segmented confidence-filter label per tier (high → Confident, etc.).
function confidenceLabel(c: SuggestionConfidence): string {
  if (c === 'high') return 'Confident'
  if (c === 'medium') return 'Likely'
  return 'Unclear'
}

// --- Filter state -------------------------------------------------------------
// All three confidence tiers visible by default; the free-text value filter and
// "Show only unchecked" both start permissive/off.
const CONFIDENCE_TIERS: SuggestionConfidence[] = ['high', 'medium', 'low']
const activeConfidence = ref<Record<SuggestionConfidence, boolean>>({
  high: true,
  medium: true,
  low: true,
})
const showOnlyUnchecked = ref(false)
const valueFilter = ref('')

function toggleConfidence(c: SuggestionConfidence): void {
  activeConfidence.value = { ...activeConfidence.value, [c]: !activeConfidence.value[c] }
}

// --- Grouping (client-side over candidate.category — no DTO change, D-06) -----
// Display-cased category labels for the four engine categories. Anything not in
// the map is title-cased on the fly so a new category still renders sanely.
const CATEGORY_LABELS: Record<string, string> = {
  term: 'Term',
  fqdn: 'FQDN',
  namespace: 'Namespace',
  ipv4: 'IP',
  ip: 'IP',
}

function categoryLabel(category: string): string {
  const key = category.toLowerCase()
  if (CATEGORY_LABELS[key] !== undefined) {
    return CATEGORY_LABELS[key]
  }
  return key.charAt(0).toUpperCase() + key.slice(1)
}

// A flattened, filterable view-row: an entity carrying ONE candidate, tagged with
// the candidate's category. Toggles operate on the CANDIDATE (per-row approval,
// quick-260612-hyz FIX 3): a row's check state is `candidate.checked ??
// entity.checked` (the server omits the candidate flag for unchecked entities —
// undefined inherits the entity decision), and the setter keeps the entity flag
// COHERENT (a checked candidate inside an unchecked entity would be silently
// skipped by the freeze loop — never leave that state behind). Grouping is
// purely a render concern.
interface ViewRow {
  entity: SuggestionEntity
  candidate: SuggestionEntity['candidates'][number]
}

// The effective per-row check state: the candidate-level flag when present,
// the entity-level decision otherwise (the Go tri-state mirror).
function rowChecked(row: ViewRow): boolean {
  return row.candidate.checked ?? row.entity.checked
}

// Effective check state of one candidate WITHIN its entity.
function candidateEffectivelyChecked(entity: SuggestionEntity, c: SuggestionEntity['candidates'][number]): boolean {
  return c.checked ?? entity.checked
}

// setRowChecked writes the candidate-level flag and keeps the entity flag
// coherent:
//   - checking a row checks its entity (the freeze entity gate fires first);
//   - unchecking the LAST effectively-checked row of an entity unchecks the
//     entity (a checked candidate under an unchecked entity would be silently
//     skipped — that state is never left behind).
function setRowChecked(row: ViewRow, value: boolean): void {
  row.candidate.checked = value
  if (value) {
    row.entity.checked = true
    return
  }
  const anyChecked = row.entity.candidates.some((c) => candidateEffectivelyChecked(row.entity, c))
  if (!anyChecked) {
    row.entity.checked = false
  }
}

const allRows = computed<ViewRow[]>(() =>
  entities.value.flatMap((entity) =>
    entity.candidates.map((candidate) => ({ entity, candidate })),
  ),
)

// The filtered set the bulk controls + zero-result EmptyState operate over.
const filteredRows = computed<ViewRow[]>(() => {
  const needle = valueFilter.value.trim().toLowerCase()
  return allRows.value.filter((row) => {
    if (!activeConfidence.value[row.entity.confidence]) {
      return false
    }
    if (showOnlyUnchecked.value && rowChecked(row)) {
      return false
    }
    if (needle !== '' && !row.candidate.value.toLowerCase().includes(needle)) {
      return false
    }
    return true
  })
})

interface CategoryGroup {
  category: string
  label: string
  rows: ViewRow[]
}

// Filtered rows grouped by category, in a stable display order (the four known
// categories first, then any others alphabetically).
const CATEGORY_ORDER = ['term', 'fqdn', 'namespace', 'ipv4', 'ip']
const groups = computed<CategoryGroup[]>(() => {
  const byCategory = new Map<string, ViewRow[]>()
  for (const row of filteredRows.value) {
    const key = row.candidate.category.toLowerCase()
    const bucket = byCategory.get(key)
    if (bucket) {
      bucket.push(row)
    } else {
      byCategory.set(key, [row])
    }
  }
  const keys = [...byCategory.keys()].sort((a, b) => {
    const ia = CATEGORY_ORDER.indexOf(a)
    const ib = CATEGORY_ORDER.indexOf(b)
    if (ia !== -1 && ib !== -1) return ia - ib
    if (ia !== -1) return -1
    if (ib !== -1) return 1
    return a.localeCompare(b)
  })
  return keys.map((key) => ({
    category: key,
    label: categoryLabel(key),
    rows: byCategory.get(key) ?? [],
  }))
})

const hasFilteredRows = computed(() => filteredRows.value.length > 0)

// Persistent low-signal count line: low-confidence ENTITIES that arrive unchecked.
const lowSignalCount = computed(
  () => entities.value.filter((e) => e.confidence === 'low' && !e.checked).length,
)

// --- Collapse state (per category, defaults expanded) -------------------------
const collapsed = ref<Record<string, boolean>>({})
function toggleCollapsed(category: string): void {
  collapsed.value = { ...collapsed.value, [category]: !collapsed.value[category] }
}
function isCollapsed(category: string): boolean {
  return collapsed.value[category] === true
}

// --- Select-all-in-group ------------------------------------------------------
// Reflects whether EVERY row in the (filtered) group is effectively checked
// (candidate-level state). Setting it routes through setRowChecked so BOTH the
// candidate flag and the entity-flag coherence rule apply to every row.
function groupAllChecked(group: CategoryGroup): boolean {
  return group.rows.length > 0 && group.rows.every((row) => rowChecked(row))
}
function setGroupChecked(group: CategoryGroup, value: boolean): void {
  for (const row of group.rows) {
    setRowChecked(row, value)
  }
}

// --- Bulk over the currently-filtered set -------------------------------------
function setAllShown(value: boolean): void {
  for (const row of filteredRows.value) {
    setRowChecked(row, value)
  }
}

// --- Freeze inline-confirm summary numbers ------------------------------------
// {N} mappings = entities with at least one effectively-checked candidate (the
// truthful freeze unit under per-row approval); {M} groups = distinct categories
// among those entities' effectively-checked candidates.
function entityEffectivelyChecked(e: SuggestionEntity): boolean {
  return e.checked && e.candidates.some((c) => candidateEffectivelyChecked(e, c))
}
const checkedEntityCount = computed(
  () => entities.value.filter((e) => entityEffectivelyChecked(e)).length,
)
const checkedGroupCount = computed(() => {
  const cats = new Set<string>()
  for (const entity of entities.value) {
    if (!entity.checked) continue
    for (const candidate of entity.candidates) {
      if (!candidateEffectivelyChecked(entity, candidate)) continue
      cats.add(candidate.category.toLowerCase())
    }
  }
  return cats.size
})

async function analyze(): Promise<void> {
  if (!isAdmin.value || analyzing.value) {
    return
  }
  analyzing.value = true
  upstreamDown.value = false
  suggestError.value = ''
  // A fresh analysis clears any prior freeze summary/error/confirm.
  freezeResult.value = null
  freezeError.value = ''
  confirmingFreeze.value = false
  try {
    proposal.value = await suggestMapping(props.repoId)
  } catch (err) {
    if (err instanceof ApiResponseError && err.status === 502) {
      // Upstream repo unreachable — render the shared full-page ErrorState.
      upstreamDown.value = true
    } else if (err instanceof ApiResponseError) {
      suggestError.value = err.message
    } else if (err instanceof NetworkError) {
      suggestError.value = err.message
    } else {
      suggestError.value = "Couldn't analyze this repository. Check your connection and retry."
    }
  } finally {
    analyzing.value = false
  }
}

// Step 1 of the inline confirm: arm the confirmation (does NOT freeze yet).
function requestFreeze(): void {
  if (!isAdmin.value || freezing.value || proposal.value === null) {
    return
  }
  freezeError.value = ''
  confirmingFreeze.value = true
}

function cancelFreeze(): void {
  confirmingFreeze.value = false
}

// Step 2 of the inline confirm: actually freeze.
async function confirmFreeze(): Promise<void> {
  if (!isAdmin.value || freezing.value || proposal.value === null) {
    return
  }
  freezing.value = true
  freezeError.value = ''
  freezeResult.value = null
  try {
    const result = await freezeMapping(props.repoId, proposal.value)
    freezeResult.value = result
    confirmingFreeze.value = false
    // Refresh the masked mapping list — the newly frozen entries now exist.
    emit('frozen')
  } catch (err) {
    confirmingFreeze.value = false
    if (err instanceof ApiResponseError && err.status === 409) {
      // SANITIZED conflict copy — never echo a raw value from the response.
      freezeError.value =
        'Some selected values are already mapped to a different fake. Re-analyze and review before freezing.'
    } else if (err instanceof ApiResponseError) {
      freezeError.value = err.message
    } else if (err instanceof NetworkError) {
      freezeError.value = err.message
    } else {
      freezeError.value = "Couldn't freeze the selected mappings. Check your connection and retry."
    }
  } finally {
    freezing.value = false
  }
}
</script>

<template>
  <!-- ADMIN-ONLY surface: never render for a member (value is a real original). -->
  <section
    v-if="isAdmin"
    class="card suggest"
    aria-labelledby="suggest-title"
    data-test="suggest-panel"
  >
    <div class="suggest__head">
      <h2 id="suggest-title" class="card__title">Suggestions</h2>
      <PillBadge tone="mgmt">admin only</PillBadge>
    </div>
    <InfoBox title="What is this?">
      Analyze this repository to propose real → fake mappings. Review the
      suggestions, keep the ones you trust, then freeze them into the mapping
      table. Real values shown here never leave the gateway.
    </InfoBox>

    <div class="card__footer">
      <AppButton
        variant="primary"
        :disabled="analyzing"
        :loading="analyzing"
        data-test="suggest-analyze"
        @click="analyze"
      >
        <Sparkles :size="16" aria-hidden="true" />
        <span>{{ hasProposal ? 'Re-analyze repo' : 'Suggest mapping' }}</span>
      </AppButton>
      <span class="muted">Nothing is frozen until you approve below.</span>
    </div>

    <!-- 502: shared upstream-unavailable full-page state + Retry. -->
    <ErrorState v-if="upstreamDown" :status="502" :on-retry="analyze" data-test="suggest-upstream" />

    <!-- Other suggest errors: inline. -->
    <p v-else-if="suggestError" class="inline-error" role="alert" data-test="suggest-error">
      {{ suggestError }}
    </p>

    <!-- Empty proposal. -->
    <EmptyState
      v-else-if="isEmpty"
      title="No new entities suggested"
      body="No new entities were suggested for this repository."
      data-test="suggest-empty"
    />

    <!-- Proposal: filter bar + grouped candidates + bulk + inline-confirm freeze. -->
    <template v-else-if="hasProposal">
      <!-- Filter bar (admin-only — the whole panel is v-if=isAdmin). -->
      <div class="filterbar" data-test="suggest-filterbar">
        <div class="filterbar__group" role="group" aria-label="Filter by confidence">
          <button
            v-for="tier in CONFIDENCE_TIERS"
            :key="tier"
            type="button"
            class="segment"
            :class="{ 'segment--on': activeConfidence[tier] }"
            :aria-pressed="activeConfidence[tier]"
            :data-test="`suggest-filter-confidence-${tier}`"
            @click="toggleConfidence(tier)"
          >
            {{ confidenceLabel(tier) }}
          </button>
        </div>
        <ToggleSwitch
          v-model="showOnlyUnchecked"
          label="Show only unchecked"
          data-test="suggest-filter-unchecked"
        />
        <span class="filterbar__only muted">Show only unchecked</span>
        <input
          v-model="valueFilter"
          type="text"
          class="filterbar__value mono"
          placeholder="Filter by value…"
          spellcheck="false"
          autocomplete="off"
          aria-label="Filter by value"
          data-test="suggest-filter-value"
        />
      </div>

      <!-- Persistent low-signal count line (shown when N > 0). -->
      <p
        v-if="lowSignalCount > 0"
        class="lowsignal muted"
        data-test="suggest-lowsignal"
      >
        {{ lowSignalCount }} low-signal candidates unchecked by default
      </p>

      <!-- Bulk controls operate over the currently-filtered set. -->
      <div class="bulk" data-test="suggest-bulk">
        <AppButton
          variant="secondary"
          :disabled="!hasFilteredRows"
          data-test="suggest-bulk-check"
          @click="setAllShown(true)"
        >
          Check all shown
        </AppButton>
        <AppButton
          variant="secondary"
          :disabled="!hasFilteredRows"
          data-test="suggest-bulk-uncheck"
          @click="setAllShown(false)"
        >
          Uncheck all shown
        </AppButton>
      </div>

      <!-- Zero filter result. -->
      <EmptyState
        v-if="!hasFilteredRows"
        title="No candidates match these filters"
        body="Clear or widen the filters to see more candidates."
        data-test="suggest-filter-empty"
      />

      <!-- Grouped candidates (by category). -->
      <div v-else class="groups" data-test="suggest-groups">
        <section
          v-for="group in groups"
          :key="group.category"
          class="group"
          data-test="suggest-group"
        >
          <div class="group__head" data-test="suggest-group-head">
            <button
              type="button"
              class="group__toggle"
              :aria-expanded="!isCollapsed(group.category)"
              :data-test="`suggest-group-collapse-${group.category}`"
              @click="toggleCollapsed(group.category)"
            >
              <ChevronDown v-if="!isCollapsed(group.category)" :size="16" aria-hidden="true" />
              <ChevronRight v-else :size="16" aria-hidden="true" />
              <PillBadge tone="neutral"><span class="mono">{{ group.category }}</span></PillBadge>
              <span class="group__count" data-test="suggest-group-count">
                {{ group.label }} · {{ group.rows.length }}
              </span>
            </button>
            <ToggleSwitch
              :model-value="groupAllChecked(group)"
              :label="`Select all ${group.label}`"
              :data-test="`suggest-group-selectall-${group.category}`"
              @update:model-value="(v: boolean) => setGroupChecked(group, v)"
            />
          </div>

          <ul v-if="!isCollapsed(group.category)" class="candidates" data-test="suggest-candidates">
            <li
              v-for="row in group.rows"
              :key="`${row.entity.id}::${row.candidate.value}`"
              class="candidate"
              data-test="suggest-candidate"
            >
              <div class="candidate__lead">
                <ToggleSwitch
                  :model-value="rowChecked(row)"
                  :label="`Approve ${row.candidate.suggestion.fake}`"
                  data-test="suggest-entity-toggle"
                  @update:model-value="(v: boolean) => setRowChecked(row, v)"
                />
                <div class="candidate__map">
                  <span class="mono candidate__value" data-test="suggest-candidate-value">
                    {{ row.candidate.value }}
                  </span>
                  <span class="candidate__arrow" aria-hidden="true">→</span>
                  <span class="mono candidate__fake" data-test="suggest-candidate-fake">
                    {{ row.candidate.suggestion.fake }}
                  </span>
                </div>
              </div>
              <div class="candidate__meta">
                <PillBadge :tone="confidenceTone(row.entity.confidence)" data-test="suggest-entity-confidence">
                  {{ confidenceLabel(row.entity.confidence) }}
                </PillBadge>
                <span class="muted">freq {{ row.candidate.frequency }}</span>
                <span class="muted">files {{ row.candidate.file_spread }}</span>
              </div>
            </li>
          </ul>
        </section>
      </div>

      <!-- Freeze: inline two-step confirm (NOT a DestructiveConfirm). -->
      <div class="card__footer">
        <template v-if="!confirmingFreeze">
          <AppButton
            variant="positive"
            :disabled="freezing || checkedEntityCount === 0"
            data-test="suggest-freeze"
            @click="requestFreeze"
          >
            Approve &amp; Freeze selected
          </AppButton>
        </template>
        <template v-else>
          <AppButton
            variant="positive"
            :disabled="freezing"
            :loading="freezing"
            data-test="suggest-freeze-confirm"
            @click="confirmFreeze"
          >
            Freeze {{ checkedEntityCount }} mappings across {{ checkedGroupCount }} groups?
          </AppButton>
          <AppButton
            variant="ghost"
            :disabled="freezing"
            data-test="suggest-freeze-cancel"
            @click="cancelFreeze"
          >
            Cancel
          </AppButton>
        </template>
        <span v-if="freezeResult" class="success" role="status" data-test="suggest-freeze-summary">
          {{ freezeResult.frozen }} mappings frozen
          <template v-if="freezeResult.skipped > 0"> · {{ freezeResult.skipped }} skipped</template>
          <template v-if="freezeResult.refused > 0"> · {{ freezeResult.refused }} refused</template>
        </span>
      </div>
      <p v-if="freezeError" class="inline-error" role="alert" data-test="suggest-freeze-error">
        {{ freezeError }}
      </p>
    </template>
  </section>
</template>

<style scoped>
.suggest {
  display: flex;
  flex-direction: column;
  gap: var(--space-md);
}

.suggest__head {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  flex-wrap: wrap;
}

.card {
  padding: var(--space-lg);
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.card__title {
  margin: 0;
  font-size: var(--font-size-display);
  font-weight: var(--weight-semibold);
  line-height: var(--line-display);
}

.card__footer {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  flex-wrap: wrap;
  margin-top: var(--space-sm);
}

.mono {
  font-family: var(--font-mono);
}

.muted {
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

/* --- Filter bar ----------------------------------------------------------- */
.filterbar {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  flex-wrap: wrap;
  padding: var(--space-sm) 0;
  border-top: 1px solid var(--color-border);
  border-bottom: 1px solid var(--color-border);
}

.filterbar__group {
  display: inline-flex;
  border: 1px solid var(--color-border);
  border-radius: 8px;
  overflow: hidden;
}

.segment {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  color: var(--color-muted);
  border: none;
  border-right: 1px solid var(--color-border);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  cursor: pointer;
}

.segment:last-child {
  border-right: none;
}

.segment--on {
  background: var(--color-surface);
  color: var(--color-text);
}

.filterbar__only {
  /* The ToggleSwitch already carries the aria-label; this is the visible label. */
  margin-left: calc(-1 * var(--space-sm));
}

.filterbar__value {
  min-height: var(--hit-target);
  flex: 1 1 12rem;
  padding: 0 var(--space-sm);
  background: var(--color-bg);
  color: var(--color-text);
  border: 1px solid var(--color-border);
  border-radius: 8px;
  font-size: var(--font-size-label);
}

.lowsignal {
  margin: 0;
}

/* --- Bulk ----------------------------------------------------------------- */
.bulk {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  flex-wrap: wrap;
}

/* --- Groups --------------------------------------------------------------- */
.groups {
  display: flex;
  flex-direction: column;
  gap: var(--space-md);
}

.group {
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.group__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-sm);
  flex-wrap: wrap;
  padding: var(--space-sm) var(--space-md);
}

.group__toggle {
  display: inline-flex;
  align-items: center;
  gap: var(--space-sm);
  min-height: var(--hit-target);
  background: transparent;
  border: none;
  color: var(--color-text);
  cursor: pointer;
}

.group__count {
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.candidates {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
  margin: 0;
  padding: 0 var(--space-md) var(--space-md);
  list-style: none;
}

.candidate {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-md);
  flex-wrap: wrap;
  padding: var(--space-sm) 0;
  border-top: 1px solid var(--color-border);
}

.candidate__lead {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  flex-wrap: wrap;
}

.candidate__map {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  flex-wrap: wrap;
  font-size: var(--font-size-label);
}

.candidate__value {
  color: var(--color-text);
}

.candidate__arrow {
  color: var(--color-muted);
}

.candidate__fake {
  color: var(--color-green);
}

.candidate__meta {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  flex-wrap: wrap;
}

.success {
  color: var(--color-green);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.inline-error {
  margin: var(--space-xs) 0 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}
</style>
