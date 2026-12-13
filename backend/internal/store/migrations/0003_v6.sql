-- 0003_v6.sql  Guild Hall v6 (Dev Plan §3.5.1, R52; Master Plan C9 V6-16).
-- The runner executes this file in one transaction with foreign_keys OFF, runs PRAGMA foreign_key_check
-- before commit (any row fails the migration) and turns foreign keys on again (SQLite table rebuild
-- procedure). Deviations from the Dev Plan §3.5.1 text are listed in ADR 0021.

-- ---------- V6-1 roles and owner ----------
ALTER TABLE role_grant ADD COLUMN expires_at INTEGER;          -- NULL = no expiry
ALTER TABLE role_grant ADD COLUMN reason TEXT;                 -- required by the API for new grants
-- role_grant.at (0001) is the granted_at time and keeps its name.
CREATE INDEX role_grant_role ON role_grant(role, scope);
CREATE INDEX role_grant_expiry ON role_grant(expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE hub_owner (
  id INTEGER PRIMARY KEY CHECK (id = 1),                       -- exactly one row [DC]
  member_id TEXT NOT NULL REFERENCES member(id),
  since INTEGER NOT NULL,
  transferred_from TEXT REFERENCES member(id)
);

CREATE TABLE ownership_transfer (                              -- [DC] pending transfers (V6-1, 24 h to accept)
  id TEXT PRIMARY KEY,                                         -- otr_<ulid>
  from_member_id TEXT NOT NULL REFERENCES member(id),
  to_member_id TEXT NOT NULL REFERENCES member(id),
  started_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('pending','accepted','cancelled','expired')),
  resolved_at INTEGER
);
CREATE UNIQUE INDEX ownership_transfer_one_pending ON ownership_transfer(state) WHERE state = 'pending';

CREATE TABLE two_person_request (                              -- [DC] V6-1 two-person actions
  id TEXT PRIMARY KEY,                                         -- tpr_<ulid>
  action TEXT NOT NULL CHECK (action IN ('grant_super_admin','revoke_super_admin','ownership_transfer',
        'signing_maintenance','delete_organization','rotate_hub_age_identity',
        'replace_archive_credentials','replace_backup_credentials','revoke_last_release_manager')),
  target TEXT NOT NULL,
  payload_json TEXT NOT NULL DEFAULT '{}',                     -- never a secret value (secret_ref only)
  initiator_id TEXT NOT NULL REFERENCES member(id),
  initiated_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  needs_super_admin INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL CHECK (state IN ('pending','confirmed','cancelled','expired','solo_delayed','done','failed')),
  second_id TEXT REFERENCES member(id),
  second_at INTEGER,
  solo_due_at INTEGER,
  result TEXT,
  CHECK (second_id IS NULL OR second_id <> initiator_id)
);
CREATE UNIQUE INDEX two_person_one_open ON two_person_request(action, target)
  WHERE state IN ('pending','solo_delayed');

-- Move the v5 owner grant to the owner designation (R3, R52, R56).
INSERT INTO hub_owner (id, member_id, since, transferred_from)
  SELECT 1, member_id, COALESCE(at, CAST(strftime('%s','now') AS INTEGER) * 1000), NULL
  FROM role_grant WHERE role = 'owner' ORDER BY at LIMIT 1;
INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at, reason)
  SELECT member_id, 'super_admin', 'all', 'migration:0003_v6',
         CAST(strftime('%s','now') AS INTEGER) * 1000, 'v5 owner becomes super_admin with the owner designation'
  FROM role_grant WHERE role = 'owner';
DELETE FROM role_grant WHERE role = 'owner';
-- v3 to v5 executive as a variant of lead becomes the separate executive add-on with scope all (R29).
INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at, reason)
  SELECT DISTINCT member_id, 'executive', 'all', 'migration:0003_v6',
         CAST(strftime('%s','now') AS INTEGER) * 1000, 'v5 executive variant becomes the executive add-on'
  FROM role_grant WHERE role = 'executive' AND scope <> 'all';
DELETE FROM role_grant WHERE role = 'executive' AND scope <> 'all';
-- release_manager is hub-wide in v6 (R29; Master Plan C9 0003 [A]).
INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at, reason)
  SELECT DISTINCT member_id, 'release_manager', 'all', 'migration:0003_v6',
         CAST(strftime('%s','now') AS INTEGER) * 1000, 'v6: release_manager is hub-wide'
  FROM role_grant WHERE role = 'release_manager' AND scope <> 'all';
DELETE FROM role_grant WHERE role = 'release_manager' AND scope <> 'all';

CREATE TRIGGER role_grant_role_valid BEFORE INSERT ON role_grant
  WHEN NEW.role NOT IN ('member','builder','developer','lead','dept_lead','executive','release_manager','admin','super_admin')
  BEGIN SELECT RAISE(ABORT, 'role_invalid'); END;
CREATE TRIGGER role_grant_role_valid_upd BEFORE UPDATE OF role ON role_grant
  WHEN NEW.role NOT IN ('member','builder','developer','lead','dept_lead','executive','release_manager','admin','super_admin')
  BEGIN SELECT RAISE(ABORT, 'role_invalid'); END;

-- ---------- V6-3 members ----------
-- member.status exists since 0001 (free text); v6 fixes its values to invited, active, deactivated.
UPDATE member SET status = CASE
    WHEN status IN ('invited','active','deactivated') THEN status
    WHEN status IN ('disabled','removed','left','inactive') THEN 'deactivated'
    ELSE 'active' END;
CREATE TRIGGER member_status_valid BEFORE INSERT ON member
  WHEN NEW.status NOT IN ('invited','active','deactivated')
  BEGIN SELECT RAISE(ABORT, 'member_status_invalid'); END;
CREATE TRIGGER member_status_valid_upd BEFORE UPDATE OF status ON member
  WHEN NEW.status NOT IN ('invited','active','deactivated')
  BEGIN SELECT RAISE(ABORT, 'member_status_invalid'); END;
ALTER TABLE member ADD COLUMN provisioned_by TEXT;             -- member id, or 'guildctl-init', or NULL for v5 rows
ALTER TABLE member ADD COLUMN provisioned_at INTEGER;          -- [DC]
ALTER TABLE member ADD COLUMN department_id TEXT;              -- Feishu open_department_id
ALTER TABLE member ADD COLUMN feishu_union_id TEXT;            -- [DC] V6-3 stores open_id and union_id
ALTER TABLE member ADD COLUMN deactivated_at INTEGER;          -- [DC]
ALTER TABLE member ADD COLUMN deactivated_by TEXT;             -- [DC]
ALTER TABLE member ADD COLUMN crash_reports INTEGER NOT NULL DEFAULT 1;   -- [DC] member switch me.crash_reports (V6-7), default on
ALTER TABLE member ADD COLUMN version INTEGER NOT NULL DEFAULT 1;         -- [DC] for UpdateMember expected_version
CREATE INDEX member_status ON member(status);
CREATE UNIQUE INDEX member_union_id ON member(feishu_union_id) WHERE feishu_union_id IS NOT NULL;

ALTER TABLE device ADD COLUMN reauth_pubkey TEXT;              -- [DC] P-256 public key for emergency-action re-auth
ALTER TABLE device ADD COLUMN reauth_at INTEGER;               -- [DC] H5 fresh Feishu re-auth time

CREATE TABLE handover (
  id TEXT PRIMARY KEY,                                         -- hnd_<ulid>
  member_id TEXT NOT NULL REFERENCES member(id),
  reason TEXT NOT NULL CHECK (reason IN ('deactivation','role_removed','manual')),
  started_by TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('open','completed')) DEFAULT 'open',
  completed_at INTEGER
);
CREATE INDEX handover_member ON handover(member_id, state);
CREATE TABLE handover_item (
  id TEXT PRIMARY KEY,                                         -- hni_<ulid>
  handover_id TEXT NOT NULL REFERENCES handover(id),
  kind TEXT NOT NULL CHECK (kind IN ('automation','approval','signoff','on_duty_slot','provider_login',
        'wall_pairing','lock','devinfo_recipient','feishu_group','build_node')),
  ref TEXT NOT NULL,                                           -- id of the owned thing
  summary TEXT NOT NULL,
  suggested_to TEXT,
  state TEXT NOT NULL CHECK (state IN ('todo','reassigned','closed','waived')) DEFAULT 'todo',
  resolved_to TEXT,
  resolved_by TEXT,
  resolved_at INTEGER,
  note TEXT
);
CREATE INDEX handover_item_open ON handover_item(handover_id, state);

-- ---------- V6-2 on-duty and alerts ----------
CREATE TABLE on_duty_roster (
  id TEXT PRIMARY KEY,                                         -- odr_<ulid>
  name TEXT NOT NULL,
  timezone TEXT NOT NULL DEFAULT 'hub_local',
  rotation TEXT NOT NULL CHECK (rotation IN ('weekly','custom')) DEFAULT 'weekly',
  handoff_time TEXT NOT NULL DEFAULT '09:00',                  -- HH:MM in timezone
  rotation_json TEXT NOT NULL DEFAULT '{}',                    -- [DC] weekly: {"start_date","primary":[ids],"backup":[ids]}
  enabled INTEGER NOT NULL DEFAULT 1,
  version INTEGER NOT NULL DEFAULT 1,
  updated_by TEXT,
  updated_at INTEGER
);
CREATE TABLE on_duty_slot (
  id TEXT PRIMARY KEY,                                         -- ods_<ulid> [DC]
  roster_id TEXT NOT NULL REFERENCES on_duty_roster(id),
  member_id TEXT NOT NULL REFERENCES member(id),
  kind TEXT NOT NULL CHECK (kind IN ('primary','backup')),
  starts_at INTEGER NOT NULL,
  ends_at INTEGER NOT NULL,
  CHECK (ends_at > starts_at)
);
CREATE INDEX on_duty_slot_time ON on_duty_slot(roster_id, kind, starts_at, ends_at);
CREATE INDEX on_duty_slot_member ON on_duty_slot(member_id, ends_at);

-- Only internal/alerts creates rows here (alerts.Raise).
CREATE TABLE alert (
  id TEXT PRIMARY KEY,                                         -- alr_<ulid>
  kind TEXT NOT NULL,                                          -- Dev Plan §3.14
  severity TEXT NOT NULL CHECK (severity IN ('info','warning','critical')),
  source TEXT NOT NULL,                                        -- source component
  subject_ref TEXT,
  title_key TEXT NOT NULL,                                     -- [DC] i18n key
  params_json TEXT NOT NULL DEFAULT '{}',                      -- [DC]
  created_at INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL,                               -- [DC] for the 30-minute dedupe window
  routed_to TEXT,
  escalation_level INTEGER NOT NULL DEFAULT 0,                 -- [DC] 0 primary, 1 backup, 2 all admins
  next_escalation_at INTEGER,                                  -- [DC]
  assigned_to TEXT,
  acked_by TEXT,
  acked_at INTEGER,
  resolved_at INTEGER,
  resolved_by TEXT,                                            -- member id or 'system'
  note TEXT,
  dedupe_key TEXT NOT NULL,
  count INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX alert_open ON alert(resolved_at, severity, created_at);
CREATE UNIQUE INDEX alert_dedupe_open ON alert(dedupe_key) WHERE resolved_at IS NULL;
CREATE INDEX alert_escalation ON alert(next_escalation_at) WHERE acked_at IS NULL AND resolved_at IS NULL;

-- ---------- V6-7 privacy and diagnostics ----------
CREATE TABLE privacy_notice (
  version INTEGER PRIMARY KEY,
  text_en TEXT NOT NULL,
  text_zh TEXT NOT NULL,                                       -- zh-Hans text (R22)
  published_at INTEGER NOT NULL,
  published_by TEXT NOT NULL
);
CREATE TABLE privacy_ack (
  member_id TEXT NOT NULL REFERENCES member(id),
  version INTEGER NOT NULL REFERENCES privacy_notice(version),
  acked_at INTEGER NOT NULL,
  client TEXT NOT NULL,                                        -- platform and app version
  device_id TEXT,
  PRIMARY KEY (member_id, version)
);
CREATE TABLE client_error (                                    -- not in 0002 (PROP-A15 had no table there)
  id TEXT PRIMARY KEY,                                         -- cer_<ulid>
  member_id TEXT NOT NULL REFERENCES member(id),
  platform TEXT NOT NULL CHECK (platform IN ('macos','windows','ios','ipados','android','h5','tvos')),
  app_version TEXT NOT NULL,
  build TEXT NOT NULL,
  os_version TEXT,
  device_class TEXT,                                           -- [DC] V6-7 field list
  kind TEXT NOT NULL CHECK (kind IN ('crash','hang','unhandled_error')),
  error_code TEXT,                                             -- [DC] V6-7 field list
  stack_hash TEXT NOT NULL,
  stack TEXT,                                                  -- never message text or tokens
  symbolicated INTEGER NOT NULL DEFAULT 0,                     -- [DC]
  created_at INTEGER NOT NULL
);
CREATE INDEX client_error_member ON client_error(member_id, created_at);
CREATE INDEX client_error_stack ON client_error(stack_hash, created_at);
CREATE INDEX client_error_age ON client_error(created_at);

-- ---------- V6-8 storage, archive and backups ----------
CREATE TABLE archive_remote (
  id INTEGER PRIMARY KEY CHECK (id = 1),                       -- one per hub
  url TEXT NOT NULL,                                           -- repo_per_project: template containing {project}
  auth_kind TEXT NOT NULL CHECK (auth_kind IN ('ssh_deploy_key','https_token')),
  secret_ref TEXT,                                             -- under secrets/; never returned by any RPC
  ssh_public_key TEXT,                                         -- [DC] shown to copy into the Git host
  host_key_pin TEXT,                                           -- [DC] SSH host key pinned on first successful test
  layout TEXT NOT NULL CHECK (layout IN ('repo_per_project','single_repo')),
  branch_template TEXT NOT NULL DEFAULT 'archive/{project}',   -- used by single_repo
  last_push_at INTEGER,
  lag_seconds INTEGER,
  status TEXT NOT NULL CHECK (status IN ('unconfigured','untested','ok','failing')) DEFAULT 'untested',
  last_test_at INTEGER,                                        -- [DC]
  last_test_result TEXT,                                       -- [DC] JSON of the check list
  version INTEGER NOT NULL DEFAULT 1,
  updated_by TEXT,
  updated_at INTEGER
);
CREATE TABLE archive_push_state (                              -- [DC] per-project push state behind lag_seconds
  project_id TEXT PRIMARY KEY REFERENCES project(id),
  last_pushed_commit TEXT,
  last_push_at INTEGER,
  oldest_unpushed_at INTEGER,
  consecutive_failures INTEGER NOT NULL DEFAULT 0,
  last_error TEXT
);
CREATE TABLE backup_target (
  id TEXT PRIMARY KEY,                                         -- bkt_<ulid>
  name TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL CHECK (kind IN ('external_disk','nas','s3','git')),
  config_json TEXT NOT NULL,                                   -- non-secret fields per kind
  secret_ref TEXT,
  recipients_json TEXT NOT NULL DEFAULT '[]',                  -- extra age recipients; hub and break-glass are always added
  enabled INTEGER NOT NULL DEFAULT 1,
  last_test_at INTEGER,
  last_test_result TEXT,
  last_backup_at INTEGER,
  last_restore_test_at INTEGER,
  last_restore_test_result TEXT,
  created_by TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  version INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER
);

-- ---------- V6-9 cloud runners ----------
CREATE TABLE cloud_runner (
  id TEXT PRIMARY KEY,                                         -- clr_<ulid>
  name TEXT NOT NULL UNIQUE,
  provider TEXT NOT NULL CHECK (provider IN ('github_actions','other')),
  repository TEXT NOT NULL,
  labels_json TEXT NOT NULL DEFAULT '[]',                      -- V6-9 "runner labels"
  secret_ref TEXT,                                             -- token
  cost_per_minute_note TEXT,                                   -- display only
  spend_cap_micro INTEGER,                                     -- NULL = no cap (default, Q6); no default value
  enabled INTEGER NOT NULL DEFAULT 0,
  last_test_at INTEGER,
  last_test_result TEXT,
  created_by TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  version INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER
);

-- ---------- V6-11 developer accounts and checklists ----------
CREATE TABLE developer_account (
  id TEXT PRIMARY KEY,                                         -- dva_<ulid>
  platform TEXT NOT NULL CHECK (platform IN ('apple','google_play')),
  account_key TEXT NOT NULL,                                   -- [DC] Apple team ID or Play developer account ID
  fields_json TEXT NOT NULL DEFAULT '{}',                      -- never a secret: devinfo paths only
  status TEXT NOT NULL CHECK (status IN ('unconfigured','configured','confirmed','failed')) DEFAULT 'unconfigured',
  last_check_at INTEGER,
  last_check_result TEXT,
  confirmed_by TEXT,
  confirmed_at INTEGER,
  version INTEGER NOT NULL DEFAULT 1,
  updated_by TEXT,
  updated_at INTEGER,
  UNIQUE (platform, account_key)
);
CREATE TABLE checklist_run (
  id TEXT PRIMARY KEY,                                         -- chk_<ulid>
  kind TEXT NOT NULL CHECK (kind IN ('add_app','add_release_manager','remove_release_manager','ownership_transfer')),
  subject TEXT NOT NULL,
  started_by TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('running','done','failed','cancelled')) DEFAULT 'running',
  ended_at INTEGER                                             -- [DC]
);
CREATE TABLE checklist_step (
  run_id TEXT NOT NULL REFERENCES checklist_run(id),
  idx INTEGER NOT NULL,                                        -- V6-11 "index" (a reserved word in SQL)
  key TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('todo','running','done','failed','skipped')) DEFAULT 'todo',
  detail TEXT,
  updated_at INTEGER,
  PRIMARY KEY (run_id, idx)
);

-- ---------- V6-13 to V6-16 hub settings, walls, queue ----------
-- Storage for the settings registry (Dev Plan §3.13). Only internal/settings reads this table.
CREATE TABLE hub_setting (
  key TEXT PRIMARY KEY,
  value_json TEXT NOT NULL,
  version INTEGER NOT NULL DEFAULT 1,
  updated_by TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);

-- Seeded defaults (WP-013 step 6, R52, Master Plan C9). The window seed is enabled; whether it is active
-- is derived at run time by buildq (R37: 8 GB hub, no heavy-capable node, no enabled cloud runner).
INSERT OR IGNORE INTO hub_setting (key, value_json, version, updated_by, updated_at) VALUES
  ('buildq.exclusive_window',
   '{"enabled":true,"start":"01:00","end":"05:00","days":["mon","tue","wed","thu","fri","sat","sun"],"tz":"hub_local"}',
   1, 'migration:0003_v6', CAST(strftime('%s','now') AS INTEGER) * 1000),
  ('turn.queue.merge_same_sender', 'false', 1, 'migration:0003_v6', CAST(strftime('%s','now') AS INTEGER) * 1000),
  ('diagnostics.crash_reports.enabled', 'true', 1, 'migration:0003_v6', CAST(strftime('%s','now') AS INTEGER) * 1000),
  ('diagnostics.retention_days', '90', 1, 'migration:0003_v6', CAST(strftime('%s','now') AS INTEGER) * 1000),
  ('privacy.prompt_retention_days', '180', 1, 'migration:0003_v6', CAST(strftime('%s','now') AS INTEGER) * 1000),
  ('privacy.active_time.enabled', 'true', 1, 'migration:0003_v6', CAST(strftime('%s','now') AS INTEGER) * 1000),
  ('signing.windows.provider', '"none"', 1, 'migration:0003_v6', CAST(strftime('%s','now') AS INTEGER) * 1000),
  ('distribution.android.play_internal', 'false', 1, 'migration:0003_v6', CAST(strftime('%s','now') AS INTEGER) * 1000);

-- wall_device: rebuilt so that mode has the default 'full' and a CHECK (R51), plus the two v6 columns.
-- An explicit v5 'summary' or 'ambient' choice is kept; NULL and unknown values become 'full'.
CREATE TABLE wall_device_v6 (
  id TEXT PRIMARY KEY,
  name TEXT,
  scope TEXT,
  mode TEXT NOT NULL DEFAULT 'full' CHECK (mode IN ('full','summary','ambient')),
  token_hash TEXT,
  paired_by TEXT,
  last_seen INTEGER,
  ambient_start TEXT,                                          -- HH:MM hub local, NULL = no daily switch
  app_version TEXT
);
INSERT INTO wall_device_v6 (id, name, scope, mode, token_hash, paired_by, last_seen)
  SELECT id, name, scope,
         CASE WHEN mode IN ('full','summary','ambient') THEN mode ELSE 'full' END,
         token_hash, paired_by, last_seen
  FROM wall_device;
DROP TABLE wall_device;
ALTER TABLE wall_device_v6 RENAME TO wall_device;

ALTER TABLE build_job ADD COLUMN eta_at INTEGER;               -- NULL when fewer than 3 samples (V6-14)
ALTER TABLE build_job ADD COLUMN node_required INTEGER NOT NULL DEFAULT 0;   -- [DC] Dev Plan §4.11
ALTER TABLE build_job ADD COLUMN manual_window_by TEXT;        -- [DC] who started "Run heavy jobs now" for this job
ALTER TABLE build_job ADD COLUMN manual_window_at INTEGER;     -- [DC]

-- V6-10: build nodes may also be Linux (Android-only). The 0002 CHECK allows only macos and windows,
-- so the table is rebuilt (SQLite cannot alter a CHECK). Columns as Dev Plan §20.13.
CREATE TABLE build_nodes_v6 (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  owner_member_id TEXT NOT NULL REFERENCES member(id),
  os TEXT NOT NULL CHECK (os IN ('macos','windows','linux')),
  capabilities_json TEXT NOT NULL DEFAULT '[]',
  trusted_signing INTEGER NOT NULL DEFAULT 0,
  token_hash TEXT,
  last_seen_at INTEGER,
  state TEXT NOT NULL CHECK (state IN ('pending','registered','online','offline','draining','disabled','revoked')),
  arch TEXT, version TEXT, token_expires_at INTEGER,
  cert_sha256 TEXT, cert_not_after INTEGER, boot_id TEXT,
  resources_json TEXT, created_by TEXT, created_at INTEGER NOT NULL, version_row INTEGER NOT NULL DEFAULT 1,
  health_json TEXT                                             -- [DC] last health summary (V6-10)
);
INSERT INTO build_nodes_v6 (id, name, owner_member_id, os, capabilities_json, trusted_signing, token_hash, last_seen_at,
  state, arch, version, token_expires_at, cert_sha256, cert_not_after, boot_id, resources_json, created_by, created_at, version_row)
  SELECT id, name, owner_member_id, os, capabilities_json, trusted_signing, token_hash, last_seen_at,
  state, arch, version, token_expires_at, cert_sha256, cert_not_after, boot_id, resources_json, created_by, created_at, version_row
  FROM build_nodes;
DROP TABLE build_nodes;
ALTER TABLE build_nodes_v6 RENAME TO build_nodes;

-- Budgets (Q6, R50): NULL = Unlimited. 0001 columns are already nullable without a default; v6 removes
-- placeholder caps of 0 written by v5 seeds or tests, because no hub has a deliberate cap of 0 [A].
UPDATE thread SET budget_cap_micro = NULL WHERE budget_cap_micro = 0;
DELETE FROM budget WHERE cap_micro IS NULL OR cap_micro = 0;
