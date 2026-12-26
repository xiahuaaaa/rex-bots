package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"rex-bots/internal/config"

	_ "modernc.org/sqlite"
)

const (
	// DefaultBusyTimeoutMS is the default SQLite busy_timeout in milliseconds.
	DefaultBusyTimeoutMS = 5000

	// MaxItemSummaryRunes is the hard rune limit for item summary display text.
	MaxItemSummaryRunes = 300

	// DefaultWorkingStateBudgetTokens is the default token budget when injecting
	// active working_state entries into worker prompts.
	DefaultWorkingStateBudgetTokens = 500

	// MaxDispatchSummaryTokens is the threshold above which final_summary is
	// truncated into head+tail tokens while the full output lives on disk.
	MaxDispatchSummaryTokens = 4000

	// DispatchSummaryHeadTokens / DispatchSummaryTailTokens define the head/tail
	// token budgets when truncating long dispatch summaries.
	DispatchSummaryHeadTokens = 800
	DispatchSummaryTailTokens = 800

	// fixedRFC3339Nano produces lexicographically sortable UTC RFC3339 timestamps.
	fixedRFC3339Nano = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrNotFound indicates the requested record does not exist.
	ErrNotFound = errors.New("store: not found")

	// ErrConflict indicates a uniqueness or state conflict.
	ErrConflict = errors.New("store: conflict")

	// ErrVersionConflict indicates an optimistic lock mismatch.
	ErrVersionConflict = errors.New("store: optimistic lock version conflict")

	// ErrReviewLocked indicates an item cannot be closed while awaiting independent review verdict.
	ErrReviewLocked = errors.New("store: item is review_locked and cannot be closed until review verdict is claimed")

	// ErrInvalidInput indicates invalid arguments or schema constraint violations.
	ErrInvalidInput = errors.New("store: invalid input")

	// ErrInvalidTransition indicates a disallowed state transition.
	ErrInvalidTransition = errors.New("store: invalid state transition")

	// ErrAlreadyResolved indicates a pending permission was already resolved or expired.
	ErrAlreadyResolved = errors.New("store: permission already resolved or expired")
)

// Store provides transactional SQLite persistence for all rex-bots state.
type Store struct {
	db                  *sql.DB
	dbPath              string
	writeMu             sync.Mutex
	retentionMu         sync.Mutex
	lastFgWriteUnixNano atomic.Int64
}

// Open opens (or creates) the SQLite database at dbPath, configures WAL mode,
// busy_timeout, and foreign_keys=ON, applies the schema, and tightens file
// permissions to 0600.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return nil, fmt.Errorf("%w: db path must not be empty", ErrInvalidInput)
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: resolve db path: %w", err)
	}
	if err := config.EnsureDir(filepath.Dir(absPath), config.DirPerm); err != nil {
		return nil, fmt.Errorf("store: prepare db dir: %w", err)
	}

	dsn := buildDSN(absPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(0)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping sqlite: %w", err)
	}

	if err := verifyPragmas(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	if _, err := db.ExecContext(ctx, schemaDDL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: apply schema: %w", err)
	}
	if err := applyMigrations(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	// Ensure restrictive permissions on the database file and WAL/SHM companions if present.
	for _, p := range []string{absPath, absPath + "-wal", absPath + "-shm"} {
		if _, statErr := os.Stat(p); statErr == nil {
			_ = os.Chmod(p, config.FilePerm)
		}
	}

	return &Store{
		db:     db,
		dbPath: absPath,
	}, nil
}

// Close closes the underlying SQLite connection pool.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB exposes the underlying *sql.DB for low-level inspection in tests or diagnostics.
func (s *Store) DB() *sql.DB {
	return s.db
}

func buildDSN(absPath string) string {
	u := url.URL{
		Scheme: "file",
		Path:   absPath,
	}
	q := url.Values{}
	q.Add("_pragma", "auto_vacuum(INCREMENTAL)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", DefaultBusyTimeoutMS))
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_txlock", "immediate")
	u.RawQuery = q.Encode()
	return u.String()
}

func verifyPragmas(ctx context.Context, db *sql.DB) error {
	var journalMode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return fmt.Errorf("store: check journal_mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("store: expected WAL journal_mode, got %q", journalMode)
	}

	var foreignKeys int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		return fmt.Errorf("store: check foreign_keys: %w", err)
	}
	if foreignKeys != 1 {
		return fmt.Errorf("store: expected foreign_keys=1, got %d", foreignKeys)
	}

	var busyTimeout int
	if err := db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		return fmt.Errorf("store: check busy_timeout: %w", err)
	}
	if busyTimeout < DefaultBusyTimeoutMS {
		return fmt.Errorf("store: expected busy_timeout>=%d, got %d", DefaultBusyTimeoutMS, busyTimeout)
	}
	return nil
}

// withWriteTx executes fn inside a serialized immediate SQLite transaction.
// Serializing writes within the process prevents intra-process SQLITE_BUSY
// contention while WAL mode allows concurrent readers without blocking.
func (s *Store) withWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.lastFgWriteUnixNano.Store(time.Now().UTC().UnixNano())
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.lastFgWriteUnixNano.Store(time.Now().UTC().UnixNano())

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin tx: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit tx: %w", err)
	}
	return nil
}

// withBackgroundWriteTx executes fn inside a serialized SQLite transaction
// without marking foreground write activity, used by low-priority background
// retention sweeps.
func (s *Store) withBackgroundWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin background tx: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit background tx: %w", err)
	}
	return nil
}

// RecentForegroundWrite reports whether a foreground SQLite write occurred
// within the given lookback window.
func (s *Store) RecentForegroundWrite(window time.Duration) bool {
	if s == nil || window <= 0 {
		return false
	}
	last := s.lastFgWriteUnixNano.Load()
	if last == 0 {
		return false
	}
	return time.Since(time.Unix(0, last)) < window
}

func nowUTC() time.Time {
	return time.Now().UTC()
}

func formatTime(t time.Time) string {
	return t.UTC().Format(fixedRFC3339Nano)
}

func formatNullTime(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(*t), Valid: true}
}

func parseTime(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: parse timestamp %q: %w", raw, err)
	}
	return t.UTC(), nil
}

func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "PRIMARY KEY constraint failed")
}

func isForeignKeyErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

// TruncateRunes truncates s to at most maxRunes Unicode runes. When truncation
// occurs and maxRunes >= 1, the last rune is replaced with '…'.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	runes := []rune(s)
	return string(runes[:maxRunes-1]) + "…"
}

// EstimateTokens provides a deterministic conservative token estimate for
// budget gating (working_state <= 500 tok, dispatch summaries > 4000 tok).
// ASCII text is estimated at ~4 bytes/token; CJK/non-ASCII symbols are counted
// conservatively (~1 token per rune) so budgets are never silently exceeded.
func EstimateTokens(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	asciiChars := 0
	nonASCIITokens := 0
	for _, r := range s {
		if r < utf8.RuneSelf {
			asciiChars++
		} else if !unicode.IsSpace(r) {
			nonASCIITokens++
		}
	}
	asciiTokens := (asciiChars + 3) / 4
	total := asciiTokens + nonASCIITokens
	if total == 0 {
		return 1
	}
	return total
}

// truncateToTokenBudget truncates s so that EstimateTokens(result) <= maxTokens.
func truncateToTokenBudget(s string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	if EstimateTokens(s) <= maxTokens {
		return s
	}
	if maxTokens == 1 {
		return "…"
	}
	runes := []rune(s)
	// Reserve 1 token for the ellipsis suffix.
	target := maxTokens - 1
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EstimateTokens(string(runes[:mid])) <= target {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo == 0 {
		return "…"
	}
	return strings.TrimRightFunc(string(runes[:lo]), unicode.IsSpace) + "…"
}

// TruncateSummaryByTokens enforces the Bunny compression rule for dispatch
// final summaries: if EstimateTokens(s) > maxTokens, keep headTokens from the
// start and tailTokens from the end separated by a truncation marker.
func TruncateSummaryByTokens(s string, maxTokens, headTokens, tailTokens int) (string, bool) {
	if maxTokens <= 0 {
		maxTokens = MaxDispatchSummaryTokens
	}
	if headTokens <= 0 {
		headTokens = DispatchSummaryHeadTokens
	}
	if tailTokens <= 0 {
		tailTokens = DispatchSummaryTailTokens
	}
	if EstimateTokens(s) <= maxTokens {
		return s, false
	}
	runes := []rune(s)
	headEnd := prefixLenForTokens(runes, headTokens)
	tailStart := suffixStartForTokens(runes, tailTokens)
	if headEnd >= tailStart {
		return s, false
	}
	omitted := EstimateTokens(string(runes[headEnd:tailStart]))
	marker := fmt.Sprintf("\n\n... [truncated ~%d tokens; see full report on disk] ...\n\n", omitted)
	return strings.TrimRightFunc(string(runes[:headEnd]), unicode.IsSpace) + marker + strings.TrimLeftFunc(string(runes[tailStart:]), unicode.IsSpace), true
}

func prefixLenForTokens(runes []rune, budget int) int {
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EstimateTokens(string(runes[:mid])) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

func suffixStartForTokens(runes []rune, budget int) int {
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi) / 2
		if EstimateTokens(string(runes[mid:])) <= budget {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}
