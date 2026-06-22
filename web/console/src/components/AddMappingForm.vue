<script setup lang="ts">
// AddMappingForm — manual mapping creation on the repo Mapping tab (quick-260612-jxb).
//
// Lets an admin freeze a hand-entered original (with an optional hand-entered
// fake) through the EXISTING freeze path: the form builds a synthetic
// inspect.v1 proposal (one checked entity id "manual" with a single candidate)
// and submits it via freezeMapping() — no new endpoint, no new write path. An
// empty fake is minted SERVER-SIDE by the tenant's HMAC-seeded engine
// (engine.Propose) before the unchanged FreezeWithStats guarded write, so the
// minted fake is exactly the one the runtime engine would assign and no
// curation guard (ecosystem refusal, UTF-8, bijection) can be bypassed.
//
// ADMIN-ONLY: the entire section self-gates on isAdmin — a member renders
// NOTHING. The server requireAdmin stays authoritative (defense in depth).
//
// Outcome rendering (never a silent no-op):
//   - frozen >= 1, supplied fake     → success line with the fake VERBATIM
//   - frozen >= 1, minted fake       → before/after id-diff of GET .../mappings
//     resolves the minted row's fake; an ambiguous diff falls back to an honest
//     generic line
//   - refused >= 1                   → inline role="alert" naming the ecosystem
//     guard (the value was refused, nothing written)
//   - skipped >= 1 (idempotent)      → "Already mapped" inline notice
//   - 409 / other ApiResponseError   → err.message inline with role="alert"
//     (inspect's sanitized opaque-ref copy passes through verbatim)

import { computed, ref } from 'vue'
import { ApiResponseError, freezeMapping, get, NetworkError } from '@/api/client'
import type { MappingEntryDTO, SuggestionProposal } from '@/api/types'
import { useRole } from '@/composables/useRole'
import AppButton from '@/components/Button.vue'

const props = defineProps<{ repoId: string }>()
const emit = defineEmits<{ frozen: [] }>()

const { isAdmin } = useRole()

// The five engine categories a manual entry can carry. "term" is the default:
// operator-supplied literal terms are keyed on the exact matched substring —
// the natural category for a hand-entered value.
const CATEGORIES = ['fqdn', 'ipv4', 'namespace', 'hostname', 'term'] as const

const original = ref('')
const category = ref<string>('term')
const fake = ref('')

const pending = ref(false)
const successMessage = ref('')
const noticeMessage = ref('')
const errorMessage = ref('')

const canSubmit = computed(() => original.value.trim() !== '' && !pending.value)

function mappingsPath(): string {
  return '/api/v1/repos/' + encodeURIComponent(props.repoId) + '/mappings'
}

/**
 * The LOCKED synthetic inspect.v1 proposal: one checked entity id "manual",
 * one candidate. Candidate `checked` and `sub_mappings` are omitted; `repo` is
 * '' (Freeze never reads it). An empty suggestion.fake asks the server to mint.
 */
function buildProposal(value: string, fakeValue: string): SuggestionProposal {
  return {
    version: 'inspect.v1',
    repo: '',
    entities: [
      {
        id: 'manual',
        fake_root: '',
        confidence: 'high',
        why: 'manual',
        checked: true,
        candidates: [
          {
            value,
            category: category.value,
            frequency: 1,
            file_spread: 1,
            suggestion: { fake: fakeValue, confidence: 'high', why: 'manual' },
          },
        ],
      },
    ],
  }
}

/**
 * Resolve the server-minted fake by diffing the entry ids around the freeze
 * (the freeze response carries counts, not the row). Exactly one new id → that
 * row's fake; anything else (concurrent freeze, failed re-fetch) falls back to
 * an honest generic line. Best-effort only — the freeze already succeeded.
 */
async function resolveMintedFake(beforeIds: Set<string>): Promise<string> {
  const generic = 'Mapping frozen — see Mapping entries.'
  try {
    const after = await get<MappingEntryDTO[]>(mappingsPath())
    const added = after.filter((e) => !beforeIds.has(e.id))
    if (added.length === 1) {
      return 'Mapping frozen — fake: ' + added[0].fake
    }
  } catch {
    // Keep the generic line; the masked list refresh shows the row anyway.
  }
  return generic
}

async function submit(): Promise<void> {
  if (!isAdmin.value || !canSubmit.value) {
    return
  }
  const value = original.value.trim()
  const suppliedFake = fake.value.trim()
  pending.value = true
  successMessage.value = ''
  noticeMessage.value = ''
  errorMessage.value = ''
  try {
    // Minted path: snapshot the entry ids BEFORE the freeze so the new row can
    // be identified after.
    let beforeIds: Set<string> | null = null
    if (suppliedFake === '') {
      const before = await get<MappingEntryDTO[]>(mappingsPath())
      beforeIds = new Set(before.map((e) => e.id))
    }

    const result = await freezeMapping(props.repoId, buildProposal(value, suppliedFake))

    if (result.frozen >= 1) {
      successMessage.value =
        suppliedFake !== ''
          ? 'Mapping frozen — fake: ' + suppliedFake
          : await resolveMintedFake(beforeIds ?? new Set())
      original.value = ''
      fake.value = ''
      category.value = 'term'
      emit('frozen')
    } else if (result.refused >= 1) {
      errorMessage.value =
        'Refused by the ecosystem guard — this looks like an ecosystem/framework term, not an org identifier. Nothing was added.'
    } else if (result.skipped >= 1) {
      noticeMessage.value = 'Already mapped — an identical mapping exists.'
    } else {
      // Defensive: a 200 with zero counts should not happen for one candidate,
      // but never end on a silent no-op.
      noticeMessage.value = 'Nothing was frozen — check the value and try again.'
    }
  } catch (err) {
    if (err instanceof ApiResponseError) {
      // 409 (already mapped differently / fake collision) and friends carry
      // inspect's sanitized opaque-ref message — safe to surface verbatim.
      errorMessage.value = err.message
    } else if (err instanceof NetworkError) {
      errorMessage.value = err.message
    } else {
      errorMessage.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    pending.value = false
  }
}
</script>

<template>
  <!-- ADMIN-ONLY surface: never render for a member. -->
  <section
    v-if="isAdmin"
    class="addmapping"
    aria-labelledby="addmapping-title"
    data-test="addmapping-panel"
  >
    <h3 id="addmapping-title" class="addmapping__title">Add mapping</h3>
    <p class="hint" data-test="addmapping-hint">
      Freeze a value the analyzer missed, or pre-seed before the first clone.
      Leave the fake empty and the engine generates one deterministically.
    </p>

    <form class="addmapping__form" @submit.prevent="submit">
      <label class="field">
        <span class="field__label">Original</span>
        <input
          v-model="original"
          class="field__input mono"
          type="text"
          required
          autocomplete="off"
          spellcheck="false"
          placeholder="e.g. payments-core-prod"
          data-test="addmapping-original"
        />
      </label>

      <label class="field">
        <span class="field__label">Category</span>
        <select v-model="category" class="field__input mono" data-test="addmapping-category">
          <option v-for="c in CATEGORIES" :key="c" :value="c">{{ c }}</option>
        </select>
      </label>

      <label class="field">
        <span class="field__label">Fake <span class="field__optional">(optional)</span></span>
        <input
          v-model="fake"
          class="field__input mono"
          type="text"
          autocomplete="off"
          spellcheck="false"
          placeholder="Auto-generated if empty"
          data-test="addmapping-fake"
        />
      </label>

      <div class="addmapping__actions">
        <AppButton
          variant="primary"
          type="submit"
          :disabled="!canSubmit"
          :loading="pending"
          data-test="addmapping-submit"
        >
          Add mapping
        </AppButton>
      </div>
    </form>

    <p v-if="successMessage" class="success mono" role="status" data-test="addmapping-success">
      {{ successMessage }}
    </p>
    <p v-if="noticeMessage" class="notice" role="status" data-test="addmapping-notice">
      {{ noticeMessage }}
    </p>
    <p v-if="errorMessage" class="inline-error" role="alert" data-test="addmapping-error">
      {{ errorMessage }}
    </p>
  </section>
</template>

<style scoped>
.addmapping {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
  margin-top: var(--space-md);
  padding-top: var(--space-md);
  border-top: 1px solid var(--color-border);
}

.addmapping__title {
  margin: 0;
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-text);
}

.hint {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  line-height: var(--line-body);
}

.addmapping__form {
  display: flex;
  align-items: flex-end;
  gap: var(--space-md);
  flex-wrap: wrap;
}

.field {
  display: flex;
  flex-direction: column;
  gap: var(--space-xs);
  flex: 1 1 180px;
  min-width: 160px;
}

.field__label {
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  color: var(--color-muted);
}

.field__optional {
  font-weight: var(--weight-regular);
}

.field__input {
  min-height: var(--hit-target);
  padding: 0 var(--space-md);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  color: var(--color-text);
  font-size: var(--font-size-body);
}

.field__input:focus {
  outline: 2px solid var(--color-blue);
  outline-offset: 1px;
}

.addmapping__actions {
  display: flex;
  align-items: center;
  flex: 0 0 auto;
}

.mono {
  font-family: var(--font-mono);
}

.success {
  margin: 0;
  color: var(--color-green);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  word-break: break-word;
}

.notice {
  margin: 0;
  color: var(--color-muted);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

.inline-error {
  margin: 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}
</style>
