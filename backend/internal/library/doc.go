// Package library implements Guild Hall's LibraryService (P12/P13): available agent profiles,
// project/hub skills, reusable versioned prompt and workflow templates with project/org scoping,
// tags, search, instantiation into threads and automations, and P12 prompt statistics.
//
// Component: library (Guild Hall backend)
// Spec: Master Plan 2.1 (P12), Part 6 (`prompt_item`), Part 8.1 (D2 private threads);
// Dev Plan §2.3 (`LibraryService`), §22 WP-302.
// Building package: WP-302.
//
// Architectural invariants enforced by this package (Dev Plan §0.2, §16.10, AGENTS.md §3-§4):
//   - Strict D2 private-thread isolation: private thread messages, text, and IDs are NEVER
//     included in project/org prompt libraries, P12 prompt statistics, or recent_thread_ids for
//     any role (owner and super_admin included). Source SQL queries filter `visibility = 'shared'`
//     before aggregation.
//   - Package boundaries: never calls os.RemoveAll, never queries role_grant or hub_setting
//     directly, and never writes to SQLite table `alert` or sends direct Feishu notifications.
package library
