// Level-E emergency action guard and types for H5 P18 Admin · Hub and operations
// (Dev Plan §11.12, §14.1, §22 WP-162, WP-195; Master Plan Part 20 R36, R47, C32).
//
// Strict invariants enforced here:
//   1. Emergency actions are NEVER queued offline (never touch outboxStore / IndexedDB).
//   2. Every emergency action requires explicit confirmation AND fresh Feishu re-authentication (< 5 min).
//   3. Releasing Kill Switch for scope "all" requires `super_admin` or `owner`.
//   4. Non-admins cannot execute any emergency action.

export const REAUTH_MAX_AGE_MS = 5 * 60_000; // 5 minutes (Dev Plan §11.12, R36)

export type EmergencyActionPayload =
  | { readonly kind: 'ack_alert'; readonly alertId: string; readonly alertTitle: string }
  | { readonly kind: 'assign_alert'; readonly alertId: string; readonly alertTitle: string; readonly toMemberId: string }
  | { readonly kind: 'resolve_alert'; readonly alertId: string; readonly alertTitle: string; readonly note: string }
  | { readonly kind: 'pause_queue'; readonly reason: string }
  | { readonly kind: 'resume_queue' }
  | { readonly kind: 'run_heavy_now'; readonly reason: string }
  | { readonly kind: 'drain_node'; readonly nodeId: string; readonly nodeName: string }
  | { readonly kind: 'enable_node'; readonly nodeId: string; readonly nodeName: string }
  | { readonly kind: 'kill_switch_on'; readonly scope: string; readonly includeBuildIntake: boolean; readonly reason: string }
  | { readonly kind: 'kill_switch_off'; readonly scope: string; readonly reason: string }
  | { readonly kind: 'stop_executor'; readonly executorId: string; readonly backend: string; readonly reason: string };

export interface EmergencyGuardContext {
  readonly isOnline: boolean;
  readonly isAdmin: boolean;
  readonly isSuperAdminOrOwner: boolean;
  readonly hasFreshReauth: boolean;
}

export type EmergencyGuardDecision =
  | { readonly allowed: true }
  | {
      readonly allowed: false;
      readonly reason: 'offline' | 'not_admin' | 'super_admin_required' | 'reauth_required';
    };

/**
 * Evaluate all pre-flight Level-E emergency action invariants before issuing an online RPC.
 * Returns `{ allowed: false, reason }` whenever offline, unauthorized, or missing fresh re-auth.
 * NEVER queues anything into any outbox.
 */
export function evaluateEmergencyGuard(
  action: EmergencyActionPayload,
  ctx: EmergencyGuardContext
): EmergencyGuardDecision {
  // Rule 1: Offline / hub unreachable ALWAYS refuses immediately (NEVER queued offline).
  if (!ctx.isOnline) {
    return { allowed: false, reason: 'offline' };
  }
  // Rule 2: Must hold admin/super_admin/owner role.
  if (!ctx.isAdmin) {
    return { allowed: false, reason: 'not_admin' };
  }
  // Rule 3: Releasing Kill Switch scope "all" requires super_admin or owner (R29/R36).
  if (action.kind === 'kill_switch_off' && (action.scope === 'all' || action.scope.trim() === '')) {
    if (!ctx.isSuperAdminOrOwner) {
      return { allowed: false, reason: 'super_admin_required' };
    }
  }
  // Rule 4: Fresh Feishu re-authentication (< 5 min old) required (R36 / §11.12).
  if (!ctx.hasFreshReauth) {
    return { allowed: false, reason: 'reauth_required' };
  }
  return { allowed: true };
}
