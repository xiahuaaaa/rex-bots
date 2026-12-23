package store

// schemaDDL defines all 7 SQLite tables and indexes specified in DESIGN.md §2.
const schemaDDL = `
-- 1. spaces
CREATE TABLE IF NOT EXISTS spaces (
  id                TEXT PRIMARY KEY,
  slug              TEXT NOT NULL UNIQUE,
  name              TEXT NOT NULL,
  objective         TEXT NOT NULL DEFAULT '',
  repo_paths_json   TEXT NOT NULL DEFAULT '[]',
  context_path      TEXT NOT NULL,
  context_revision  INTEGER NOT NULL DEFAULT 1,
  status            TEXT NOT NULL DEFAULT 'active',
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);

-- 2. working_state (never physically deleted)
CREATE TABLE IF NOT EXISTS working_state (
  id                TEXT PRIMARY KEY,
  scope             TEXT NOT NULL DEFAULT 'global',
  kind              TEXT NOT NULL,
  content           TEXT NOT NULL,
  status            TEXT NOT NULL DEFAULT 'active',
  supersedes_id     TEXT,
  author            TEXT NOT NULL DEFAULT 'chief',
  expires_at        TEXT,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ws_scope_status ON working_state(scope, status);

-- 3. items
CREATE TABLE IF NOT EXISTS items (
  id                 TEXT PRIMARY KEY,
  space_id           TEXT NOT NULL REFERENCES spaces(id),
  title              TEXT NOT NULL,
  status             TEXT NOT NULL,
  needs_you_kind     TEXT,
  summary            TEXT NOT NULL DEFAULT '',
  question           TEXT NOT NULL DEFAULT '',
  options_json       TEXT NOT NULL DEFAULT '[]',
  detail_path        TEXT NOT NULL DEFAULT '',
  active_dispatch_id TEXT,
  review_locked      INTEGER NOT NULL DEFAULT 0,
  seen_acted         INTEGER NOT NULL DEFAULT 0,
  snoozed_until      TEXT,
  version            INTEGER NOT NULL DEFAULT 1,
  created_at         TEXT NOT NULL,
  updated_at         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_items_status ON items(status, updated_at DESC);

-- 4. item_events
CREATE TABLE IF NOT EXISTS item_events (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  item_id           TEXT NOT NULL REFERENCES items(id),
  event_type        TEXT NOT NULL,
  actor             TEXT NOT NULL,
  payload_json      TEXT NOT NULL DEFAULT '{}',
  created_at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_item_events_item_id ON item_events(item_id, id ASC);

-- 5. dispatches
CREATE TABLE IF NOT EXISTS dispatches (
  id                TEXT PRIMARY KEY,
  item_id           TEXT NOT NULL REFERENCES items(id),
  space_id          TEXT NOT NULL REFERENCES spaces(id),
  role              TEXT NOT NULL,
  review_of_id      TEXT REFERENCES dispatches(id),
  harness           TEXT NOT NULL DEFAULT 'agy',
  model             TEXT NOT NULL,
  thought_level     TEXT NOT NULL,
  mode              TEXT NOT NULL,
  conversation_id   TEXT,
  repo_path         TEXT NOT NULL DEFAULT '',
  worktree_path     TEXT NOT NULL DEFAULT '',
  branch_name       TEXT NOT NULL DEFAULT '',
  base_ref          TEXT NOT NULL DEFAULT '',
  state             TEXT NOT NULL,
  rex_block_id      TEXT NOT NULL DEFAULT '',
  goal              TEXT NOT NULL,
  done_when         TEXT NOT NULL,
  final_summary     TEXT NOT NULL DEFAULT '',
  final_report_path TEXT NOT NULL DEFAULT '',
  verdict           TEXT,
  triage_attempts   INTEGER NOT NULL DEFAULT 0,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_dispatches_state ON dispatches(state);
CREATE INDEX IF NOT EXISTS idx_dispatches_item ON dispatches(item_id, created_at DESC);

-- 6. pending_permissions
CREATE TABLE IF NOT EXISTS pending_permissions (
  id                TEXT PRIMARY KEY,
  dispatch_id       TEXT NOT NULL REFERENCES dispatches(id),
  item_id           TEXT NOT NULL REFERENCES items(id),
  rpc_request_id    TEXT NOT NULL,
  tool_name         TEXT NOT NULL,
  tool_title        TEXT NOT NULL,
  tool_args_json    TEXT NOT NULL,
  options_json      TEXT NOT NULL,
  auto_review_json  TEXT NOT NULL DEFAULT '{}',
  status            TEXT NOT NULL DEFAULT 'pending',
  chosen_option_id  TEXT,
  created_at        TEXT NOT NULL,
  resolved_at       TEXT
);
CREATE INDEX IF NOT EXISTS idx_pending_perm_status ON pending_permissions(status, created_at ASC);
CREATE INDEX IF NOT EXISTS idx_pending_perm_dispatch ON pending_permissions(dispatch_id, status);

-- 7. turn_metrics
CREATE TABLE IF NOT EXISTS turn_metrics (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  dispatch_id       TEXT REFERENCES dispatches(id),
  item_id           TEXT REFERENCES items(id),
  role              TEXT NOT NULL,
  model             TEXT NOT NULL,
  input_tokens      INTEGER NOT NULL DEFAULT 0,
  cached_tokens     INTEGER NOT NULL DEFAULT 0,
  output_tokens     INTEGER NOT NULL DEFAULT 0,
  thought_tokens    INTEGER NOT NULL DEFAULT 0,
  human_interrupted INTEGER NOT NULL DEFAULT 0,
  boundary_chars    INTEGER NOT NULL DEFAULT 0,
  created_at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_turn_metrics_created ON turn_metrics(created_at);
`
