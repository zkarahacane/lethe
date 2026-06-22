// Role-adaptive visibility composable (UI-14, D-16).
//
// Derives `isAdmin` from the EFFECTIVE role — the demo "viewing-as" override when
// the design-freeze top-bar toggle is engaged, otherwise the authenticated user's
// real role from /me. This drives UI affordances ONLY (hiding/disabling admin
// mutation controls for members). The toggle never mutates the cached identity;
// it only changes `effectiveRole` (see stores/auth.ts).
//
// DEFENSE-IN-DEPTH (T-14-09): client-side role hiding is NOT the authorization
// control — the SERVER (requireAdmin) is the source of truth. A member who
// bypasses the UI still hits a server-enforced 403/404 on any mutation.

import { computed, type ComputedRef } from 'vue'
import { useAuthStore } from '@/stores/auth'

export interface UseRole {
  isAdmin: ComputedRef<boolean>
}

export function useRole(): UseRole {
  const auth = useAuthStore()
  const isAdmin = computed(() => auth.effectiveRole === 'admin')
  return { isAdmin }
}
