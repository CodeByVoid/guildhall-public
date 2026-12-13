-- 0004_project_version.sql  Persist optimistic-concurrency version on `project` (Dev Plan §2.3).
-- Existing rows default to version = 1; ProjectService.UpdateProject performs a transactional
-- compare-and-swap (`WHERE id = ? AND version = ?`) and atomically increments `version`.

ALTER TABLE project ADD COLUMN version INTEGER NOT NULL DEFAULT 1;
