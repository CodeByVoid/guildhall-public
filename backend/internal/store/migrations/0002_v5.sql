-- 0002_v5.sql  Guild Hall v5 additions (R17; Dev Plan §20.13, §21.12; Master Plan C9 and Part 22.14).
-- The migration runner wraps this file in one transaction and records it in schema_migrations.
-- Column sets that differ between the sections follow the Dev Plan (ADR 0021).

-- ---------- devinfo and signing (Dev Plan §21.12, Master Plan Part 22.14) ----------
CREATE TABLE devinfo_pins (
  team_id TEXT PRIMARY KEY,                                     -- 'default': one Guild Hall team per hub [DC]
  commit_sha TEXT NOT NULL,
  pinned_by TEXT NOT NULL REFERENCES member(id),
  pinned_at INTEGER NOT NULL,
  verify_job_id TEXT NOT NULL REFERENCES build_job(id),
  match_commits TEXT                                            -- JSON per Apple team [DC]
);

CREATE TABLE signing_events (
  id TEXT PRIMARY KEY,
  job_id TEXT NOT NULL,
  initiator_id TEXT NOT NULL,
  commit_sha TEXT NOT NULL,
  files_json TEXT NOT NULL,
  purpose TEXT NOT NULL,
  result TEXT NOT NULL,
  at INTEGER NOT NULL
);
CREATE INDEX signing_events_at ON signing_events(at);

CREATE TABLE build_counters (
  counter_key TEXT PRIMARY KEY,
  next_value INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE credential_expiries (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  path TEXT NOT NULL,
  expires_at INTEGER,
  notified_levels TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE signing_session (
  job_id TEXT PRIMARY KEY,
  node_id TEXT,
  state TEXT NOT NULL,                                          -- open, ready, cleaned, cleanup_incomplete [DC]
  opened_at INTEGER NOT NULL,
  closed_at INTEGER
);

CREATE TABLE signing_tickets (
  id TEXT PRIMARY KEY,                                          -- stk_<ulid>
  job_id TEXT,
  issued_at INTEGER,
  expires_at INTEGER,
  redeemed_at INTEGER
);

-- ---------- build nodes (Dev Plan §20.13) ----------
CREATE TABLE build_nodes (
  id TEXT PRIMARY KEY,                                          -- nod_<ulid>
  name TEXT NOT NULL UNIQUE,
  owner_member_id TEXT NOT NULL REFERENCES member(id),
  os TEXT NOT NULL CHECK (os IN ('macos','windows')),           -- 0003_v6 adds linux
  capabilities_json TEXT NOT NULL DEFAULT '[]',
  trusted_signing INTEGER NOT NULL DEFAULT 0,
  token_hash TEXT,                                              -- one-time registration token hash; NULL after use
  last_seen_at INTEGER,
  state TEXT NOT NULL CHECK (state IN ('pending','registered','online','offline','draining','disabled','revoked')),
  arch TEXT,
  version TEXT,
  token_expires_at INTEGER,
  cert_sha256 TEXT,
  cert_not_after INTEGER,
  boot_id TEXT,
  resources_json TEXT,
  created_by TEXT,
  created_at INTEGER NOT NULL,
  version_row INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE build_node_revoked (
  cert_sha256 TEXT PRIMARY KEY,
  node_id TEXT,
  revoked_by TEXT,
  reason TEXT,
  at INTEGER
);

-- One row per release sign-off or signing_maintenance approval (Dev Plan §19, Master Plan Part 22.10).
CREATE TABLE job_approval (
  job_id TEXT,
  approver_id TEXT,
  role TEXT,
  at INTEGER,
  PRIMARY KEY (job_id, approver_id)
);

-- ---------- build_job columns (R17, Master Plan Part 22.14, Dev Plan §19) ----------
-- signing_summary is the "Signed with: …" text that WP-013 step 3 calls signed_with (R17 name wins).
ALTER TABLE build_job ADD COLUMN resource_class TEXT NOT NULL DEFAULT 'standard';  -- light | standard | heavy
ALTER TABLE build_job ADD COLUMN needs TEXT;                                       -- JSON
ALTER TABLE build_job ADD COLUMN route TEXT;                                       -- hub | node:<id> | cloud:<id> | window
ALTER TABLE build_job ADD COLUMN ran_on TEXT;
ALTER TABLE build_job ADD COLUMN node_id TEXT;
ALTER TABLE build_job ADD COLUMN wait_reason TEXT;
ALTER TABLE build_job ADD COLUMN detached INTEGER NOT NULL DEFAULT 0;
ALTER TABLE build_job ADD COLUMN needs_signing INTEGER NOT NULL DEFAULT 0;
ALTER TABLE build_job ADD COLUMN signing TEXT;                                     -- JSON of the signing option, no secrets
ALTER TABLE build_job ADD COLUMN devinfo_commit TEXT;
ALTER TABLE build_job ADD COLUMN build_number INTEGER;
ALTER TABLE build_job ADD COLUMN approval_ref_id TEXT;
ALTER TABLE build_job ADD COLUMN retry_of TEXT;
ALTER TABLE build_job ADD COLUMN end_reason TEXT;                                  -- lower_snake reasons (R1)
ALTER TABLE build_job ADD COLUMN signing_summary TEXT;
CREATE INDEX build_job_node ON build_job(node_id, state);
-- build_job.state gains 'Held'; work_order.state gains 'held'; role_grant.role gains 'release_manager'
-- (values only, no DDL).

-- ---------- hub profile and metrics (Master Plan Part 22.14 [DC], Part 21) ----------
CREATE TABLE hub_profile_history (
  at INTEGER PRIMARY KEY,
  profile TEXT NOT NULL,
  disk_class TEXT NOT NULL,
  memsize_bytes INTEGER NOT NULL,
  data_volume_bytes INTEGER NOT NULL,
  forced INTEGER NOT NULL,
  refused_value TEXT
);

CREATE TABLE metrics_daily (
  day TEXT PRIMARY KEY,
  swapout_bytes INTEGER,
  peak_swap_used INTEGER,
  peak_compressed INTEGER
);

-- ---------- store, policy, budgets, blobs, secret scanning (Master Plan C9) ----------
CREATE TABLE policy_version (
  file TEXT PRIMARY KEY,
  version INTEGER NOT NULL,
  sha256 TEXT NOT NULL,
  loaded_at INTEGER NOT NULL,
  updated_by TEXT
);

-- Rows exist only for scopes with a cap set (R50).
CREATE TABLE budget_alert (
  scope_kind TEXT,
  scope_id TEXT,
  period TEXT,
  level INTEGER,
  sent_at INTEGER,
  PRIMARY KEY (scope_kind, scope_id, period, level)
);

CREATE TABLE blob (
  sha256 TEXT PRIMARY KEY,
  size INTEGER NOT NULL,
  class TEXT NOT NULL,
  refs INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  last_ref_at INTEGER
) WITHOUT ROWID;

CREATE TABLE secret_scan_finding (
  id TEXT PRIMARY KEY,
  repository_id TEXT,
  thread_id TEXT,
  commit_sha TEXT,
  rule_id TEXT,
  file TEXT,
  line INTEGER,
  match_sha256 TEXT,                                            -- hash only, never the matched text
  state TEXT NOT NULL,
  at INTEGER
);

CREATE UNIQUE INDEX turn_live ON turn(thread_id) WHERE state IN ('Starting','Running','Steering');

-- ---------- locale (R22) ----------
UPDATE member SET language = 'zh-Hans' WHERE language = 'zh-CN';
