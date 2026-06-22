<script setup lang="ts">
// LetheignoreEditor — the per-repo "Analysis ignore (.letheignore)" surface.
//
// Mounted inside the per-repo Mapping tab, next to the SuggestionPanel (it scopes
// the SAME analysis). ADMIN-ONLY: the entire card renders only for an admin
// (useRole().isAdmin, the same effective-role gate the rest of MappingTab uses);
// a member must never see it. The server requireAdmin stays authoritative
// (defense in depth) — this v-if is the first line of that defense.
//
// A `.letheignore` is a list of glob patterns telling Lethe which files to SKIP
// during the mapping-ANALYSIS (Suggest) phase, to cut noise (vendored deps,
// lockfiles, Dockerfiles, generated code). v1 purpose = skip-during-analysis.
//
// UX mirrors AllowlistEditor.vue: a mono chip input — each pattern renders as a
// NEUTRAL PillBadge with a MUTED `×` remove affordance (red stays reserved for
// errors), Enter trims + appends a non-empty, non-duplicate glob, plus a primary
// Save. On mount it loads via getLetheignore(repoId); Save persists via
// setLetheignore(repoId, patterns) and re-hydrates from the echoed saved set.
//
// Errors: a 502 (upstream unavailable) renders the shared ErrorState (with Retry);
// any other load/save error is shown inline.

import { computed, onMounted, ref } from 'vue'
import { ApiResponseError, getLetheignore, NetworkError, setLetheignore } from '@/api/client'
import { useRole } from '@/composables/useRole'
import AppButton from '@/components/Button.vue'
import ErrorState from '@/components/ErrorState.vue'
import PillBadge from '@/components/PillBadge.vue'
import { FileX } from '@lucide/vue'

const props = defineProps<{ repoId: string }>()

const { isAdmin } = useRole()

// The persisted glob set being edited. Hydrated on mount and after each Save.
const patterns = ref<string[]>([])
const draft = ref('')

const loading = ref(true)
// Full-page 502 condition (upstream unavailable) — drives the shared ErrorState.
const upstreamDown = ref(false)
// Inline (non-502) load error.
const loadError = ref('')

const saving = ref(false)
const saveError = ref('')

const entries = computed(() => patterns.value)

function addPattern(): void {
  const value = draft.value.trim()
  if (value === '' || patterns.value.includes(value)) {
    draft.value = ''
    return
  }
  patterns.value = [...patterns.value, value]
  draft.value = ''
}

function removePattern(value: string): void {
  patterns.value = patterns.value.filter((p) => p !== value)
}

async function load(): Promise<void> {
  if (!isAdmin.value) {
    return
  }
  loading.value = true
  upstreamDown.value = false
  loadError.value = ''
  try {
    const config = await getLetheignore(props.repoId)
    patterns.value = [...config.patterns]
  } catch (err) {
    if (err instanceof ApiResponseError && err.status === 502) {
      upstreamDown.value = true
    } else if (err instanceof ApiResponseError) {
      loadError.value = err.message
    } else if (err instanceof NetworkError) {
      loadError.value = err.message
    } else {
      loadError.value = "Couldn't load the analysis-ignore patterns. Check your connection and retry."
    }
  } finally {
    loading.value = false
  }
}

async function save(): Promise<void> {
  if (!isAdmin.value || saving.value) {
    return
  }
  saving.value = true
  saveError.value = ''
  try {
    const saved = await setLetheignore(props.repoId, [...patterns.value])
    // Re-hydrate from the echoed saved set (the server is authoritative).
    patterns.value = [...saved.patterns]
  } catch (err) {
    if (err instanceof ApiResponseError) {
      saveError.value = err.message
    } else if (err instanceof NetworkError) {
      saveError.value = err.message
    } else {
      saveError.value = "Couldn't save the analysis-ignore patterns. Check your connection and retry."
    }
  } finally {
    saving.value = false
  }
}

onMounted(load)
</script>

<template>
  <!-- ADMIN-ONLY surface: never render for a member. -->
  <section
    v-if="isAdmin"
    class="card letheignore"
    aria-labelledby="letheignore-title"
    data-test="letheignore-panel"
  >
    <div class="letheignore__head">
      <FileX :size="18" aria-hidden="true" />
      <h2 id="letheignore-title" class="card__title">Analysis ignore (.letheignore)</h2>
      <PillBadge tone="mgmt">admin only</PillBadge>
    </div>
    <p class="hint" data-test="letheignore-hint">
      Files matching these patterns are skipped during mapping analysis (Suggest),
      reducing noise.
    </p>

    <p v-if="loading" class="state" role="status">Loading…</p>

    <!-- 502: shared upstream-unavailable full-page state + Retry. -->
    <ErrorState
      v-else-if="upstreamDown"
      :status="502"
      :on-retry="load"
      data-test="letheignore-upstream"
    />

    <template v-else>
      <div class="editor" data-test="letheignore-editor">
        <div v-if="entries.length > 0" class="editor__chips">
          <span v-for="pattern in entries" :key="pattern" class="editor__chip">
            <PillBadge tone="neutral">
              <span class="editor__entry mono">{{ pattern }}</span>
              <button
                type="button"
                class="editor__remove"
                :aria-label="`Remove ${pattern}`"
                data-test="letheignore-remove"
                @click="removePattern(pattern)"
              >
                ×
              </button>
            </PillBadge>
          </span>
        </div>
        <p v-else class="editor__empty">No analysis-ignore patterns.</p>

        <input
          v-model="draft"
          class="editor__input mono"
          type="text"
          autocomplete="off"
          spellcheck="false"
          placeholder="e.g. vendor/**, **/*.lock, Dockerfile*, third_party/** — press Enter"
          data-test="letheignore-input"
          @keydown.enter.prevent="addPattern"
        />
      </div>

      <p v-if="loadError" class="inline-error" role="alert" data-test="letheignore-load-error">
        {{ loadError }}
      </p>

      <div class="card__footer">
        <AppButton
          variant="primary"
          :disabled="saving"
          :loading="saving"
          data-test="letheignore-save"
          @click="save"
        >
          Save analysis ignore
        </AppButton>
        <span class="muted">New analyses pick these up on their next run.</span>
      </div>
      <p v-if="saveError" class="inline-error" role="alert" data-test="letheignore-save-error">
        {{ saveError }}
      </p>
    </template>
  </section>
</template>

<style scoped>
.letheignore {
  display: flex;
  flex-direction: column;
  gap: var(--space-md);
}

.letheignore__head {
  display: flex;
  align-items: center;
  gap: var(--space-sm);
  flex-wrap: wrap;
  color: var(--color-text);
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

.hint {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  line-height: var(--line-body);
}

.state {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-body);
}

.editor {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
}

.editor__chips {
  display: flex;
  flex-wrap: wrap;
  gap: var(--space-sm);
}

.editor__chip {
  display: inline-flex;
}

.editor__entry {
  font-size: var(--font-size-label);
}

/* Muted remove affordance — red is reserved for errors, never a chip ×. */
.editor__remove {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  margin-left: var(--space-xs);
  padding: 0;
  min-width: 16px;
  min-height: 16px;
  background: transparent;
  border: none;
  color: var(--color-muted);
  font-family: var(--font-mono);
  font-size: var(--font-size-body);
  line-height: 1;
  cursor: pointer;
}

.editor__remove:hover {
  color: var(--color-text);
}

.editor__empty {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
}

.editor__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
}

.editor__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.inline-error {
  margin: var(--space-xs) 0 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}
</style>
