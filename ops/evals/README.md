# Guild Hall Model-Change Evaluation Golden Tasks (WP-508 / PROP-A8)

This directory holds the 20 golden evaluation tasks per project type (`backend`, `mobile`, `web`)
consumed by `backend/internal/evals` before rebinding Model A or Model B in P19 › Providers and models.

## Structure

- `backend/001.yaml` – `020.yaml`: 20 Go / SQLite / security / concurrency backend tasks.
- `mobile/001.yaml` – `020.yaml`: 20 iOS / Android stream, biometric, offline, and a11y tasks.
- `web/001.yaml` – `020.yaml`: 20 H5 / TV wall / conformance / i18n / accessibility web tasks.

## Execution

The harness invokes Hermes `coordinator-staging` (and `coder` for Model B) through `evals.Evaluator`
without direct model calls from `guildd` (Dev Plan §0.2 rule 2). Side-by-side baseline vs candidate
results are persisted in `eval_run` and presented to the admin before Save.
