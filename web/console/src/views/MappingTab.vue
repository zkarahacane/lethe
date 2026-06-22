<script setup lang="ts">
// MappingTab (UI-03/UI-15, D-10) — the Mapping panel of RepoDetailView.
//
// Composes the FROZEN Phase-14 design system into the per-repo anonymization
// surface: per-pattern ToggleSwitches, scope + allowlist chips, the "Using
// Organization defaults" inheritance indicator (driven by the API `inherited`
// flag = config-row presence, SC#1/D-02), substitution stats, the MASKED mapping
// list with an admin-only per-row reveal, and the dry-run preview box.
//
// SECURITY (UI-15/SC#4): every Original cell renders `••••••••` on first paint for
// ALL roles — MappingEntryDTO carries no `original`. An admin-only Eye reveal
// (RoleGate hide) calls POST .../reveal and swaps in the single original for THAT
// row only, into a component-LOCAL ref — never Pinia / web-storage / a cookie. The
// reveal is audit-logged server-side as `mapping.reveal`. Members never see the
// reveal control. Mutations (toggles/allowlist/Save/dry-run) are admin-gated via
// RoleGate; the server requireAdmin is the authoritative gate (defense in depth).

import { computed, onMounted, ref } from 'vue'
import { ApiResponseError, get, NetworkError, post, previewRepoMapping, put } from '@/api/client'
import type {
  MappingConfigDTO,
  MappingEntryDTO,
  MappingPreviewMatch,
  MappingPreviewResponse,
  MappingStatsDTO,
  RepoPreviewFile,
  RepoPreviewResult,
  RevealMappingResponse,
} from '@/api/types'
import { useRole } from '@/composables/useRole'
import AddMappingForm from '@/components/AddMappingForm.vue'
import AppButton from '@/components/Button.vue'
import AllowlistEditor from '@/components/AllowlistEditor.vue'
import EmptyState from '@/components/EmptyState.vue'
import ErrorState from '@/components/ErrorState.vue'
import InfoBox from '@/components/InfoBox.vue'
import LetheignoreEditor from '@/components/LetheignoreEditor.vue'
import PillBadge from '@/components/PillBadge.vue'
import RoleGate from '@/components/RoleGate.vue'
import SuggestionPanel from '@/components/SuggestionPanel.vue'
import Table from '@/components/Table.vue'
import ToggleSwitch from '@/components/ToggleSwitch.vue'
import { ChevronDown, ChevronRight, Eye } from '@lucide/vue'

const props = defineProps<{ repoId: string }>()

const { isAdmin } = useRole()

// The four engine pattern categories (mono labels), in display order.
const PATTERNS = ['fqdn', 'ipv4', 'namespace', 'hostname'] as const

const config = ref<MappingConfigDTO | null>(null)
const stats = ref<MappingStatsDTO | null>(null)
const entries = ref<MappingEntryDTO[]>([])

const loading = ref(true)
const errorMessage = ref('')

// Local per-pattern enabled state (on = NOT in disabled_categories). Edited by the
// toggles; serialized back to disabled_categories on Save.
const enabled = ref<Record<string, boolean>>({})
const allowlist = ref<string[]>([])

// Per-row revealed originals, keyed by entry id — component-LOCAL ONLY (never
// Pinia / web-storage / a cookie, T-17-14).
const revealed = ref<Record<string, string>>({})
const revealPending = ref<Record<string, boolean>>({})
const revealError = ref<Record<string, boolean>>({})

const saving = ref(false)
const saveError = ref('')

const mappingColumns = [
  { key: 'category', label: 'Category' },
  { key: 'original', label: 'Original' },
  { key: 'anonymized', label: 'Anonymized' },
]
const statColumns = [
  { key: 'pattern', label: 'Pattern' },
  { key: 'count', label: 'Count' },
]

const inherited = computed(() => config.value?.inherited ?? true)

const statRows = computed(() =>
  PATTERNS.map((p) => ({ pattern: p, count: stats.value?.counts[p] ?? 0 })),
)
const hasStats = computed(() => stats.value !== null)

// Dry-run preview state (Task 3 fills the box; the response model lives here).
const snippet = ref('')
const previewing = ref(false)
const preview = ref<MappingPreviewResponse | null>(null)
const previewError = ref('')

const snippetLineCount = computed(() =>
  snippet.value === '' ? 0 : snippet.value.split('\n').length,
)
const tooManyLines = computed(() => snippetLineCount.value > 50)

function formatDate(iso: string | null): string {
  if (iso === null) {
    return 'Never'
  }
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

function hydrateFromConfig(c: MappingConfigDTO): void {
  const next: Record<string, boolean> = {}
  for (const p of PATTERNS) {
    next[p] = !c.disabled_categories.includes(p)
  }
  enabled.value = next
  allowlist.value = [...c.allowlist]
}

async function load(): Promise<void> {
  loading.value = true
  errorMessage.value = ''
  const id = props.repoId
  try {
    const [c, s, e] = await Promise.all([
      get<MappingConfigDTO>('/api/v1/repos/' + encodeURIComponent(id) + '/mapping/config'),
      // Stats may not exist yet (repo never cloned) — tolerate a 404 -> null.
      get<MappingStatsDTO>('/api/v1/repos/' + encodeURIComponent(id) + '/mapping/stats').catch(
        (err) => {
          if (err instanceof ApiResponseError && err.status === 404) return null
          throw err
        },
      ),
      get<MappingEntryDTO[]>('/api/v1/repos/' + encodeURIComponent(id) + '/mappings'),
    ])
    config.value = c
    stats.value = s
    entries.value = e
    hydrateFromConfig(c)
  } catch (err) {
    if (err instanceof ApiResponseError) {
      errorMessage.value = err.message
    } else if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    loading.value = false
  }
}

// Refresh ONLY the masked mapping list + stats — used after a freeze, which
// adds new bijection rows. Deliberately does NOT re-fetch config so it never
// clobbers unsaved Anonymization toggle/allowlist edits. Best-effort: a failure
// leaves the prior list in place (the freeze itself already succeeded).
async function reloadEntries(): Promise<void> {
  const id = props.repoId
  try {
    const [e, s] = await Promise.all([
      get<MappingEntryDTO[]>('/api/v1/repos/' + encodeURIComponent(id) + '/mappings'),
      get<MappingStatsDTO>('/api/v1/repos/' + encodeURIComponent(id) + '/mapping/stats').catch(
        (err) => {
          if (err instanceof ApiResponseError && err.status === 404) return null
          throw err
        },
      ),
    ])
    entries.value = e
    stats.value = s
    // A freshly frozen list invalidates any previously revealed originals.
    revealed.value = {}
  } catch {
    // Keep the existing list; the freeze summary already confirmed success.
  }
}

function originalFor(entry: MappingEntryDTO): string {
  return revealed.value[entry.id] ?? entry.masked
}

function isRevealed(entry: MappingEntryDTO): boolean {
  return revealed.value[entry.id] !== undefined
}

async function reveal(entry: MappingEntryDTO): Promise<void> {
  if (!isAdmin.value || revealPending.value[entry.id]) {
    return
  }
  revealPending.value = { ...revealPending.value, [entry.id]: true }
  revealError.value = { ...revealError.value, [entry.id]: false }
  try {
    const resp = await post<RevealMappingResponse>(
      '/api/v1/repos/' + encodeURIComponent(props.repoId) + '/mappings/' + encodeURIComponent(entry.id) + '/reveal',
      {},
    )
    revealed.value = { ...revealed.value, [entry.id]: resp.original }
  } catch {
    revealError.value = { ...revealError.value, [entry.id]: true }
  } finally {
    const next = { ...revealPending.value }
    delete next[entry.id]
    revealPending.value = next
  }
}

function hide(entry: MappingEntryDTO): void {
  const next = { ...revealed.value }
  delete next[entry.id]
  revealed.value = next
}

function buildConfigBody(): MappingConfigDTO {
  const disabled = PATTERNS.filter((p) => !enabled.value[p])
  const base = config.value
  return {
    disabled_categories: disabled,
    scope: base?.scope ?? '',
    allowlist: [...allowlist.value],
    extra_fqdn_tlds: base?.extra_fqdn_tlds ?? [],
    extra_namespace_suffixes: base?.extra_namespace_suffixes ?? [],
    // A PUT always creates/updates the repo override row -> no longer inherited.
    inherited: false,
  }
}

async function save(): Promise<void> {
  if (!isAdmin.value || saving.value) {
    return
  }
  saving.value = true
  saveError.value = ''
  try {
    const saved = await put<MappingConfigDTO>(
      '/api/v1/repos/' + encodeURIComponent(props.repoId) + '/mapping/config',
      buildConfigBody(),
    )
    config.value = saved
    hydrateFromConfig(saved)
  } catch (err) {
    if (err instanceof ApiResponseError) {
      saveError.value = err.message
    } else if (err instanceof NetworkError) {
      saveError.value = err.message
    } else {
      saveError.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    saving.value = false
  }
}

async function runPreview(): Promise<void> {
  if (!isAdmin.value || previewing.value || tooManyLines.value) {
    return
  }
  previewing.value = true
  previewError.value = ''
  preview.value = null
  try {
    preview.value = await post<MappingPreviewResponse>(
      '/api/v1/repos/' + encodeURIComponent(props.repoId) + '/mapping/preview',
      { snippet: snippet.value },
    )
  } catch (err) {
    if (err instanceof ApiResponseError && err.status === 413) {
      // Server mirror of the client-side 50-line gate — same locked amber copy.
      previewError.value = 'Snippet is too long. Keep it to 50 lines or fewer.'
    } else {
      previewError.value = "Couldn't run the preview. Check your connection and retry."
    }
  } finally {
    previewing.value = false
  }
}

function matchTone(m: MappingPreviewMatch): 'positive' | 'neutral' {
  return m.allowlisted ? 'positive' : 'neutral'
}

// --- Whole-repo preview (PREV-01) --------------------------------------------
// Calls POST .../mapping/preview/repo (28-02): the server applies the FROZEN
// mapping table across the whole repo and returns the bounded, MASKED
// changed-file/line ranges the next clone produces — persisting nothing. The card
// is admin-only (RoleGate mode="hide"; server requireAdmin is authoritative) and
// renders ONLY `original_masked` (•••••••) — NO reveal affordance (unlike the
// Mapping-entries list above), so a real original never paints here (T-28C-02).
const repoPreviewing = ref(false)
const repoPreview = ref<RepoPreviewResult | null>(null)
const repoPreviewError = ref('')
// 502 (upstream unreachable) → shared ErrorState + Retry, matching the suggest flow.
const repoPreviewUpstreamDown = ref(false)
// Per-file expand state, keyed by logical path (collapsed by default).
const repoPreviewExpanded = ref<Record<string, boolean>>({})

const repoPreviewHasFiles = computed(
  () => repoPreview.value !== null && repoPreview.value.files.length > 0,
)
const repoPreviewIsEmpty = computed(
  () => repoPreview.value !== null && repoPreview.value.files.length === 0,
)

function isFileExpanded(file: RepoPreviewFile): boolean {
  return repoPreviewExpanded.value[file.path] === true
}
function toggleFile(file: RepoPreviewFile): void {
  repoPreviewExpanded.value = {
    ...repoPreviewExpanded.value,
    [file.path]: !repoPreviewExpanded.value[file.path],
  }
}

async function runRepoPreview(): Promise<void> {
  if (!isAdmin.value || repoPreviewing.value) {
    return
  }
  repoPreviewing.value = true
  repoPreviewError.value = ''
  repoPreviewUpstreamDown.value = false
  repoPreview.value = null
  repoPreviewExpanded.value = {}
  try {
    repoPreview.value = await previewRepoMapping(props.repoId)
  } catch (err) {
    if (err instanceof ApiResponseError && err.status === 502) {
      // Upstream repo unreachable — render the shared full-page ErrorState.
      repoPreviewUpstreamDown.value = true
    } else {
      repoPreviewError.value = "Couldn't generate the repo preview. Check your connection and retry."
    }
  } finally {
    repoPreviewing.value = false
  }
}

onMounted(load)
</script>

<template>
  <div class="mapping">
    <p v-if="loading" class="state" role="status">Loading…</p>

    <div v-else-if="errorMessage" class="state state--error" role="alert">
      <p class="state__msg">{{ errorMessage }}</p>
      <button type="button" class="state__retry" @click="load">Retry</button>
    </div>

    <template v-else>
      <!-- Anonymization: patterns + inheritance indicator + Save. -->
      <section class="card" aria-labelledby="anon-title">
        <h2 id="anon-title" class="card__title">Anonymization</h2>

        <div class="indicator">
          <template v-if="inherited">
            <PillBadge tone="neutral">inherited</PillBadge>
            <span class="indicator__note">Using Organization defaults</span>
          </template>
          <template v-else>
            <PillBadge tone="neutral">overridden</PillBadge>
            <span class="indicator__note">This repository overrides the Organization defaults below.</span>
          </template>
        </div>

        <h3 class="group__title">Patterns</h3>
        <div class="patterns">
          <div v-for="p in PATTERNS" :key="p" class="pattern">
            <span class="pattern__label mono">{{ p }}</span>
            <RoleGate mode="disable" tooltip="Only administrators can change mapping configuration.">
              <template #default="{ disabled }">
                <ToggleSwitch
                  v-model="enabled[p]"
                  :label="p"
                  :disabled="disabled"
                  :data-test="`pattern-toggle-${p}`"
                />
              </template>
            </RoleGate>
          </div>
        </div>

        <div class="kv">
          <span class="kv__key">Scope</span>
          <span class="kv__val mono">{{ config?.scope || '—' }}</span>
        </div>

        <div class="kv kv--stack">
          <span class="kv__key">Allowlist</span>
          <AllowlistEditor v-if="isAdmin" v-model="allowlist" />
          <template v-else>
            <div v-if="allowlist.length > 0" class="chips">
              <PillBadge v-for="entry in allowlist" :key="entry" tone="neutral">
                <span class="mono">{{ entry }}</span>
              </PillBadge>
            </div>
            <span v-else class="muted">No allowlist entries.</span>
          </template>
        </div>

        <div class="card__footer">
          <RoleGate mode="disable" tooltip="Only administrators can change mapping configuration.">
            <template #default="{ disabled }">
              <AppButton
                variant="primary"
                :disabled="disabled || saving"
                :loading="saving"
                data-test="mapping-save"
                @click="save"
              >
                Save mapping config
              </AppButton>
            </template>
          </RoleGate>
          <span class="muted">New clones pick them up on their next run.</span>
        </div>
        <p v-if="saveError" class="inline-error" role="alert">{{ saveError }}</p>
      </section>

      <!-- Substitutions. -->
      <section class="card" aria-labelledby="subs-title">
        <h2 id="subs-title" class="card__title">Substitutions</h2>
        <template v-if="hasStats">
          <div class="kv">
            <span class="kv__key">Total substitutions</span>
            <span class="kv__val mono">{{ stats?.total }}</span>
          </div>
          <Table :columns="statColumns" :items="statRows" empty-title="No substitutions yet" empty-body="">
            <template #row="{ item }">
              <td class="cell mono">{{ item.pattern }}</td>
              <td class="cell mono">{{ item.count }}</td>
            </template>
          </Table>
          <div class="kv">
            <span class="kv__key">Last clone</span>
            <span class="kv__val">{{ formatDate(stats?.last_clone_at ?? null) }}</span>
          </div>
        </template>
        <EmptyState
          v-else
          title="No substitutions yet"
          body="Stats appear here after this repository is first cloned through the gateway."
        />
      </section>

      <!-- Masked mapping list + admin per-row reveal. -->
      <section class="card" aria-labelledby="entries-title">
        <h2 id="entries-title" class="card__title">Mapping entries</h2>
        <InfoBox title="Why are originals hidden?">
          Original values never leave the gateway. Revealing one is recorded in the
          audit log.
        </InfoBox>
        <Table
          :columns="mappingColumns"
          :items="entries"
          empty-title="No mappings yet"
          empty-body="Entries appear here after this repository is cloned through the gateway."
        >
          <template #row="{ item }">
            <td class="cell">
              <PillBadge tone="neutral"><span class="mono">{{ item.category }}</span></PillBadge>
            </td>
            <td class="cell">
              <span
                class="mono"
                :class="{ original: isRevealed(item), 'original--masked': !isRevealed(item) }"
                data-test="mapping-original"
              >{{ originalFor(item) }}</span>
              <RoleGate mode="hide">
                <AppButton
                  v-if="!isRevealed(item)"
                  variant="secondary"
                  :loading="revealPending[item.id]"
                  :disabled="revealPending[item.id]"
                  data-test="mapping-reveal"
                  @click="reveal(item)"
                >
                  <Eye :size="16" aria-hidden="true" />
                  <span class="sr-inline">Reveal original</span>
                </AppButton>
                <AppButton v-else variant="ghost" data-test="mapping-hide" @click="hide(item)">
                  Hide
                </AppButton>
              </RoleGate>
              <p v-if="revealError[item.id]" class="inline-error" role="alert">
                Couldn't reveal this entry. Try again.
              </p>
            </td>
            <td class="cell mono">{{ item.fake }}</td>
          </template>
        </Table>

        <!-- Manual mapping creation (admin-only — the form self-gates on
             isAdmin). Freezes a hand-entered original through the EXISTING
             freeze path; on success it emits `frozen` and the masked list
             above refreshes. -->
        <AddMappingForm :repo-id="props.repoId" @frozen="reloadEntries" />
      </section>

      <!-- Mapping suggestion review (admin only — the panel self-gates on
           isAdmin since candidate.value is a real original). On freeze it emits
           `frozen`; we refresh the masked list above. -->
      <SuggestionPanel :repo-id="props.repoId" @frozen="reloadEntries" />

      <!-- Analysis ignore (.letheignore) — admin only (self-gates on isAdmin,
           same as SuggestionPanel). Placed next to the SuggestionPanel because it
           scopes the SAME mapping analysis (Suggest): files matching these globs
           are skipped during analysis to cut noise. -->
      <LetheignoreEditor :repo-id="props.repoId" />

      <!-- Dry-run preview (admin only). -->
      <RoleGate mode="hide">
        <section class="card dryrun" aria-labelledby="dryrun-title" data-test="dryrun-box">
          <div class="dryrun__head">
            <h2 id="dryrun-title" class="card__title">Dry-run preview</h2>
            <PillBadge tone="warning">Preview only — no mapping is created or changed.</PillBadge>
          </div>
          <p class="muted">Paste a snippet to see how it would be anonymized. Nothing is saved.</p>

          <label class="dryrun__label" for="dryrun-snippet">Snippet</label>
          <textarea
            id="dryrun-snippet"
            v-model="snippet"
            class="dryrun__input mono"
            rows="6"
            spellcheck="false"
            placeholder="Paste up to 50 lines…"
            data-test="dryrun-snippet"
          />
          <p v-if="tooManyLines || previewError" class="dryrun__limit" role="alert" data-test="dryrun-limit">
            {{ previewError || 'Snippet is too long. Keep it to 50 lines or fewer.' }}
          </p>

          <div class="card__footer">
            <AppButton
              variant="primary"
              :disabled="tooManyLines || previewing || snippet.trim() === ''"
              :loading="previewing"
              data-test="dryrun-preview"
              @click="runPreview"
            >
              Preview
            </AppButton>
          </div>

          <template v-if="preview">
            <h3 class="group__title">Anonymized output</h3>
            <pre class="dryrun__output mono" data-test="dryrun-output">{{ preview.anonymized }}</pre>

            <h3 class="group__title">Matches</h3>
            <Table
              v-if="preview.matches.length > 0"
              :columns="[
                { key: 'type', label: 'Type' },
                { key: 'original', label: 'Original' },
                { key: 'anonymized', label: 'Anonymized' },
                { key: 'allowlisted', label: 'Allowlisted' },
              ]"
              :items="preview.matches"
            >
              <template #row="{ item }">
                <td class="cell mono">{{ item.type }}</td>
                <td class="cell mono original--masked" data-test="preview-original">{{ item.original_masked }}</td>
                <td class="cell mono">{{ item.anonymized }}</td>
                <td class="cell">
                  <PillBadge :tone="matchTone(item)">{{ item.allowlisted ? 'yes' : 'no' }}</PillBadge>
                </td>
              </template>
            </Table>
            <p v-else class="muted">No patterns matched this snippet.</p>
          </template>
        </section>
      </RoleGate>

      <!-- Whole-repo preview (PREV-01) — admin only. Applies the FROZEN mapping
           table across the whole repo and shows the MASKED changed-file/line
           ranges the next clone produces. Persists nothing. NO reveal affordance:
           the original stays •••••••• even for an admin (T-28C-02). -->
      <RoleGate mode="hide">
        <section class="card repo-preview" aria-labelledby="repo-preview-title" data-test="repo-preview-box">
          <div class="repo-preview__head">
            <h2 id="repo-preview-title" class="card__title">Repo preview</h2>
            <PillBadge tone="warning">Preview only — shows exactly what the next clone produces.</PillBadge>
          </div>
          <p class="muted">
            Apply the frozen mapping table across the whole repository and see which
            files and lines change. Nothing is written.
          </p>

          <div class="card__footer">
            <AppButton
              variant="primary"
              :disabled="repoPreviewing"
              :loading="repoPreviewing"
              data-test="repo-preview-run"
              @click="runRepoPreview"
            >
              Preview repo changes
            </AppButton>
            <span v-if="repoPreviewing" class="muted" role="status" data-test="repo-preview-loading">
              Materializing work tree and applying the table…
            </span>
          </div>

          <!-- 502: shared upstream-unavailable full-page state + Retry. -->
          <ErrorState
            v-if="repoPreviewUpstreamDown"
            :status="502"
            :on-retry="runRepoPreview"
            data-test="repo-preview-upstream"
          />

          <!-- Other errors: inline. -->
          <p
            v-else-if="repoPreviewError"
            class="inline-error"
            role="alert"
            data-test="repo-preview-error"
          >
            {{ repoPreviewError }}
          </p>

          <!-- Nothing changes. -->
          <EmptyState
            v-else-if="repoPreviewIsEmpty"
            title="Nothing will be anonymized"
            body="The mapping table is empty or no occurrences matched. Scan and freeze mappings first. This preview is exactly what the next clone would produce."
            data-test="repo-preview-empty"
          />

          <!-- Changed files: collapsed rows expandable to masked per-line changes. -->
          <template v-else-if="repoPreviewHasFiles">
            <!-- Honest output-cap banner (only when the cap was hit). -->
            <div
              v-if="repoPreview && repoPreview.cap_hit"
              class="repo-preview__cap"
              role="status"
              data-test="repo-preview-cap"
            >
              Showing first 200 of {{ repoPreview.total_changed_files }} changed files —
              freeze and re-preview to see the rest.
            </div>

            <ul class="repo-files" data-test="repo-preview-files">
              <li
                v-for="file in repoPreview!.files"
                :key="file.path"
                class="repo-file"
                data-test="repo-preview-file"
              >
                <button
                  type="button"
                  class="repo-file__head"
                  :aria-expanded="isFileExpanded(file)"
                  :data-test="`repo-preview-file-toggle`"
                  @click="toggleFile(file)"
                >
                  <ChevronDown v-if="isFileExpanded(file)" :size="16" aria-hidden="true" />
                  <ChevronRight v-else :size="16" aria-hidden="true" />
                  <span class="mono repo-file__path">{{ file.path }}</span>
                  <PillBadge tone="neutral">{{ file.change_count }} changes</PillBadge>
                </button>

                <ul v-if="isFileExpanded(file)" class="repo-changes" data-test="repo-preview-changes">
                  <li
                    v-for="(change, i) in file.changes"
                    :key="`${file.path}:${change.line}:${i}`"
                    class="repo-change"
                  >
                    <span class="mono repo-change__line">line {{ change.line }}:</span>
                    <span
                      class="mono original--masked"
                      data-test="repo-preview-original"
                    >{{ change.original_masked }}</span>
                    <span class="repo-change__arrow" aria-hidden="true">→</span>
                    <span class="mono repo-change__fake" data-test="repo-preview-fake">{{ change.fake }}</span>
                  </li>
                </ul>
              </li>
            </ul>
          </template>
        </section>
      </RoleGate>
    </template>
  </div>
</template>

<style scoped>
.mapping {
  display: flex;
  flex-direction: column;
  gap: var(--space-xl);
}

.mono {
  font-family: var(--font-mono);
}

.muted {
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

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

.card__footer {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  margin-top: var(--space-md);
}

.group__title {
  margin: var(--space-md) 0 var(--space-sm);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.indicator {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  margin-bottom: var(--space-md);
}

.indicator__note {
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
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

.cell {
  padding: var(--space-sm) var(--space-md);
  vertical-align: middle;
}

.original--masked {
  color: var(--color-muted);
}

.original {
  color: var(--color-text);
}

.sr-inline {
  margin-left: var(--space-xs);
}

.inline-error {
  margin: var(--space-xs) 0 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.dryrun__head {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  flex-wrap: wrap;
}

.dryrun__label {
  display: block;
  margin: var(--space-md) 0 var(--space-sm);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.dryrun__input {
  width: 100%;
  min-height: var(--hit-target);
  padding: var(--space-sm) var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
  resize: vertical;
}

.dryrun__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.dryrun__limit {
  margin: var(--space-xs) 0 0;
  color: var(--color-amber);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.dryrun__output {
  margin: 0;
  padding: var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-label);
  white-space: pre-wrap;
  word-break: break-word;
}

/* --- Whole-repo preview (PREV-01) ----------------------------------------- */
.repo-preview__head {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  flex-wrap: wrap;
}

.repo-preview__cap {
  margin: var(--space-md) 0 0;
  padding: var(--space-sm) var(--space-md);
  border: 1px solid var(--color-amber);
  border-radius: 6px;
  color: var(--color-amber);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.repo-files {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
  margin: var(--space-md) 0 0;
  padding: 0;
  list-style: none;
}

.repo-file {
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.repo-file__head {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  flex-wrap: wrap;
  width: 100%;
  min-height: var(--hit-target);
  padding: var(--space-sm) var(--space-md);
  background: transparent;
  border: none;
  color: var(--color-text);
  font-size: var(--font-size-label);
  text-align: left;
  cursor: pointer;
}

.repo-file__path {
  flex: 1 1 auto;
  word-break: break-all;
}

.repo-changes {
  display: flex;
  flex-direction: column;
  gap: var(--space-xs);
  margin: 0;
  padding: 0 var(--space-md) var(--space-md);
  list-style: none;
}

.repo-change {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  flex-wrap: wrap;
  padding: var(--space-xs) 0;
  border-top: 1px solid var(--color-border);
  font-size: var(--font-size-label);
}

.repo-change__line {
  color: var(--color-muted);
}

.repo-change__arrow {
  color: var(--color-muted);
}

.repo-change__fake {
  color: var(--color-green);
}
</style>
