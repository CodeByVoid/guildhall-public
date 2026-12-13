// Package reducers implements the deterministic Go reference stream reducers for every Guild Hall
// stream topic (thread, project, me, buildq, job, hub, team, wall, signing).
//
// Every reducer is a pure, immutable function from (state, *guildhallv1.ServerFrame) to the next
// state. All native clients (Swift, Kotlin, C#, TypeScript) validate their own reducers against the
// conformance fixtures in contracts/conformance/ produced by this package.
//
// Component: C2 stream / C35 shared client contract layer.
// Spec: Dev Plan §2.4, §2.5, §2.7, §18.1, §0.4 (R16, R48, R50, R51, R53, R56); built by WP-010.
// Decisions: docs/decisions/0014-stream-events-and-hubstatus.md,
// docs/decisions/0055-conformance-format-and-reference-reducers.md.
package reducers
