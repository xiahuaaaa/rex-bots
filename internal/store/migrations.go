package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// v2TablesDDL creates the P0-P3 tables idempotently (compatible with existing 7-table DBs).
const v2TablesDDL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
  version    INTEGER PRIMARY KEY,
  applied_at TEXT NOT NULL
);

-- 8. chief_inbox: persistent async wakeup buffer for Chief
CREATE TABLE IF NOT EXISTS chief_inbox (
  id           TEXT PRIMARY KEY,
  dedupe_key   TEXT NOT NULL DEFAULT '',
  kind         TEXT NOT NULL,
  space_id     TEXT,
  item_id      TEXT,
  dispatch_id  TEXT,
  watch_id     TEXT,
  summary      TEXT NOT NULL,
  payload_json TEXT NOT NULL DEFAULT '{}',
  status       TEXT NOT NULL DEFAULT 'pending', -- pending | delivered | acked | expired
  attempts     INTEGER NOT NULL DEFAULT 0,
  created_at   TEXT NOT NULL,
  delivered_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_chief_inbox_status ON chief_inbox(status, created_at ASC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chief_inbox_pending_dedupe
  ON chief_inbox(dedupe_key) WHERE dedupe_key != '' AND status = 'pending';

-- 9. permission_rules: normalized space/dispatch/global allowlist rules (never physically deleted)
CREATE TABLE IF NOT EXISTS permission_rules (
  id          TEXT PRIMARY KEY,
  scope       TEXT NOT NULL DEFAULT 'space', -- global | space | dispatch
  space_id    TEXT NOT NULL DEFAULT '',
  dispatch_id TEXT NOT NULL DEFAULT '',
  tool_class  TEXT NOT NULL DEFAULT '',      -- read | write | command
  match_kind  TEXT NOT NULL DEFAULT '',      -- path_prefix | exact_path | cmd_segment
  pattern     TEXT NOT NULL DEFAULT '',
  signature   TEXT NOT NULL,
  decision    TEXT NOT NULL DEFAULT 'allow', -- allow | deny
  reason      TEXT NOT NULL DEFAULT '',
  expires_at  TEXT,
  created_by  TEXT NOT NULL DEFAULT 'user',
  created_at  TEXT NOT NULL,
  revoked_at  TEXT
);
CREATE INDEX IF NOT EXISTS idx_perm_rules_scope ON permission_rules(scope, space_id, dispatch_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_perm_rules_active_sig
  ON permission_rules(scope, space_id, dispatch_id, signature) WHERE revoked_at IS NULL;

-- 10. external_watches: read-only observers for github_pr / stitch_loop
CREATE TABLE IF NOT EXISTS external_watches (
  id                TEXT PRIMARY KEY,
  space_id          TEXT NOT NULL REFERENCES spaces(id),
  item_id           TEXT REFERENCES items(id),
  kind              TEXT NOT NULL,               -- github_pr | stitch_loop
  external_ref      TEXT NOT NULL,               -- PR URL/owner/repo#num or slxp localId/remoteTaskName
  title             TEXT NOT NULL DEFAULT '',
  config_json       TEXT NOT NULL DEFAULT '{}',
  status            TEXT NOT NULL DEFAULT 'active', -- active | paused | done | removed
  external_state    TEXT NOT NULL DEFAULT '',    -- running | needs_you | done | failed
  last_summary      TEXT NOT NULL DEFAULT '',
  last_fingerprint  TEXT NOT NULL DEFAULT '',
  poll_interval_sec INTEGER NOT NULL DEFAULT 60,
  next_poll_at      TEXT NOT NULL,
  last_polled_at    TEXT,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ext_watches_due ON external_watches(status, next_poll_at ASC);
CREATE INDEX IF NOT EXISTS idx_ext_watches_space ON external_watches(space_id, status);

-- 11. cron_jobs: local precheck-gated scheduled dispatches
CREATE TABLE IF NOT EXISTS cron_jobs (
  id                 TEXT PRIMARY KEY,
  space_id           TEXT NOT NULL REFERENCES spaces(id),
  name               TEXT NOT NULL UNIQUE,
  schedule_expr      TEXT NOT NULL,
  precheck_cmd       TEXT NOT NULL DEFAULT '',
  dispatch_spec_json TEXT NOT NULL,
  enabled            INTEGER NOT NULL DEFAULT 1,
  last_run_at        TEXT,
  next_run_at        TEXT NOT NULL,
  last_status        TEXT NOT NULL DEFAULT '',
  created_at         TEXT NOT NULL,
  updated_at         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cron_jobs_due ON cron_jobs(enabled, next_run_at ASC);

-- 12. channel_state: per-channel cursor & metadata (e.g. iMessage last_rowid)
CREATE TABLE IF NOT EXISTS channel_state (
  channel     TEXT PRIMARY KEY,
  cursor      TEXT NOT NULL DEFAULT '',
  config_json TEXT NOT NULL DEFAULT '{}',
  updated_at  TEXT NOT NULL
);

-- 13. channel_outbox: idempotent outbound notification queue with echo matching
CREATE TABLE IF NOT EXISTS channel_outbox (
  id               TEXT PRIMARY KEY,
  channel          TEXT NOT NULL,
  dedupe_key       TEXT NOT NULL UNIQUE,
  recipient        TEXT NOT NULL,
  item_id          TEXT NOT NULL DEFAULT '',
  permission_id    TEXT NOT NULL DEFAULT '',
  body             TEXT NOT NULL,
  body_sha256      TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL DEFAULT 'pending', -- pending | sent | failed | expired
  attempts         INTEGER NOT NULL DEFAULT 0,
  retry_after      TEXT,
  external_msg_id  TEXT NOT NULL DEFAULT '',
  matched_msg_guid TEXT NOT NULL DEFAULT '',
  last_error       TEXT NOT NULL DEFAULT '',
  created_at       TEXT NOT NULL,
  sent_at          TEXT
);
CREATE INDEX IF NOT EXISTS idx_channel_outbox_pending ON channel_outbox(channel, status, created_at ASC);
CREATE INDEX IF NOT EXISTS idx_channel_outbox_guid ON channel_outbox(matched_msg_guid) WHERE matched_msg_guid != '';

-- 14. inbox_watermarks: per-scope stop watermark preventing stale inbox backlog wakeups
CREATE TABLE IF NOT EXISTS inbox_watermarks (
  scope              TEXT PRIMARY KEY,
  stop_watermark_seq INTEGER NOT NULL DEFAULT 0,
  updated_at         TEXT NOT NULL
);

-- 15. transcript_files: incremental indexing cursors for whitelisted transcript.jsonl files
CREATE TABLE IF NOT EXISTS transcript_files (
  file_path   TEXT PRIMARY KEY,
  source_kind TEXT NOT NULL DEFAULT 'chief', -- chief | dispatch
  space_id    TEXT NOT NULL DEFAULT '',
  dispatch_id TEXT NOT NULL DEFAULT '',
  byte_offset INTEGER NOT NULL DEFAULT 0,
  file_size   INTEGER NOT NULL DEFAULT 0,
  mtime_ns    INTEGER NOT NULL DEFAULT 0,
  last_turn   INTEGER NOT NULL DEFAULT 0,
  updated_at  TEXT NOT NULL
);

-- 16. transcript_turns: episodic turn archive for whitelisted Chief & Dispatch sessions
CREATE TABLE IF NOT EXISTS transcript_turns (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  file_path   TEXT NOT NULL,
  source_kind TEXT NOT NULL DEFAULT 'chief',
  space_id    TEXT NOT NULL DEFAULT '',
  dispatch_id TEXT NOT NULL DEFAULT '',
  session_id  TEXT NOT NULL DEFAULT '',
  turn_index  INTEGER NOT NULL,
  role        TEXT NOT NULL DEFAULT '',
  content     TEXT NOT NULL,
  occurred_at TEXT NOT NULL DEFAULT '',
  created_at  TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_transcript_turns_file_turn
  ON transcript_turns(file_path, turn_index);
CREATE INDEX IF NOT EXISTS idx_transcript_turns_space
  ON transcript_turns(space_id, id DESC);
CREATE VIRTUAL TABLE IF NOT EXISTS transcript_fts USING fts5(
  content,
  file_path UNINDEXED,
  space_id UNINDEXED,
  dispatch_id UNINDEXED,
  turn_index UNINDEXED,
  role UNINDEXED,
  tokenize='unicode61'
);
`

type columnMigration struct {
	table      string
	column     string
	definition string
}

var incrementalColumns = []columnMigration{
	{table: "spaces", column: "permission_policy", definition: "TEXT NOT NULL DEFAULT 'standard'"},
	{table: "spaces", column: "auto_review_default", definition: "INTEGER NOT NULL DEFAULT 1"},
	{table: "items", column: "delivery_state", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "items", column: "pr_url", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "items", column: "merge_commit", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "dispatches", column: "auto_review", definition: "INTEGER NOT NULL DEFAULT 1"},
	{table: "dispatches", column: "diff_stat", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "dispatches", column: "changed_files", definition: "INTEGER NOT NULL DEFAULT 0"},
	{table: "dispatches", column: "workspace_mode", definition: "TEXT NOT NULL DEFAULT 'auto'"},
	{table: "dispatches", column: "verbatim_request", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "dispatches", column: "machine_check_json", definition: "TEXT NOT NULL DEFAULT ''"},
	// Wave 1 (v4): Lease-based chief_inbox
	{table: "chief_inbox", column: "scope", definition: "TEXT NOT NULL DEFAULT 'global'"},
	{table: "chief_inbox", column: "lease_owner", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "chief_inbox", column: "lease_until", definition: "TEXT"},
	{table: "chief_inbox", column: "max_attempts", definition: "INTEGER NOT NULL DEFAULT 3"},
	{table: "chief_inbox", column: "idempotency_key", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "chief_inbox", column: "last_error", definition: "TEXT NOT NULL DEFAULT ''"},
	// Wave 1 (v4): Transactional Outbox + Cursor-based Sync & Cross-Client Dismissal
	{table: "channel_outbox", column: "seq", definition: "INTEGER NOT NULL DEFAULT 0"},
	{table: "channel_outbox", column: "tier", definition: "TEXT NOT NULL DEFAULT 'L2'"},
	{table: "channel_outbox", column: "kind", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "channel_outbox", column: "dispatch_id", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "channel_outbox", column: "dismissed_at", definition: "TEXT"},
	{table: "channel_outbox", column: "dismissed_by", definition: "TEXT NOT NULL DEFAULT ''"},
	// Control-plane hardening (v5): bounded review retries, declarative DoneChecks, cron active_hours/timezone
	{table: "dispatches", column: "review_retry_count", definition: "INTEGER NOT NULL DEFAULT 0"},
	{table: "dispatches", column: "done_checks_json", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "cron_jobs", column: "active_hours", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "cron_jobs", column: "timezone", definition: "TEXT NOT NULL DEFAULT ''"},
}

var postColumnIndexesDDL = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_chief_inbox_idempotency
  ON chief_inbox(idempotency_key) WHERE idempotency_key != '';
CREATE INDEX IF NOT EXISTS idx_chief_inbox_status_lease
  ON chief_inbox(status, lease_until);
CREATE INDEX IF NOT EXISTS idx_chief_inbox_scope_status
  ON chief_inbox(scope, status);
CREATE INDEX IF NOT EXISTS idx_channel_outbox_seq
  ON channel_outbox(seq ASC);
CREATE INDEX IF NOT EXISTS idx_channel_outbox_item_perm
  ON channel_outbox(item_id, permission_id, status);
`

func applyMigrations(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, v2TablesDDL); err != nil {
		return fmt.Errorf("store: apply v2/v4 tables DDL: %w", err)
	}

	for _, cm := range incrementalColumns {
		exists, err := columnExists(ctx, db, cm.table, cm.column)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", cm.table, cm.column, cm.definition)
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			// Guard against concurrent openers racing on ADD COLUMN.
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				return fmt.Errorf("store: add column %s.%s: %w", cm.table, cm.column, err)
			}
		}
	}

	if _, err := db.ExecContext(ctx, postColumnIndexesDDL); err != nil {
		return fmt.Errorf("store: apply post-column indexes: %w", err)
	}
	// Backfill monotonic seq for any pre-v4 rows in channel_outbox.
	if _, err := db.ExecContext(ctx, `UPDATE channel_outbox SET seq = rowid WHERE seq = 0`); err != nil {
		return fmt.Errorf("store: backfill channel_outbox.seq: %w", err)
	}

	nowStr := formatTime(nowUTC())
	for _, ver := range []int{2, 3, 4, 5} {
		if _, err := db.ExecContext(ctx, `
			INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (?, ?)`, ver, nowStr); err != nil {
			return fmt.Errorf("store: record schema migration v%d: %w", ver, err)
		}
	}
	return nil
}

func columnExists(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, fmt.Errorf("store: pragma table_info(%s): %w", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, fmt.Errorf("store: scan table_info(%s): %w", table, err)
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}
