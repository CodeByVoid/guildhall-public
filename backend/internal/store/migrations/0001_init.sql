-- 0001_init.sql  Guild Hall base schema (Dev Plan §3.5, Master Plan Part 6).
-- IDs are prefixed text ULIDs; times are integer milliseconds UTC.
-- The migration runner wraps this file in one transaction and records it in schema_migrations.
-- Locale: the Chinese default is zh-Hans (R22), never zh-CN.

-- ---------- organizations, members, devices, roles ----------
CREATE TABLE organization (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('personal','company')),
  billing_contact TEXT,                                         -- Master Plan Part 6
  created_at INTEGER NOT NULL
);

CREATE TABLE member (
  id TEXT PRIMARY KEY,                                          -- mem_<ulid>
  feishu_open_id TEXT UNIQUE NOT NULL,
  name TEXT NOT NULL,
  language TEXT NOT NULL DEFAULT 'zh-Hans',                     -- R22
  git_name TEXT,
  git_email TEXT,
  github_login TEXT,
  status TEXT NOT NULL,                                         -- value set fixed by 0003_v6
  focus_until INTEGER
);

CREATE TABLE device (
  id TEXT PRIMARY KEY,
  member_id TEXT REFERENCES member(id),
  platform TEXT NOT NULL,
  app_version TEXT,
  refresh_hash TEXT,
  push_token TEXT,
  last_seen INTEGER,
  revoked_at INTEGER
);
CREATE INDEX device_member ON device(member_id);

-- Only internal/policy reads this table (Dev Plan §1). role_grant.at is the granted_at time.
CREATE TABLE role_grant (
  member_id TEXT,
  role TEXT,
  scope TEXT,
  granted_by TEXT,
  at INTEGER,
  PRIMARY KEY (member_id, role, scope)
);

-- ---------- projects and repositories ----------
CREATE TABLE project (
  id TEXT PRIMARY KEY,                                          -- prj_<ulid>
  org_id TEXT NOT NULL REFERENCES organization(id),
  name TEXT NOT NULL,
  stage TEXT NOT NULL,
  default_backend TEXT NOT NULL DEFAULT 'hermes',
  default_models TEXT,                                          -- JSON, Master Plan Part 6
  feishu_group_id TEXT,
  feishu_base_app TEXT,
  created_at INTEGER
);

CREATE TABLE project_member (
  project_id TEXT,
  member_id TEXT,
  role_override TEXT,
  PRIMARY KEY (project_id, member_id)
);
CREATE INDEX project_member_member ON project_member(member_id);

CREATE TABLE repository (
  id TEXT PRIMARY KEY,
  project_id TEXT,
  remote_url TEXT,
  default_branch TEXT,
  bare_path TEXT,
  solo_mode INTEGER NOT NULL DEFAULT 0,
  count_cosenders INTEGER NOT NULL DEFAULT 0
);

-- ---------- threads, messages, events ----------
CREATE TABLE thread (
  id TEXT PRIMARY KEY,                                          -- thr_<ulid>
  project_id TEXT,
  visibility TEXT NOT NULL CHECK (visibility IN ('shared','private')),
  creator_id TEXT NOT NULL,
  title TEXT,
  status TEXT NOT NULL,
  backend_override TEXT,
  repository_id TEXT,
  branch TEXT,
  worktree_path TEXT,
  parent_thread_id TEXT,
  parent_seq INTEGER,
  budget_cap_micro INTEGER,                                     -- NULL = Unlimited (R50); no default
  last_seq INTEGER NOT NULL DEFAULT 0,
  executor_session TEXT,
  catch_up_card_id TEXT,                                        -- Master Plan Part 6
  created_at INTEGER,
  updated_at INTEGER,
  CHECK (visibility = 'private' OR project_id IS NOT NULL)
);
CREATE INDEX thread_project ON thread(project_id, updated_at);
CREATE INDEX thread_creator ON thread(creator_id, updated_at);

CREATE TABLE message (
  id TEXT PRIMARY KEY,                                          -- msg_<ulid>
  thread_id TEXT NOT NULL,
  seq INTEGER NOT NULL,
  sender_id TEXT NOT NULL,
  client_msg_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  mode TEXT,
  state TEXT NOT NULL,
  text TEXT,
  attachments TEXT,
  turn_id TEXT,
  created_at INTEGER,
  UNIQUE (sender_id, client_msg_id),
  UNIQUE (thread_id, seq)
);

CREATE TABLE event (
  topic TEXT NOT NULL,
  seq INTEGER NOT NULL,
  type TEXT NOT NULL,
  payload BLOB NOT NULL,
  at INTEGER NOT NULL,
  PRIMARY KEY (topic, seq)
) WITHOUT ROWID;

CREATE TABLE topic_seq (
  topic TEXT PRIMARY KEY,
  last_seq INTEGER NOT NULL
);

-- ---------- turns, work orders, runs ----------
CREATE TABLE turn (
  id TEXT PRIMARY KEY,                                          -- trn_<ulid>
  thread_id TEXT NOT NULL,
  initiator_id TEXT NOT NULL,
  cosender_ids TEXT NOT NULL DEFAULT '[]',
  state TEXT NOT NULL,
  backend TEXT,
  profile TEXT,
  model TEXT,
  effort TEXT,
  provider_account_id TEXT,
  boot_id TEXT,
  executor_pid INTEGER,
  started_at INTEGER,
  ended_at INTEGER,
  tokens_in INTEGER,
  tokens_out INTEGER,
  cost_micro INTEGER,
  end_reason TEXT
);
CREATE INDEX turn_thread ON turn(thread_id, started_at);
CREATE INDEX turn_state ON turn(state);

CREATE TABLE work_order (
  id TEXT PRIMARY KEY,
  turn_id TEXT,
  kanban_ref TEXT,
  yaml TEXT,
  state TEXT
);

CREATE TABLE run (
  id TEXT PRIMARY KEY,
  kind TEXT,
  ref_id TEXT,
  initiator_id TEXT,
  state TEXT,
  started_at INTEGER,
  ended_at INTEGER,
  summary TEXT
);

-- ---------- build queue ----------
CREATE TABLE build_job (
  id TEXT PRIMARY KEY,                                          -- job_<ulid>
  kind TEXT NOT NULL,
  project_id TEXT,
  thread_id TEXT,
  turn_id TEXT,
  initiator_id TEXT,
  priority TEXT NOT NULL,
  state TEXT NOT NULL,
  enqueued_at INTEGER NOT NULL,
  started_at INTEGER,
  ended_at INTEGER,
  cmd TEXT NOT NULL,
  cwd_rel TEXT,
  src_commit TEXT,
  src_patch_blob TEXT,
  toolchain TEXT,
  timeout_s INTEGER NOT NULL,
  exit_code INTEGER,
  log_blob TEXT,
  summary TEXT,
  artifacts TEXT,
  replaced_by TEXT,
  coalesce_key TEXT
);
CREATE INDEX build_job_queue ON build_job(state, priority, enqueued_at);
CREATE INDEX build_job_thread ON build_job(thread_id, enqueued_at);

-- ---------- locks, outbox, git records ----------
CREATE TABLE lock (
  resource TEXT PRIMARY KEY,
  holder_turn_id TEXT,
  holder_boot_id TEXT,
  holder_pid INTEGER,
  fencing_token INTEGER NOT NULL DEFAULT 0,
  lease_expires_at INTEGER,
  heartbeat_at INTEGER
);

CREATE TABLE side_effect (
  id TEXT PRIMARY KEY,                                          -- sfx_<ulid>
  origin_kind TEXT,
  origin_id TEXT,
  thread_id TEXT,
  initiator_id TEXT,
  kind TEXT NOT NULL,
  target TEXT NOT NULL,
  idem_key TEXT NOT NULL UNIQUE,
  payload_blob TEXT,
  state TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  result TEXT,
  created_at INTEGER,
  updated_at INTEGER,
  resolved_by TEXT,
  resolution TEXT
);
CREATE INDEX side_effect_state ON side_effect(state, updated_at);

CREATE TABLE commit_record (
  sha TEXT PRIMARY KEY,
  repository_id TEXT,
  thread_id TEXT,
  turn_id TEXT,
  initiator_id TEXT,
  cosender_ids TEXT,
  fencing_token INTEGER,
  pushed_at INTEGER
);

CREATE TABLE pr_record (
  repository_id TEXT,
  number INTEGER,
  thread_id TEXT,
  initiator_ids TEXT,
  state TEXT,
  review_check TEXT,
  PRIMARY KEY (repository_id, number)
);

-- ---------- backlog, board, automations, approvals ----------
CREATE TABLE backlog_item (
  id TEXT PRIMARY KEY,
  project_id TEXT,
  key TEXT,
  version INTEGER NOT NULL,
  fields TEXT NOT NULL,
  feishu_record_id TEXT,
  sync_state TEXT,
  sync_base TEXT,
  updated_by TEXT,
  updated_at INTEGER
);
CREATE INDEX backlog_item_project ON backlog_item(project_id, key);

CREATE TABLE board_card (
  backlog_item_id TEXT PRIMARY KEY,
  column_key TEXT,
  sort_key TEXT,
  version INTEGER
);

CREATE TABLE automation (
  id TEXT PRIMARY KEY,
  project_id TEXT,
  owner_id TEXT,
  version INTEGER,
  autonomy TEXT,
  definition TEXT,
  state TEXT
);

CREATE TABLE approval_ref (
  id TEXT PRIMARY KEY,
  feishu_instance TEXT,
  category TEXT,
  origin_id TEXT,
  state TEXT,
  deadline INTEGER
);

-- ---------- logs, reports, stages, decisions ----------
CREATE TABLE daily_log_entry (
  id TEXT PRIMARY KEY,
  project_id TEXT,
  day TEXT,
  kind TEXT,
  ref TEXT,
  body TEXT
);
CREATE INDEX daily_log_entry_day ON daily_log_entry(project_id, day);

CREATE TABLE report (
  id TEXT PRIMARY KEY,
  kind TEXT,
  scope TEXT,
  day TEXT,
  state TEXT,
  body TEXT,
  run_id TEXT
);

CREATE TABLE stage (
  project_id TEXT,
  stage TEXT,
  state TEXT,
  required_docs TEXT,
  closed_at INTEGER,
  PRIMARY KEY (project_id, stage)
);

CREATE TABLE stage_document (
  id TEXT PRIMARY KEY,
  project_id TEXT,
  stage TEXT,
  name TEXT,
  blob TEXT,
  sha256 TEXT,
  waived_by TEXT
);

CREATE TABLE stage_snapshot (
  id TEXT PRIMARY KEY,
  project_id TEXT,
  stage TEXT,
  tar_blob TEXT,
  sha256 TEXT,
  at INTEGER
);

CREATE TABLE decision (
  id TEXT PRIMARY KEY,
  thread_id TEXT,
  message_id TEXT,
  what TEXT,
  why TEXT,
  who TEXT,
  at INTEGER
);

CREATE TABLE prompt_item (
  id TEXT PRIMARY KEY,
  project_id TEXT,
  message_id TEXT,
  starred_by TEXT,
  reuse_count INTEGER,
  success_count INTEGER
);

CREATE TABLE feedback (
  message_id TEXT,
  member_id TEXT,
  rating INTEGER,
  note TEXT,
  PRIMARY KEY (message_id, member_id)
);

-- ---------- ledger, usage, providers, budgets ----------
CREATE TABLE ledger_bucket (
  member_id TEXT,
  bucket_start INTEGER,
  active INTEGER,
  prompts INTEGER,
  turns INTEGER,
  PRIMARY KEY (member_id, bucket_start)
) WITHOUT ROWID;

CREATE TABLE usage (
  id TEXT PRIMARY KEY,
  turn_id TEXT,
  run_id TEXT,
  org_id TEXT,
  provider_account_id TEXT,
  model TEXT,
  tokens_in INTEGER,
  tokens_out INTEGER,
  cost_micro INTEGER,
  at INTEGER
);
CREATE INDEX usage_at ON usage(at);

CREATE TABLE provider_account (
  id TEXT PRIMARY KEY,
  org_id TEXT NOT NULL,
  vendor TEXT NOT NULL,
  mode TEXT NOT NULL CHECK (mode IN ('subscription','api_key','cloud')),
  label TEXT,
  secret_ref TEXT,                                              -- never the secret value
  config_dir TEXT,
  terms_check TEXT,
  enabled INTEGER,
  window_reset_at INTEGER,
  limits TEXT
);

CREATE TABLE model_binding (
  id TEXT PRIMARY KEY,
  scope_kind TEXT,
  scope_id TEXT,
  role TEXT,
  backend TEXT,
  model TEXT,
  effort TEXT,
  account_ids TEXT,
  version INTEGER,
  updated_by TEXT,
  updated_at INTEGER
);

-- No row, or a NULL cap, means Unlimited (R50). cap_micro has no default.
CREATE TABLE budget (
  scope_kind TEXT,
  scope_id TEXT,
  period TEXT,
  cap_micro INTEGER,
  PRIMARY KEY (scope_kind, scope_id, period)
);

-- ---------- audit, notifications, walls, schedules, clean-up ----------
CREATE TABLE audit (
  seq INTEGER PRIMARY KEY,
  at INTEGER,
  actor TEXT,
  action TEXT,
  target TEXT,
  details TEXT,
  prev_hash BLOB,
  hash BLOB
);
CREATE INDEX audit_at ON audit(at);

CREATE TABLE notification (
  id TEXT PRIMARY KEY,
  member_id TEXT,
  kind TEXT,
  ref TEXT,
  state TEXT,
  held_until INTEGER,
  at INTEGER
);
CREATE INDEX notification_member ON notification(member_id, state, at);

-- mode has no default here; 0003_v6 makes 'full' the default (R51).
CREATE TABLE wall_device (
  id TEXT PRIMARY KEY,
  name TEXT,
  scope TEXT,
  mode TEXT,
  token_hash TEXT,
  paired_by TEXT,
  last_seen INTEGER
);

CREATE TABLE schedule_run (
  job TEXT,
  due_at INTEGER,
  state TEXT,
  ran_at INTEGER,
  PRIMARY KEY (job, due_at)
);

CREATE TABLE cleanup_run (
  id TEXT PRIMARY KEY,
  level INTEGER,
  trigger TEXT,
  started_at INTEGER,
  ended_at INTEGER,
  freed_bytes INTEGER,
  items TEXT,
  errors TEXT
);

CREATE TABLE idempotency (
  key TEXT PRIMARY KEY,
  member_id TEXT,
  response BLOB,
  at INTEGER
);
CREATE INDEX idempotency_at ON idempotency(at);
