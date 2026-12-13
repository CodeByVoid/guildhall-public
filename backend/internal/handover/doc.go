// Package handover implements V6 handover checklists, automatic owned-resource discovery,
// item resolution (reassign, close, waive), overdue reminder sweeps, and Connect RPC handlers
// for AdminService.GetHandover and AdminService.ResolveHandoverItem (R31).
//
// Component: C7 identity, RBAC and policy (handover checklists).
// Spec: Master Plan 3.10, 7.13, 8.3, 8.9, Part 20 C7, Part 22.18; Dev Plan §3.4, §22 WP-183.
// Built by: WP-183.
package handover
