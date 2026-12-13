// Package evals implements Guild Hall's WP-508 [PROP-A8] model-change evaluation harness:
// loads golden task suites from `ops/evals/<project_type>/NNN.yaml` (20 tasks each for `backend`,
// `mobile`, `web`), executes candidate and baseline Model A/B bindings against the Hermes
// `coordinator-staging` profile port (never making direct model calls from guildd per §0.2 rule 2),
// evaluates test/file/tool-error pass criteria, persists `eval_run` rows in SQLite, and produces a
// side-by-side baseline vs candidate ComparisonReport that gates Model A/B rebinding before Save.
//
// Component: C8 / Hermes staging evaluation harness (`evals`)
// Spec: Master Plan Part 23.8 [PROP-A8], Part 20.0 (R1); Dev Plan §0.2 rule 2, §22.8 WP-508; ADR 0440.
// Package boundaries (AGENTS.md §4): never calls models directly from guildd, never writes directly
// to SQLite table `alert`, never reads `role_grant` or `hub_setting` directly, and never calls `os.RemoveAll`.
package evals
