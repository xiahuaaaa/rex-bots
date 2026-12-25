package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// OutboxStatus tracks outbound delivery state for external notification channels.
type OutboxStatus string

const (
	OutboxStatusPending   OutboxStatus = "pending"
	OutboxStatusSent      OutboxStatus = "sent"
	OutboxStatusFailed    OutboxStatus = "failed"
	OutboxStatusExpired   OutboxStatus = "expired"
	OutboxStatusDismissed OutboxStatus = "dismissed"
)

func (st OutboxStatus) Valid() bool {
	switch st {
	case OutboxStatusPending, OutboxStatusSent, OutboxStatusFailed, OutboxStatusExpired, OutboxStatusDismissed:
		return true
	default:
		return false
	}
}

// OutboxTier classifies transactional outbox events across attention tiers.
type OutboxTier string

const (
	OutboxTierL0 OutboxTier = "L0" // silent audit persistence only
	OutboxTierL1 OutboxTier = "L1" // desktop live event stream (TUI / Rex)
	OutboxTierL2 OutboxTier = "L2" // away-from-desk external push (e.g. iMessage)
)

func (t OutboxTier) Valid() bool {
	return t == OutboxTierL0 || t == OutboxTierL1 || t == OutboxTierL2
}

// ChannelState corresponds to `channel_state`.
type ChannelState struct {
	Channel    string
	Cursor     string
	ConfigJSON string
	UpdatedAt  time.Time
}

// ChannelOutboxEntry corresponds to `channel_outbox`.
type ChannelOutboxEntry struct {
	Seq            int64
	ID             string
	Channel        string
	Tier           OutboxTier
	Kind           string
	DedupeKey      string
	Recipient      string
	ItemID         string
	DispatchID     string
	PermissionID   string
	Body           string
	BodySHA256     string
	Status         OutboxStatus
	Attempts       int
	RetryAfter     *time.Time
	ExternalMsgID  string
	MatchedMsgGUID string
	LastError      string
	DismissedAt    *time.Time
	DismissedBy    string
	CreatedAt      time.Time
	SentAt         *time.Time
}

// EnqueueOutboxParams configures an idempotent transactional outbox entry.
type EnqueueOutboxParams struct {
	ID           string
	Channel      string
	Tier         OutboxTier // defaults to L2 for external channel rows
	Kind         string
	DedupeKey    string
	Recipient    string
	ItemID       string
	DispatchID   string
	PermissionID string
	Body         string
	Status       OutboxStatus // optional; defaults to pending (L0 defaults to sent/logged)
}

const outboxSelectCols = `
	CASE WHEN seq > 0 THEN seq ELSE rowid END,
	id, channel, tier, kind, dedupe_key, recipient, item_id, dispatch_id, permission_id,
	body, body_sha256, status, attempts, retry_after, external_msg_id, matched_msg_guid,
	last_error, dismissed_at, dismissed_by, created_at, sent_at`

// GetChannelState fetches stored cursor/metadata for channel.
func (s *Store) GetChannelState(ctx context.Context, channel string) (*ChannelState, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT channel, cursor, config_json, updated_at
		FROM channel_state WHERE channel = ?`, strings.TrimSpace(channel))
	var (
		cs      ChannelState
		updated string
	)
	err := row.Scan(&cs.Channel, &cs.Cursor, &cs.ConfigJSON, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: channel_state %s", ErrNotFound, channel)
	}
	if err != nil {
		return nil, err
	}
	if cs.UpdatedAt, err = parseTime(updated); err != nil {
		return nil, err
	}
	return &cs, nil
}

// UpsertChannelState atomically persists cursor & config JSON for a channel.
func (s *Store) UpsertChannelState(ctx context.Context, channel, cursor, configJSON string) (*ChannelState, error) {
	ch := strings.TrimSpace(channel)
	if ch == "" {
		return nil, fmt.Errorf("%w: channel is required", ErrInvalidInput)
	}
	cfg := strings.TrimSpace(configJSON)
	if cfg == "" {
		cfg = "{}"
	}
	if !json.Valid([]byte(cfg)) {
		return nil, fmt.Errorf("%w: channel config_json must be valid JSON", ErrInvalidInput)
	}
	now := nowUTC()
	nowStr := formatTime(now)
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO channel_state (channel, cursor, config_json, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(channel) DO UPDATE SET
				cursor = excluded.cursor,
				config_json = excluded.config_json,
				updated_at = excluded.updated_at`,
			ch, strings.TrimSpace(cursor), cfg, nowStr,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return &ChannelState{Channel: ch, Cursor: strings.TrimSpace(cursor), ConfigJSON: cfg, UpdatedAt: now}, nil
}

// EnqueueOutbox inserts a channel_outbox entry idempotently keyed by DedupeKey
// and assigns a strictly monotonic seq cursor inside the SQLite write transaction.
// Returns (entry, created, err) where created=false if dedupe_key already existed.
func (s *Store) EnqueueOutbox(ctx context.Context, p EnqueueOutboxParams) (*ChannelOutboxEntry, bool, error) {
	ch := strings.TrimSpace(p.Channel)
	dedupe := strings.TrimSpace(p.DedupeKey)
	body := strings.TrimSpace(p.Body)
	if ch == "" || dedupe == "" || body == "" {
		return nil, false, fmt.Errorf("%w: outbox channel, dedupe_key, and body are required", ErrInvalidInput)
	}
	tier := p.Tier
	if tier == "" {
		tier = OutboxTierL2
	}
	if !tier.Valid() {
		return nil, false, fmt.Errorf("%w: invalid outbox tier %q", ErrInvalidInput, tier)
	}
	status := p.Status
	if status == "" {
		if tier == OutboxTierL0 {
			status = OutboxStatusSent
		} else {
			status = OutboxStatusPending
		}
	}
	if !status.Valid() {
		return nil, false, fmt.Errorf("%w: invalid outbox status %q", ErrInvalidInput, status)
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = "outb_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	sum := sha256.Sum256([]byte(body))
	bodyHash := hex.EncodeToString(sum[:])

	now := nowUTC()
	nowStr := formatTime(now)
	var sentAtNull sql.NullString
	var sentAtPtr *time.Time
	if status == OutboxStatusSent {
		sentAtNull = sql.NullString{String: nowStr, Valid: true}
		t := now
		sentAtPtr = &t
	}
	var (
		out     *ChannelOutboxEntry
		created bool
	)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		existing, scanErr := scanOutbox(tx.QueryRowContext(ctx,
			`SELECT `+outboxSelectCols+` FROM channel_outbox WHERE dedupe_key = ?`, dedupe))
		if scanErr == nil {
			out = existing
			created = false
			return nil
		}
		if !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}

		nextSeq, seqErr := nextOutboxSeqTx(ctx, tx)
		if seqErr != nil {
			return seqErr
		}

		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO channel_outbox (
				seq, id, channel, tier, kind, dedupe_key, recipient, item_id, dispatch_id, permission_id,
				body, body_sha256, status, attempts, retry_after, external_msg_id, matched_msg_guid,
				last_error, dismissed_at, dismissed_by, created_at, sent_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, NULL, '', '', '', NULL, '', ?, ?)`,
			nextSeq, id, ch, string(tier), strings.TrimSpace(p.Kind), dedupe,
			strings.TrimSpace(p.Recipient), strings.TrimSpace(p.ItemID), strings.TrimSpace(p.DispatchID),
			strings.TrimSpace(p.PermissionID), body, bodyHash, string(status), nowStr, sentAtNull,
		)
		if execErr != nil {
			return fmt.Errorf("store: insert channel_outbox: %w", execErr)
		}
		out = &ChannelOutboxEntry{
			Seq:          nextSeq,
			ID:           id,
			Channel:      ch,
			Tier:         tier,
			Kind:         strings.TrimSpace(p.Kind),
			DedupeKey:    dedupe,
			Recipient:    strings.TrimSpace(p.Recipient),
			ItemID:       strings.TrimSpace(p.ItemID),
			DispatchID:   strings.TrimSpace(p.DispatchID),
			PermissionID: strings.TrimSpace(p.PermissionID),
			Body:         body,
			BodySHA256:   bodyHash,
			Status:       status,
			CreatedAt:    now,
			SentAt:       sentAtPtr,
		}
		created = true
		return nil
	})
	return out, created, err
}

func nextOutboxSeqTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CASE WHEN seq > 0 THEN seq ELSE rowid END), 0) FROM channel_outbox`).Scan(&maxSeq); err != nil {
		return 0, fmt.Errorf("store: next outbox seq: %w", err)
	}
	return maxSeq + 1, nil
}

// ListDueOutbox returns pending outbox messages for channel whose retry_after is NULL or <= now.
// Dismissed entries are strictly excluded so resolved items/permissions are never sent.
func (s *Store) ListDueOutbox(ctx context.Context, channel string, now time.Time, limit int) ([]ChannelOutboxEntry, error) {
	if now.IsZero() {
		now = nowUTC()
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+outboxSelectCols+`
		FROM channel_outbox
		WHERE channel = ? AND status = ? AND tier = ?
		  AND (retry_after IS NULL OR retry_after = '' OR retry_after <= ?)
		ORDER BY seq ASC, rowid ASC
		LIMIT ?`,
		strings.TrimSpace(channel), string(OutboxStatusPending), string(OutboxTierL2), formatTime(now), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list due outbox: %w", err)
	}
	defer rows.Close()

	var out []ChannelOutboxEntry
	for rows.Next() {
		e, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// ListOutboxSince returns transactional outbox entries with seq > sinceSeq in
// strictly ascending seq order, along with the latest global outbox seq cursor.
func (s *Store) ListOutboxSince(ctx context.Context, sinceSeq int64, tier OutboxTier, limit int) ([]ChannelOutboxEntry, int64, error) {
	if limit <= 0 {
		limit = 100
	}
	var headSeq int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(CASE WHEN seq > 0 THEN seq ELSE rowid END), 0) FROM channel_outbox`).Scan(&headSeq); err != nil {
		return nil, 0, fmt.Errorf("store: head outbox seq: %w", err)
	}

	query := `SELECT ` + outboxSelectCols + ` FROM channel_outbox WHERE (CASE WHEN seq > 0 THEN seq ELSE rowid END) > ?`
	args := []any{sinceSeq}
	if tier != "" {
		if !tier.Valid() {
			return nil, headSeq, fmt.Errorf("%w: invalid outbox tier %q", ErrInvalidInput, tier)
		}
		query += ` AND tier = ?`
		args = append(args, string(tier))
	}
	query += ` ORDER BY seq ASC, rowid ASC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, headSeq, fmt.Errorf("store: list outbox since %d: %w", sinceSeq, err)
	}
	defer rows.Close()

	var out []ChannelOutboxEntry
	for rows.Next() {
		e, err := scanOutbox(rows)
		if err != nil {
			return nil, headSeq, err
		}
		out = append(out, *e)
	}
	return out, headSeq, rows.Err()
}

// LatestOutboxSeq returns the current monotonic outbox sequence head (0 if empty).
func (s *Store) LatestOutboxSeq(ctx context.Context) (int64, error) {
	var headSeq int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(CASE WHEN seq > 0 THEN seq ELSE rowid END), 0) FROM channel_outbox`).Scan(&headSeq)
	if err != nil {
		return 0, fmt.Errorf("store: latest outbox seq: %w", err)
	}
	return headSeq, nil
}

// DismissPendingOutboxByPermission atomically marks all pending outbox entries
// referencing permissionID as dismissed and bumps their seq cursor so cursor-based
// clients learn about the cross-client dismissal immediately.
func (s *Store) DismissPendingOutboxByPermission(ctx context.Context, permissionID, dismissedBy string) (int, int64, error) {
	permissionID = strings.TrimSpace(permissionID)
	if permissionID == "" {
		return 0, 0, nil
	}
	return s.dismissPendingOutbox(ctx, "permission_id = ?", permissionID, dismissedBy)
}

// DismissPendingOutboxByItem atomically marks all pending outbox entries
// referencing itemID as dismissed and bumps their seq cursor for cross-client sync.
func (s *Store) DismissPendingOutboxByItem(ctx context.Context, itemID, dismissedBy string) (int, int64, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return 0, 0, nil
	}
	return s.dismissPendingOutbox(ctx, "item_id = ?", itemID, dismissedBy)
}

func (s *Store) dismissPendingOutbox(ctx context.Context, whereClause, key, dismissedBy string) (int, int64, error) {
	by := strings.TrimSpace(dismissedBy)
	if by == "" {
		by = "system"
	}
	nowStr := formatTime(nowUTC())
	var (
		count   int
		headSeq int64
	)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM channel_outbox WHERE status = ? AND `+whereClause+` ORDER BY seq ASC, rowid ASC`,
			string(OutboxStatusPending), key)
		if err != nil {
			return fmt.Errorf("store: select pending outbox to dismiss: %w", err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if sErr := rows.Scan(&id); sErr != nil {
				_ = rows.Close()
				return sErr
			}
			ids = append(ids, id)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()

		if len(ids) == 0 {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CASE WHEN seq > 0 THEN seq ELSE rowid END), 0) FROM channel_outbox`).Scan(&headSeq)
			return nil
		}

		nextSeq, err := nextOutboxSeqTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			res, uErr := tx.ExecContext(ctx, `
				UPDATE channel_outbox
				SET status = ?, dismissed_at = ?, dismissed_by = ?, seq = ?
				WHERE id = ? AND status = ?`,
				string(OutboxStatusDismissed), nowStr, by, nextSeq, id, string(OutboxStatusPending),
			)
			if uErr != nil {
				return fmt.Errorf("store: dismiss outbox %s: %w", id, uErr)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				count++
				headSeq = nextSeq
				nextSeq++
			}
		}
		return nil
	})
	return count, headSeq, err
}

// GetOutboxStatus returns the current OutboxStatus for an outbox entry ID.
func (s *Store) GetOutboxStatus(ctx context.Context, id string) (OutboxStatus, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM channel_outbox WHERE id = ?`, strings.TrimSpace(id)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: outbox %s", ErrNotFound, id)
	}
	if err != nil {
		return "", err
	}
	return OutboxStatus(raw), nil
}

// MarkOutboxSent transitions a pending outbox entry to sent (refuses to overwrite
// an already-dismissed entry so cross-client dismissal stays authoritative).
func (s *Store) MarkOutboxSent(ctx context.Context, id, externalMsgID string) error {
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE channel_outbox
			SET status = ?, attempts = attempts + 1, external_msg_id = ?, last_error = '', sent_at = ?
			WHERE id = ? AND status != ?`,
			string(OutboxStatusSent), strings.TrimSpace(externalMsgID), nowStr, strings.TrimSpace(id), string(OutboxStatusDismissed),
		)
		if err != nil {
			return fmt.Errorf("store: mark outbox sent: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			var cur string
			if qErr := tx.QueryRowContext(ctx, `SELECT status FROM channel_outbox WHERE id = ?`, strings.TrimSpace(id)).Scan(&cur); errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: outbox %s", ErrNotFound, id)
			}
			return nil
		}
		return nil
	})
}

// RecordOutboxRetry records a transient delivery error and sets retry_after backoff,
// or marks failed if retryAfter is nil.
func (s *Store) RecordOutboxRetry(ctx context.Context, id, lastErr string, retryAfter *time.Time) error {
	status := OutboxStatusPending
	if retryAfter == nil {
		status = OutboxStatusFailed
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE channel_outbox
			SET status = ?, attempts = attempts + 1, retry_after = ?, last_error = ?
			WHERE id = ? AND status != ?`,
			string(status), formatNullTime(retryAfter), strings.TrimSpace(lastErr), strings.TrimSpace(id), string(OutboxStatusDismissed),
		)
		if err != nil {
			return fmt.Errorf("store: record outbox retry: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			var cur string
			if qErr := tx.QueryRowContext(ctx, `SELECT status FROM channel_outbox WHERE id = ?`, strings.TrimSpace(id)).Scan(&cur); errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: outbox %s", ErrNotFound, id)
			}
		}
		return nil
	})
}

// MatchOutboxEchoGUID matches a recent sent outbound entry by body_sha256 or
// external_msg_id (the formatted body hash returned by Send()) within window
// and backfills matched_msg_guid for subsequent Tapback/Reply correlation.
func (s *Store) MatchOutboxEchoGUID(ctx context.Context, channel, bodySHA256, msgGUID string, since time.Time) (*ChannelOutboxEntry, error) {
	if strings.TrimSpace(bodySHA256) == "" || strings.TrimSpace(msgGUID) == "" {
		return nil, fmt.Errorf("%w: body_sha256 and msg_guid are required", ErrInvalidInput)
	}
	hash := strings.TrimSpace(bodySHA256)
	var matched *ChannelOutboxEntry
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		e, scanErr := scanOutbox(tx.QueryRowContext(ctx, `
			SELECT `+outboxSelectCols+`
			FROM channel_outbox
			WHERE channel = ? AND (body_sha256 = ? OR external_msg_id = ?) AND status = ? AND created_at >= ? AND matched_msg_guid = ''
			ORDER BY created_at DESC LIMIT 1`,
			strings.TrimSpace(channel), hash, hash, string(OutboxStatusSent), formatTime(since),
		))
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if scanErr != nil {
			return scanErr
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE channel_outbox SET matched_msg_guid = ? WHERE id = ?`,
			strings.TrimSpace(msgGUID), e.ID,
		); err != nil {
			return err
		}
		e.MatchedMsgGUID = strings.TrimSpace(msgGUID)
		matched = e
		return nil
	})
	return matched, err
}

// FindOutboxByMatchedGUID resolves an outbound notification by its matched chat.db GUID.
func (s *Store) FindOutboxByMatchedGUID(ctx context.Context, msgGUID string) (*ChannelOutboxEntry, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+outboxSelectCols+`
		FROM channel_outbox
		WHERE matched_msg_guid = ?
		ORDER BY created_at DESC LIMIT 1`, strings.TrimSpace(msgGUID))
	e, err := scanOutbox(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: outbox guid %s", ErrNotFound, msgGUID)
	}
	return e, err
}

// CountPendingOutbox returns the number of pending outbox entries for channel (or all channels if empty).
func (s *Store) CountPendingOutbox(ctx context.Context, channel string) (int, error) {
	var count int
	var err error
	if strings.TrimSpace(channel) == "" {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_outbox WHERE status = ?`, string(OutboxStatusPending)).Scan(&count)
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_outbox WHERE channel = ? AND status = ?`, strings.TrimSpace(channel), string(OutboxStatusPending)).Scan(&count)
	}
	return count, err
}

func scanOutbox(r rowScanner) (*ChannelOutboxEntry, error) {
	var (
		e           ChannelOutboxEntry
		tier        string
		status      string
		retryAfter  sql.NullString
		dismissedAt sql.NullString
		created     string
		sentAt      sql.NullString
	)
	if err := r.Scan(
		&e.Seq, &e.ID, &e.Channel, &tier, &e.Kind, &e.DedupeKey, &e.Recipient,
		&e.ItemID, &e.DispatchID, &e.PermissionID, &e.Body, &e.BodySHA256,
		&status, &e.Attempts, &retryAfter, &e.ExternalMsgID, &e.MatchedMsgGUID,
		&e.LastError, &dismissedAt, &e.DismissedBy, &created, &sentAt,
	); err != nil {
		return nil, err
	}
	e.Tier = OutboxTier(tier)
	if e.Tier == "" {
		e.Tier = OutboxTierL2
	}
	e.Status = OutboxStatus(status)
	var err error
	if e.RetryAfter, err = parseNullTime(retryAfter); err != nil {
		return nil, err
	}
	if e.DismissedAt, err = parseNullTime(dismissedAt); err != nil {
		return nil, err
	}
	if e.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if e.SentAt, err = parseNullTime(sentAt); err != nil {
		return nil, err
	}
	return &e, nil
}
