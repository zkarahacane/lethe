<script setup lang="ts">
// PushReviewTab (PUSH-01/PUSH-02/PUSH-03, D-05/D-08/D-10) — the push-side
// verification panel of RepoDetailView: the held-push review queue with the
// admin-only REVEALED fake→real diff, inline-confirm approve (out-of-band
// forward) and modal-confirm reject, plus the two-state maturity badge.
//
// SECURITY — the deliberate masking INVERSION (D-05/D-10): unlike the masked
// clone-side previews (MappingTab repo-preview renders `original_masked` with
// NO reveal affordance), this diff shows BOTH the pushed fake value AND the
// REAL value Lethe will write upstream, IN CLEAR. The reviewer is gating a
// deanonymization about to leave the gateway and must see the real values to
// catch an injected probe. The entire diff + approve/reject region is wrapped
// in RoleGate mode="hide" (a member never paints it; mode="disable" is
// forbidden here) and every fetch is admin-guarded — the server requireAdmin
// (D-07) stays the authoritative gate. A member opening this tab gets the
// shared 403 ErrorState, mirroring what the API would answer.
//
// Copy discipline (29-UI-SPEC, locked): no error string ever echoes a real
// value — the 409 stale-approve copy and the 502 held-safe copy are fixed
// literals. "upstream untouched" / "nothing has reached the upstream" phrasing
// is the reviewer's safety guarantee (git-native reject, D-03) — verbatim.

import { computed, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import {
  ApiResponseError,
  approvePush,
  getPushMaturity,
  listPendingPushes,
  NetworkError,
  rejectPush,
} from '@/api/client'
import type { PendingPushDTO, PushDiffLine, PushMaturity } from '@/api/types'
import { useRole } from '@/composables/useRole'
import AppButton from '@/components/Button.vue'
import DestructiveConfirm from '@/components/DestructiveConfirm.vue'
import EmptyState from '@/components/EmptyState.vue'
import ErrorState from '@/components/ErrorState.vue'
import InfoBox from '@/components/InfoBox.vue'
import PillBadge from '@/components/PillBadge.vue'
import RoleGate from '@/components/RoleGate.vue'
import { ChevronDown, ChevronRight, ShieldAlert, ShieldCheck } from '@lucide/vue'

const props = defineProps<{ repoId: string }>()

const { isAdmin } = useRole()

const maturity = ref<PushMaturity['level'] | null>(null)
const pending = ref<PendingPushDTO[]>([])
const loading = ref(true)
// Transient list error (inline + Retry, mirrors MappingTab).
const listError = ref('')

// Per-push expand state, keyed by push_id (collapsed by default).
const expanded = ref<Record<string, boolean>>({})

// Approve = inline two-step confirm (the SuggestionPanel confirmingFreeze
// pattern — NOT a modal). Holds the push_id currently armed.
const confirmingApprove = ref<string | null>(null)
const approving = ref<string | null>(null)
// 502 on forward: the push_id whose approve hit the upstream — renders the
// shared held-safe ErrorState + reassurance line (the push is NOT lost).
const approveUpstreamDown = ref<string | null>(null)
// Per-push sanitized inline approve errors (409 stale copy etc.).
const approveError = ref<Record<string, string>>({})

// Reject = DestructiveConfirm modal (discards a developer's pushed work from
// the queue — the heavier idiom), WITHOUT type-to-confirm.
const rejectTarget = ref<PendingPushDTO | null>(null)
const rejecting = ref(false)
const rejectError = ref('')

// Success status line: green for approve, muted for reject (UI-SPEC).
const successMessage = ref('')
const successTone = ref<'positive' | 'muted'>('positive')

const isHigh = computed(() => maturity.value === 'HIGH')
const maturityText = computed(() =>
  isHigh.value
    ? 'Maturity: HIGH — pushes flow transparently'
    : 'Maturity: LOW — pushes held for review',
)

function formatDate(iso: string): string {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

function isExpanded(p: PendingPushDTO): boolean {
  return expanded.value[p.push_id] === true
}

function toggle(p: PendingPushDTO): void {
  expanded.value = { ...expanded.value, [p.push_id]: !expanded.value[p.push_id] }
}

// git-diff convention line classes: added → green, removed → red, context →
// muted — all from locked tokens (29-UI-SPEC Color §).
function lineClass(line: PushDiffLine): string {
  if (line.kind === 'added') return 'diff-line--added'
  if (line.kind === 'removed') return 'diff-line--removed'
  return 'diff-line--context'
}

function linePrefix(line: PushDiffLine): string {
  if (line.kind === 'added') return '+'
  if (line.kind === 'removed') return '-'
  return ' '
}

async function load(): Promise<void> {
  // Every endpoint on this surface is requireAdmin server-side — never fire a
  // doomed member fetch; the template renders the 403 ErrorState instead.
  if (!isAdmin.value) {
    loading.value = false
    return
  }
  loading.value = true
  listError.value = ''
  try {
    const [m, items] = await Promise.all([
      getPushMaturity(props.repoId),
      listPendingPushes(props.repoId),
    ])
    maturity.value = m.level
    pending.value = items // oldest-first as served (the review-queue order)
  } catch {
    listError.value = "Couldn't load pending pushes. Check your connection and retry."
  } finally {
    loading.value = false
  }
}

// "Refresh pending pushes" — the ONE blue primary CTA of this region.
function refresh(): void {
  successMessage.value = ''
  approveUpstreamDown.value = null
  confirmingApprove.value = null
  void load()
}

function removePending(pushId: string): void {
  pending.value = pending.value.filter((p) => p.push_id !== pushId)
  const next = { ...expanded.value }
  delete next[pushId]
  expanded.value = next
}

// --- Approve: inline two-step confirm (NOT a modal) ---------------------------

function armApprove(p: PendingPushDTO): void {
  if (!isAdmin.value || approving.value !== null) {
    return
  }
  approveError.value = { ...approveError.value, [p.push_id]: '' }
  approveUpstreamDown.value = null
  confirmingApprove.value = p.push_id
}

function cancelApprove(): void {
  confirmingApprove.value = null
}

async function confirmApprove(p: PendingPushDTO): Promise<void> {
  if (!isAdmin.value || approving.value !== null) {
    return
  }
  approving.value = p.push_id
  approveError.value = { ...approveError.value, [p.push_id]: '' }
  approveUpstreamDown.value = null
  successMessage.value = ''
  try {
    await approvePush(props.repoId, p.push_id)
    confirmingApprove.value = null
    removePending(p.push_id)
    successTone.value = 'positive'
    successMessage.value = 'Push forwarded · upstream updated'
  } catch (err) {
    confirmingApprove.value = null
    if (err instanceof ApiResponseError && err.status === 409) {
      // SANITIZED stale copy — never echo a value from the response.
      approveError.value = {
        ...approveError.value,
        [p.push_id]:
          'This push can no longer be forwarded as reviewed (the staged content changed). Reject it and ask the developer to push again.',
      }
    } else if (err instanceof ApiResponseError && err.status === 502) {
      // Held-safe: the push stays held — shared ErrorState + reassurance line.
      approveUpstreamDown.value = p.push_id
    } else if (err instanceof ApiResponseError) {
      approveError.value = { ...approveError.value, [p.push_id]: err.message }
    } else if (err instanceof NetworkError) {
      approveError.value = { ...approveError.value, [p.push_id]: err.message }
    } else {
      approveError.value = {
        ...approveError.value,
        [p.push_id]: "Couldn't reach the gateway. Check your connection and retry.",
      }
    }
  } finally {
    approving.value = null
  }
}

// --- Reject: DestructiveConfirm modal (no type-to-confirm) --------------------

function openReject(p: PendingPushDTO): void {
  if (!isAdmin.value || rejecting.value) {
    return
  }
  rejectError.value = ''
  rejectTarget.value = p
}

function cancelReject(): void {
  rejectTarget.value = null
}

async function confirmReject(): Promise<void> {
  const target = rejectTarget.value
  if (!isAdmin.value || rejecting.value || target === null) {
    return
  }
  rejecting.value = true
  rejectError.value = ''
  successMessage.value = ''
  try {
    await rejectPush(props.repoId, target.push_id)
    rejectTarget.value = null
    removePending(target.push_id)
    successTone.value = 'muted'
    successMessage.value = 'Push rejected · upstream left untouched'
  } catch (err) {
    rejectTarget.value = null
    if (err instanceof ApiResponseError) {
      rejectError.value = err.message
    } else if (err instanceof NetworkError) {
      rejectError.value = err.message
    } else {
      rejectError.value = "Couldn't reach the gateway. Check your connection and retry."
    }
  } finally {
    rejecting.value = false
  }
}

onMounted(load)
</script>

<template>
  <div class="pushreview">
    <!-- A member never paints this surface: every route behind it is
         requireAdmin (D-07) — present the same 403 the API would answer. -->
    <ErrorState v-if="!isAdmin" :status="403" />

    <template v-else>
      <p v-if="loading" class="state" role="status">Loading…</p>

      <!-- Transient list error: inline + Retry (mirrors MappingTab). -->
      <div v-else-if="listError" class="state state--error" role="alert" data-test="push-list-error">
        <p class="state__msg">{{ listError }}</p>
        <button type="button" class="state__retry" @click="load">Retry</button>
      </div>

      <section v-else class="card" aria-labelledby="pushreview-title">
        <div class="pushreview__head">
          <h2 id="pushreview-title" class="card__title">Push review</h2>
          <PillBadge :tone="isHigh ? 'positive' : 'warning'" data-test="push-maturity">
            <ShieldCheck v-if="isHigh" class="badge-icon" :size="14" aria-hidden="true" />
            <ShieldAlert v-else class="badge-icon" :size="14" aria-hidden="true" />
            <span>{{ maturityText }}</span>
          </PillBadge>
          <PillBadge tone="mgmt">admin only</PillBadge>
        </div>

        <InfoBox title="What is this?">
          Pushes to this repository are held here while maturity is LOW. The diff
          below reveals both the pushed fake values and the real values Lethe will
          write to the upstream — review it, then approve to forward or reject to
          discard. Visible to administrators only.
        </InfoBox>

        <div class="card__footer">
          <AppButton
            variant="primary"
            :disabled="loading"
            :loading="loading"
            data-test="push-refresh"
            @click="refresh"
          >
            Refresh pending pushes
          </AppButton>
          <RouterLink class="cell__link" to="/audit?action=git.push.held" data-test="push-audit-link">
            View in audit log
          </RouterLink>
        </div>

        <span
          v-if="successMessage"
          :class="['success', { 'success--muted': successTone === 'muted' }]"
          role="status"
          data-test="push-success"
        >
          {{ successMessage }}
        </span>

        <!-- HIGH transparency: normally nothing to review, no controls render. -->
        <EmptyState
          v-if="isHigh && pending.length === 0"
          title="Pushes flow transparently"
          body="This repository's mapping is proven (HIGH maturity). Pushes deanonymize and forward automatically — there is nothing to review. The maturity badge above reflects the current trust state."
          data-test="push-empty-high"
        />

        <!-- LOW, nothing waiting. -->
        <EmptyState
          v-else-if="pending.length === 0"
          title="No pushes waiting for review"
          body="Pushes to this repository are held until you approve them. None are waiting right now. When a developer pushes, the held push and its fake→real diff appear here."
          data-test="push-empty-low"
        />

        <template v-else>
          <div class="caveat">
            <PillBadge tone="warning" data-test="push-held-caveat">
              Held for review — nothing has reached the upstream yet.
            </PillBadge>
          </div>

          <!-- Pending list: expandable rows, oldest first as served. -->
          <ul class="pushes" data-test="push-pending-list">
            <li v-for="p in pending" :key="p.push_id" class="push" data-test="push-pending-row">
              <button
                type="button"
                class="push__head"
                :aria-expanded="isExpanded(p)"
                data-test="push-pending-toggle"
                @click="toggle(p)"
              >
                <ChevronDown v-if="isExpanded(p)" :size="16" aria-hidden="true" />
                <ChevronRight v-else :size="16" aria-hidden="true" />
                <span class="mono push__ref">{{ p.ref_summary }}</span>
                <span class="push__meta">
                  <span class="mono">{{ p.client_identity }}</span>
                  <span class="push__sep" aria-hidden="true">·</span>
                  <span>{{ formatDate(p.held_at) }}</span>
                </span>
                <PillBadge tone="neutral">
                  {{ p.change_count }} change{{ p.change_count === 1 ? '' : 's' }}
                </PillBadge>
              </button>

              <!-- The ENTIRE revealed diff + approve/reject region is admin-only:
                   RoleGate mode="hide" (never mode="disable" — a member must not
                   even paint the real values). Server requireAdmin stays
                   authoritative. -->
              <div v-if="isExpanded(p)" class="push__body">
                <RoleGate mode="hide">
                  <div class="push__detail">
                    <!-- Honest output-cap banner (only when the cap was hit). -->
                    <div v-if="p.diff.cap_hit" class="push__cap" role="status" data-test="push-cap">
                      Showing first {{ p.diff.files.length }} of {{ p.diff.total_files }} changed
                      files ({{ p.diff.total_lines }} lines in total) — approval forwards the
                      complete push.
                    </div>

                    <!-- Honest pairing-degradation note. -->
                    <div
                      v-if="p.diff.pairing_degraded"
                      class="push__cap"
                      role="status"
                      data-test="push-pairing-degraded"
                    >
                      Fake→real line pairing is approximate for this push — review with extra care.
                    </div>

                    <!-- Endpoints-diff honesty (WR-02): a multi-commit push's diff
                         shows the combined result only — content committed then
                         reverted inside the range never renders here. -->
                    <div
                      v-if="p.diff.commit_count > 1"
                      class="push__cap"
                      role="status"
                      data-test="push-multi-commit"
                    >
                      This push contains {{ p.diff.commit_count }} commits — the diff shows the
                      combined result; intermediate commit states are not shown.
                    </div>

                    <!-- A held push with no rewrites. -->
                    <EmptyState
                      v-if="p.diff.files.length === 0"
                      title="This push contains no values Lethe rewrites."
                      body=""
                      data-test="push-diff-empty"
                    />

                    <!-- The revealed fake→real diff: both columns IN CLEAR
                         (D-05/D-10), git-diff line convention, mono 14px. -->
                    <div v-else class="diff" data-test="push-diff">
                      <div v-for="f in p.diff.files" :key="f.file" class="diff__file">
                        <p class="mono diff__path">{{ f.file }}</p>
                        <ul class="diff__lines">
                          <li
                            v-for="(line, i) in f.lines"
                            :key="`${f.file}:${i}`"
                            :class="['diff-line', lineClass(line)]"
                          >
                            <span class="mono diff-line__prefix" aria-hidden="true">{{ linePrefix(line) }}</span>
                            <span class="mono diff-line__fake" data-test="push-diff-fake">{{ line.fake }}</span>
                            <span class="diff-line__arrow" aria-hidden="true">→</span>
                            <span class="mono diff-line__real" data-test="push-diff-real">{{ line.real }}</span>
                          </li>
                        </ul>
                      </div>
                    </div>

                    <!-- Approve (inline two-step, NOT a modal) + Reject (modal). -->
                    <div class="push__actions">
                      <template v-if="confirmingApprove !== p.push_id">
                        <AppButton
                          variant="positive"
                          :disabled="approving !== null"
                          data-test="push-approve"
                          @click="armApprove(p)"
                        >
                          Approve &amp; forward push
                        </AppButton>
                      </template>
                      <template v-else>
                        <AppButton
                          variant="positive"
                          :disabled="approving !== null"
                          :loading="approving === p.push_id"
                          data-test="push-approve-confirm"
                          @click="confirmApprove(p)"
                        >
                          Forward this push to the upstream now?
                        </AppButton>
                        <AppButton
                          variant="ghost"
                          :disabled="approving !== null"
                          data-test="push-approve-cancel"
                          @click="cancelApprove"
                        >
                          Cancel
                        </AppButton>
                      </template>
                      <AppButton
                        variant="destructive"
                        :disabled="approving !== null || rejecting"
                        data-test="push-reject"
                        @click="openReject(p)"
                      >
                        Reject push
                      </AppButton>
                    </div>

                    <!-- Sanitized inline approve errors (409 stale copy etc.). -->
                    <p
                      v-if="approveError[p.push_id]"
                      class="inline-error"
                      role="alert"
                      data-test="push-approve-error"
                    >
                      {{ approveError[p.push_id] }}
                    </p>

                    <!-- 502 on forward: held-safe — shared ErrorState + Retry. -->
                    <template v-if="approveUpstreamDown === p.push_id">
                      <ErrorState :status="502" :on-retry="() => confirmApprove(p)" data-test="push-upstream" />
                      <p class="muted" role="status" data-test="push-upstream-held">
                        Upstream unavailable. The push stays held; try forwarding again shortly.
                      </p>
                    </template>
                  </div>
                </RoleGate>
              </div>
            </li>
          </ul>
        </template>
      </section>

      <!-- Reject: the heavier destructive idiom — modal confirm, NO
           type-to-confirm (a single-push reject, not a tenant/repo delete). -->
      <DestructiveConfirm
        :open="rejectTarget !== null"
        :resource-name="rejectTarget?.ref_summary ?? ''"
        blast-radius="Discards this held push. The upstream repository is not touched. The developer must push again to retry."
        :require-type-to-confirm="false"
        confirm-label="Reject push"
        @confirm="confirmReject"
        @cancel="cancelReject"
      />
      <p v-if="rejectError" class="inline-error" role="alert" data-test="push-reject-error">
        {{ rejectError }}
      </p>
    </template>
  </div>
</template>

<style scoped>
.pushreview {
  display: flex;
  flex-direction: column;
  gap: var(--space-xl);
}

.mono {
  font-family: var(--font-mono);
}

.muted {
  margin: 0;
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
  display: flex;
  flex-direction: column;
  gap: var(--space-md);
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
}

.pushreview__head {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  flex-wrap: wrap;
}

.badge-icon {
  margin-right: var(--space-xs);
}

.cell__link {
  color: var(--color-blue);
  font-size: var(--font-size-body);
  text-decoration: none;
}

.cell__link:hover {
  text-decoration: underline;
}

.success {
  color: var(--color-green);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

/* Reject success: .success-styled but neutral/muted (UI-SPEC). */
.success--muted {
  color: var(--color-muted);
}

.caveat {
  display: flex;
}

/* --- Pending list (the repo-file expandable-row idiom) --------------------- */
.pushes {
  display: flex;
  flex-direction: column;
  gap: var(--space-sm);
  margin: 0;
  padding: 0;
  list-style: none;
}

.push {
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: 8px;
}

.push__head {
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

.push__ref {
  flex: 1 1 auto;
  word-break: break-all;
}

.push__meta {
  display: inline-flex;
  align-items: center;
  gap: var(--space-xs);
  color: var(--color-muted);
}

.push__sep {
  color: var(--color-muted);
}

.push__body {
  padding: 0 var(--space-md) var(--space-md);
}

/* RoleGate renders an inline-flex span — stretch its content block. */
.push__body :deep(.role-gate) {
  display: block;
}

.push__detail {
  display: flex;
  flex-direction: column;
  gap: var(--space-md);
}

.push__cap {
  padding: var(--space-sm) var(--space-md);
  border: 1px solid var(--color-amber);
  border-radius: 6px;
  color: var(--color-amber);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}

/* --- The revealed fake→real diff ------------------------------------------- */
.diff {
  display: flex;
  flex-direction: column;
  gap: var(--space-md);
}

.diff__path {
  margin: 0 0 var(--space-xs);
  color: var(--color-text);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
  word-break: break-all;
}

.diff__lines {
  display: flex;
  flex-direction: column;
  gap: var(--space-xs);
  margin: 0;
  padding: 0;
  list-style: none;
}

/* git-diff convention, all locked tokens: added green / removed red / context
   muted. Diff hunks render at 14px mono (the dry-run output size). */
.diff-line {
  display: flex;
  align-items: baseline;
  gap: var(--space-sm);
  flex-wrap: wrap;
  padding: var(--space-xs) 0;
  border-top: 1px solid var(--color-border);
  font-size: var(--font-size-label);
}

.diff-line__prefix {
  flex: 0 0 auto;
}

.diff-line__fake {
  word-break: break-all;
}

.diff-line--added .diff-line__prefix,
.diff-line--added .diff-line__fake {
  color: var(--color-green);
}

.diff-line--removed .diff-line__prefix,
.diff-line--removed .diff-line__fake {
  color: var(--color-red);
}

.diff-line--context .diff-line__prefix,
.diff-line--context .diff-line__fake {
  color: var(--color-muted);
}

.diff-line__arrow {
  color: var(--color-muted);
}

/* The REAL value Lethe writes upstream — the green rewrite-target idiom
   (SuggestionPanel candidate__fake, inverted role). Context lines stay muted. */
.diff-line__real {
  color: var(--color-green);
  word-break: break-all;
}

.diff-line--context .diff-line__real {
  color: var(--color-muted);
}

.push__actions {
  display: flex;
  align-items: center;
  gap: var(--space-md);
  flex-wrap: wrap;
}

.inline-error {
  margin: var(--space-xs) 0 0;
  color: var(--color-red);
  font-size: var(--font-size-label);
  font-weight: var(--weight-semibold);
}
</style>
