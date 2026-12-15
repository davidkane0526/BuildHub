CREATE TABLE IF NOT EXISTS jobs (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  target TEXT NOT NULL,
  source_type TEXT NOT NULL CHECK (source_type IN ('ref', 'dirty')),
  commit_sha TEXT NOT NULL DEFAULT '',
  dep_shas_json TEXT NOT NULL DEFAULT '{}',
  dirty_hash TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  request_key TEXT NOT NULL UNIQUE,
  cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK (cancel_requested IN (0, 1)),
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS jobs_queue ON jobs(status, created_at, id);
CREATE UNIQUE INDEX IF NOT EXISTS jobs_active ON jobs((1)) WHERE status IN ('RUNNING', 'COLLECTING');
CREATE UNIQUE INDEX IF NOT EXISTS jobs_slot ON jobs((1)) WHERE status IN ('WAITING_COOLDOWN', 'RUNNING', 'COLLECTING');

CREATE TABLE IF NOT EXISTS attempts (
  id INTEGER PRIMARY KEY,
  job_id TEXT NOT NULL REFERENCES jobs(id),
  status TEXT NOT NULL,
  remote_dir TEXT NOT NULL DEFAULT '',
  log_offset INTEGER NOT NULL DEFAULT 0,
  exit_code INTEGER,
  manifest_json TEXT NOT NULL DEFAULT '{}',
  started_at INTEGER NOT NULL,
  ended_at INTEGER,
  retry_at INTEGER NOT NULL DEFAULT 0,
  worker_id TEXT
);
CREATE INDEX IF NOT EXISTS attempts_job ON attempts(job_id, id);

CREATE TABLE IF NOT EXISTS artifacts (
  id INTEGER PRIMARY KEY,
  job_id TEXT NOT NULL REFERENCES jobs(id),
  version_group TEXT NOT NULL,
  rel_path TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  size INTEGER NOT NULL CHECK (size >= 0),
  location TEXT NOT NULL CHECK (location IN ('remote_only', 'azure')),
  expires_at INTEGER,
  pinned INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
  UNIQUE(job_id, rel_path)
);

CREATE TABLE IF NOT EXISTS usage_monthly (
  month TEXT PRIMARY KEY,
  azure_egress_bytes INTEGER NOT NULL DEFAULT 0,
  instabox_egress_bytes INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL
);
