package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// WatchKind identifies the external observer adapter type.
type WatchKind string

const (
	WatchKindGitHubPR   WatchKind = "github_pr"
	WatchKindStitchLoop WatchKind = "stitch_loop"
)

func (k WatchKind) Valid() bool {
	return k == WatchKindGitHubPR || k == WatchKindStitchLoop
}

// WatchStatus tracks watch polling lifecycle.
type WatchStatus string

const (
	WatchStatusActive  WatchStatus = "active"
	WatchStatusPaused  WatchStatus = "paused"
	WatchStatusDone    WatchStatus = "done"
	WatchStatusRemoved WatchStatus = "removed"
)

func (st WatchStatus) Valid() bool {
	return st == WatchStatusActive || st == WatchStatusPaused || st == WatchStatusDone || st == WatchStatusRemoved
}

// ExternalWatch corresponds to the `external_watches` table.
type ExternalWatch struct {
	ID              string
	SpaceID         string
	ItemID          string
	Kind            WatchKind
	ExternalRef     string
	Title           string
	ConfigJSON      string
	Status          WatchStatus
	ExternalState   string // running | needs_you | done | failed
	LastSummary     string
	LastFingerprint string
	PollIntervalSec int
	NextPollAt      time.Time
	LastPolledAt    *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// CreateWatchParams configures creation of an external watch.
type CreateWatchParams struct {
	ID              string
	SpaceID         string
	ItemID          string
	Kind            WatchKind
	ExternalRef     string
	Title           string
	ConfigJSON      string
	PollIntervalSec int
}

// UpdateWatchPollParams records the outcome of one external watch poll.
type UpdateWatchPollParams struct {
	ID              string
	Title           string
	Status          WatchStatus
	ExternalState   string
	LastSummary     string
	LastFingerprint string
	NextPollAt      time.Time
	PolledAt        time.Time
}

// ListWatchesFilter filters external_watches queries.
type ListWatchesFilter struct {
	SpaceID string
	Kind    WatchKind
	Status  WatchStatus
}

// CreateWatch inserts a new external watch row.
func (s *Store) CreateWatch(ctx context.Context, p CreateWatchParams) (*ExternalWatch, error) {
	spaceID := strings.TrimSpace(p.SpaceID)
	extRef := strings.TrimSpace(p.ExternalRef)
	if spaceID == "" || extRef == "" {
		return nil, fmt.Errorf("%w: watch space_id and external_ref are required", ErrInvalidInput)
	}
	if !p.Kind.Valid() {
		return nil, fmt.Errorf("%w: invalid watch kind %q", ErrInvalidInput, p.Kind)
	}
	cfgJSON := strings.TrimSpace(p.ConfigJSON)
	if cfgJSON == "" {
		cfgJSON = "{}"
	}
	if !json.Valid([]byte(cfgJSON)) {
		return nil, fmt.Errorf("%w: watch config_json must be valid JSON", ErrInvalidInput)
	}
	interval := p.PollIntervalSec
	if interval <= 0 {
		interval = 60
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = "wtch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}

	now := nowUTC()
	nowStr := formatTime(now)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO external_watches (
				id, space_id, item_id, kind, external_ref, title, config_json,
				status, external_state, last_summary, last_fingerprint,
				poll_interval_sec, next_poll_at, last_polled_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'running', '', '', ?, ?, NULL, ?, ?)`,
			id, spaceID, nullStr(p.ItemID), string(p.Kind), extRef, strings.TrimSpace(p.Title),
			cfgJSON, string(WatchStatusActive), interval, nowStr, nowStr, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: watch %s already exists", ErrConflict, id)
			}
			if isForeignKeyErr(execErr) {
				return fmt.Errorf("%w: referenced space or item not found", ErrNotFound)
			}
			return fmt.Errorf("store: insert external_watch: %w", execErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &ExternalWatch{
		ID:              id,
		SpaceID:         spaceID,
		ItemID:          strings.TrimSpace(p.ItemID),
		Kind:            p.Kind,
		ExternalRef:     extRef,
		Title:           strings.TrimSpace(p.Title),
		ConfigJSON:      cfgJSON,
		Status:          WatchStatusActive,
		ExternalState:   "running",
		PollIntervalSec: interval,
		NextPollAt:      now,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
}

// GetWatch fetches an external watch by ID.
func (s *Store) GetWatch(ctx context.Context, id string) (*ExternalWatch, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, space_id, item_id, kind, external_ref, title, config_json,
		       status, external_state, last_summary, last_fingerprint,
		       poll_interval_sec, next_poll_at, last_polled_at, created_at, updated_at
		FROM external_watches WHERE id = ?`, id)
	w, err := scanWatch(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: watch %s", ErrNotFound, id)
	}
	return w, err
}

// ListWatches lists external watches (excluding removed unless Status explicitly requests removed).
func (s *Store) ListWatches(ctx context.Context, f ListWatchesFilter) ([]ExternalWatch, error) {
	var (
		clauses []string
		args    []any
	)
	if strings.TrimSpace(f.SpaceID) != "" {
		clauses = append(clauses, "space_id = ?")
		args = append(args, strings.TrimSpace(f.SpaceID))
	}
	if f.Kind != "" {
		if !f.Kind.Valid() {
			return nil, fmt.Errorf("%w: invalid watch kind %q", ErrInvalidInput, f.Kind)
		}
		clauses = append(clauses, "kind = ?")
		args = append(args, string(f.Kind))
	}
	if f.Status != "" {
		if !f.Status.Valid() {
			return nil, fmt.Errorf("%w: invalid watch status %q", ErrInvalidInput, f.Status)
		}
		clauses = append(clauses, "status = ?")
		args = append(args, string(f.Status))
	} else {
		clauses = append(clauses, "status != 'removed'")
	}

	query := `
		SELECT id, space_id, item_id, kind, external_ref, title, config_json,
		       status, external_state, last_summary, last_fingerprint,
		       poll_interval_sec, next_poll_at, last_polled_at, created_at, updated_at
		FROM external_watches`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY updated_at DESC, id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list external_watches: %w", err)
	}
	defer rows.Close()

	var out []ExternalWatch
	for rows.Next() {
		w, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

// ListDueWatches returns active watches whose next_poll_at <= now.
func (s *Store) ListDueWatches(ctx context.Context, now time.Time) ([]ExternalWatch, error) {
	if now.IsZero() {
		now = nowUTC()
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, space_id, item_id, kind, external_ref, title, config_json,
		       status, external_state, last_summary, last_fingerprint,
		       poll_interval_sec, next_poll_at, last_polled_at, created_at, updated_at
		FROM external_watches
		WHERE status = ? AND next_poll_at <= ?
		ORDER BY next_poll_at ASC, id ASC`,
		string(WatchStatusActive), formatTime(now),
	)
	if err != nil {
		return nil, fmt.Errorf("store: list due watches: %w", err)
	}
	defer rows.Close()

	var out []ExternalWatch
	for rows.Next() {
		w, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

// UpdateWatchPoll persists a watch's latest polled state, summary, fingerprint, and next_poll_at.
func (s *Store) UpdateWatchPoll(ctx context.Context, p UpdateWatchPollParams) (*ExternalWatch, error) {
	if strings.TrimSpace(p.ID) == "" {
		return nil, fmt.Errorf("%w: watch id is required", ErrInvalidInput)
	}
	polledAt := p.PolledAt
	if polledAt.IsZero() {
		polledAt = nowUTC()
	}
	nextPoll := p.NextPollAt
	if nextPoll.IsZero() {
		nextPoll = polledAt.Add(60 * time.Second)
	}
	nowStr := formatTime(polledAt)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, scanErr := scanWatch(tx.QueryRowContext(ctx, `
			SELECT id, space_id, item_id, kind, external_ref, title, config_json,
			       status, external_state, last_summary, last_fingerprint,
			       poll_interval_sec, next_poll_at, last_polled_at, created_at, updated_at
			FROM external_watches WHERE id = ?`, p.ID))
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: watch %s", ErrNotFound, p.ID)
		}
		if scanErr != nil {
			return scanErr
		}

		title := cur.Title
		if strings.TrimSpace(p.Title) != "" {
			title = strings.TrimSpace(p.Title)
		}
		status := cur.Status
		if p.Status != "" {
			if !p.Status.Valid() {
				return fmt.Errorf("%w: invalid watch status %q", ErrInvalidInput, p.Status)
			}
			status = p.Status
		}
		extState := cur.ExternalState
		if strings.TrimSpace(p.ExternalState) != "" {
			extState = strings.TrimSpace(p.ExternalState)
		}

		_, execErr := tx.ExecContext(ctx, `
			UPDATE external_watches
			SET title = ?, status = ?, external_state = ?, last_summary = ?,
			    last_fingerprint = ?, next_poll_at = ?, last_polled_at = ?, updated_at = ?
			WHERE id = ?`,
			title, string(status), extState, TruncateRunes(p.LastSummary, MaxItemSummaryRunes),
			p.LastFingerprint, formatTime(nextPoll), nowStr, nowStr, p.ID,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetWatch(ctx, p.ID)
}

// RemoveWatch marks a watch as removed so it stops polling without breaking audit references.
func (s *Store) RemoveWatch(ctx context.Context, id string) error {
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE external_watches SET status = ?, updated_at = ? WHERE id = ? AND status != ?`,
			string(WatchStatusRemoved), nowStr, strings.TrimSpace(id), string(WatchStatusRemoved),
		)
		if err != nil {
			return fmt.Errorf("store: remove watch: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: watch %s", ErrNotFound, id)
		}
		return nil
	})
}

func scanWatch(r rowScanner) (*ExternalWatch, error) {
	var (
		w          ExternalWatch
		itemID     sql.NullString
		kind       string
		status     string
		nextPoll   string
		lastPolled sql.NullString
		created    string
		updated    string
	)
	if err := r.Scan(
		&w.ID, &w.SpaceID, &itemID, &kind, &w.ExternalRef, &w.Title, &w.ConfigJSON,
		&status, &w.ExternalState, &w.LastSummary, &w.LastFingerprint,
		&w.PollIntervalSec, &nextPoll, &lastPolled, &created, &updated,
	); err != nil {
		return nil, err
	}
	w.ItemID = itemID.String
	w.Kind = WatchKind(kind)
	w.Status = WatchStatus(status)
	var err error
	if w.NextPollAt, err = parseTime(nextPoll); err != nil {
		return nil, err
	}
	if w.LastPolledAt, err = parseNullTime(lastPolled); err != nil {
		return nil, err
	}
	if w.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if w.UpdatedAt, err = parseTime(updated); err != nil {
		return nil, err
	}
	return &w, nil
}
